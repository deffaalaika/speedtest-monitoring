package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneKeepsStoreDays(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	old, kept := now.Add(-a.cfg.Store-time.Hour).Unix(), now.Add(-a.cfg.Store+time.Hour).Unix()
	for _, ts := range []int64{old, kept} {
		a.saveTest(Test{TS: ts, OK: 1, Down: f(265), Up: f(280), Ping: f(5)})
		a.db.Exec("INSERT INTO events(ts,kind,msg) VALUES(?,'blip','')", ts)
		a.addMaint(ts-3600, ts, "")
	}
	a.prune()
	for table, col := range map[string]string{"tests": "ts", "events": "ts", "maintenance": "end"} {
		var n, ts int64
		a.db.QueryRow("SELECT COUNT(*), MAX("+col+") FROM "+table).Scan(&n, &ts)
		if n != 1 || ts != kept {
			t.Errorf("%s has %d rows, want only the one inside STORE_DAYS", table, n)
		}
	}
}

// fill stores n failed tests from long ago (prune deletes them) and n/10 from the last days (it does not).
func fill(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	for _, x := range []struct{ from, n int64 }{{1, int64(n)}, {time.Now().Add(-48 * time.Hour).Unix(), int64(n / 10)}} {
		if _, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<?-1)
			INSERT INTO tests(ts,ok,err,flag) SELECT ?+i,0,'timeout','' FROM n`, x.n, x.from); err != nil {
			t.Fatal(err)
		}
	}
}

// What prune deletes leaves the file too: in a new database, and in one made before auto-vacuum was on.
func TestPruneGivesSpaceBack(t *testing.T) {
	for _, name := range []string{"new database", "old database"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "speedtest.db")
			if name == "old database" { // as the first releases made it
				db, err := sql.Open("sqlite", "file:"+file+"?_pragma=journal_mode(WAL)")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(schema); err != nil {
					t.Fatal(err)
				}
				db.Close()
			}
			a := newTestApp(t)
			num := func(q string) (n int64) {
				t.Helper()
				if err := a.db.QueryRow(q).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return
			}
			for round := 1; round <= 2; round++ { // the second one is after a restart
				var err error
				if a.db, err = openDB(dir); err != nil {
					t.Fatal(err)
				}
				a.kvSet("alert_active", "loud")
				a.db.Exec("DELETE FROM tests")
				fill(t, a.db, 20000)
				before := num("PRAGMA page_count")
				a.prune()
				if after := num("PRAGMA page_count"); after > before/5 {
					t.Errorf("round %d: %d pages before, %d after prune", round, before, after)
				}
				if n := num("SELECT COUNT(*) FROM tests"); n != 2000 || a.kvGet("alert_active", "") != "loud" {
					t.Errorf("round %d: %d tests left, want the 2000 inside STORE_DAYS and the state as it was", round, n)
				}
				if n := num("PRAGMA auto_vacuum"); n != 2 {
					t.Errorf("round %d: auto_vacuum = %d, want 2", round, n)
				}
				a.db.Close()
				st, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				if st.Size() > before*4096/5 {
					t.Errorf("round %d: the file did not shrink, it has %d bytes", round, st.Size())
				}
			}
		})
	}
}

// A database that is in use cannot be switched over; nothing is lost and the next prune tries again.
func TestSwitchToAutoVacuumWaitsForALock(t *testing.T) {
	dir := t.TempDir()
	dsn := "file:" + filepath.Join(dir, "speedtest.db") + "?_pragma=journal_mode(WAL)"
	other, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Exec(schema); err != nil {
		t.Fatal(err)
	}
	a := newTestApp(t)
	if a.db, err = openDB(dir); err != nil {
		t.Fatal(err)
	}
	defer a.db.Close()
	a.db.Exec("PRAGMA busy_timeout=10")
	seed(a, 10)
	mode := func() (n int) { a.db.QueryRow("PRAGMA auto_vacuum").Scan(&n); return }

	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO kv VALUES('x','y')"); err != nil { // holds the write lock
		t.Fatal(err)
	}
	a.prune()
	if n := len(a.recentTests(20)); n != 10 || mode() != 0 {
		t.Errorf("while locked: %d tests, auto_vacuum %d, want 10 and 0", n, mode())
	}
	tx.Rollback()
	a.prune()
	if n := len(a.recentTests(20)); n != 10 || mode() != 2 {
		t.Errorf("after the lock: %d tests, auto_vacuum %d, want 10 and 2", n, mode())
	}
}

// The schedule goes on where it was after a restart instead of testing at once.
func TestScheduleResumesAfterARestart(t *testing.T) {
	a := newTestApp(t)
	last := time.Now().Add(-10 * time.Minute).Unix()
	a.saveTest(Test{TS: last, OK: 1, Down: f(265), Up: f(280), Ping: f(5)})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.run(ctx) // plans the next test, then sees that it has to stop
	if got, want := a.status().NextRun.Unix(), last+1800; got != want {
		t.Errorf("next test at %d, want %d (30 min after the last one)", got, want)
	}
}
