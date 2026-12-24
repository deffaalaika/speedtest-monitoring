package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, no CGO
)

// Test is one speedtest result. Rows are stored and served in exactly this shape.
type Test struct {
	TS     int64    `json:"ts"`
	OK     int      `json:"ok"`
	Down   *float64 `json:"down"`
	Up     *float64 `json:"up"`
	Ping   *float64 `json:"ping"`
	Jitter *float64 `json:"jitter"`
	Loss   *float64 `json:"loss"`
	Server string   `json:"server"`
	ISP    string   `json:"isp"`
	Err    string   `json:"err"`
	Flag   string   `json:"flag"` // "", "suspect" (unconfirmed), "anomaly" (confirmed) or "maint" (inside a maintenance window)
}

type Event struct {
	TS   int64  `json:"ts"`
	Kind string `json:"kind"`
	Msg  string `json:"msg"`
}

type Baseline struct {
	Down float64 `json:"down"`
	Up   float64 `json:"up"`
	Ping float64 `json:"ping"`
	N    int     `json:"n"`
}

const testCols = "ts,ok,down,up,ping,jitter,loss,COALESCE(server,''),COALESCE(isp,''),COALESCE(err,''),COALESCE(flag,'')"

const schema = `
CREATE TABLE IF NOT EXISTS tests(
	ts INTEGER PRIMARY KEY, ok INTEGER, down REAL, up REAL, ping REAL,
	jitter REAL, loss REAL, server TEXT, isp TEXT, err TEXT, flag TEXT);
CREATE TABLE IF NOT EXISTS events(
	id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER, kind TEXT, msg TEXT);
CREATE TABLE IF NOT EXISTS kv(k TEXT PRIMARY KEY, v TEXT);
CREATE TABLE IF NOT EXISTS outbox(
	id INTEGER PRIMARY KEY AUTOINCREMENT, created INTEGER,
	subject TEXT, text TEXT, html TEXT);
CREATE TABLE IF NOT EXISTS maintenance(
	id INTEGER PRIMARY KEY AUTOINCREMENT, start INTEGER, end INTEGER, note TEXT,
	created INTEGER, closed INTEGER NOT NULL DEFAULT 0);`

func openDB(dir string) (*sql.DB, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// auto_vacuum only takes effect before the first table exists, so it comes first. shrink switches older files over.
	dsn := "file:" + filepath.Join(dir, "speedtest.db") + "?_pragma=auto_vacuum(2)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer, tiny workload: keeps SQLite simple and safe
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	// Columns added after the first release; errors just mean "already there".
	db.Exec("ALTER TABLE outbox ADD COLUMN msg_id TEXT")
	db.Exec("ALTER TABLE outbox ADD COLUMN thread_id TEXT")
	return db, nil
}

func scanTest(sc interface{ Scan(...any) error }) (Test, error) {
	var t Test
	err := sc.Scan(&t.TS, &t.OK, &t.Down, &t.Up, &t.Ping, &t.Jitter, &t.Loss, &t.Server, &t.ISP, &t.Err, &t.Flag)
	return t, err
}

func (a *App) saveTest(t Test) {
	_, err := a.db.Exec(`INSERT OR REPLACE INTO tests VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		t.TS, t.OK, t.Down, t.Up, t.Ping, t.Jitter, t.Loss, t.Server, t.ISP, t.Err, t.Flag)
	if err != nil {
		a.log.Error("save test", "err", err)
	}
}

func (a *App) testsSince(since time.Time) []Test {
	rows, err := a.db.Query("SELECT "+testCols+" FROM tests WHERE ts>=? ORDER BY ts", since.Unix())
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []Test{}
	for rows.Next() {
		if t, err := scanTest(rows); err == nil {
			out = append(out, t)
		}
	}
	return out
}

func (a *App) recentTests(n int) []Test { // oldest first
	rows, err := a.db.Query("SELECT "+testCols+" FROM tests ORDER BY ts DESC LIMIT ?", n)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Test
	for rows.Next() {
		if t, err := scanTest(rows); err == nil {
			out = append([]Test{t}, out...)
		}
	}
	return out
}

func (a *App) lastTestTS() int64 {
	var ts sql.NullInt64
	a.db.QueryRow("SELECT MAX(ts) FROM tests").Scan(&ts)
	return ts.Int64
}

func (a *App) kvGet(k, def string) string {
	var v string
	if err := a.db.QueryRow("SELECT v FROM kv WHERE k=?", k).Scan(&v); err != nil {
		return def
	}
	return v
}

func (a *App) kvSet(k string, v any) {
	a.db.Exec(`INSERT INTO kv(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, toString(v))
}

func (a *App) kvFloat(k string) float64 {
	f, _ := strconv.ParseFloat(a.kvGet(k, "0"), 64)
	return f
}

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	}
	return ""
}

func (a *App) addEvent(kind, msg string) {
	a.log.Info("event", "kind", kind, "msg", msg)
	a.db.Exec("INSERT INTO events(ts,kind,msg) VALUES(?,?,?)", time.Now().Unix(), kind, msg)
}

// outboxKeep is how long a mail waits for a way out. Longer than any usual outage, short enough that
// fixing a wrong password after a month does not deliver a month of old alerts.
const outboxKeep = 7 * 24 * time.Hour

func (a *App) prune() {
	cut := time.Now().Add(-a.cfg.Store).Unix()
	for _, q := range []string{"DELETE FROM tests WHERE ts<?", "DELETE FROM events WHERE ts<?", "DELETE FROM maintenance WHERE end<?"} {
		if _, err := a.db.Exec(q, cut); err != nil {
			a.log.Error("prune", "err", err)
		}
	}
	for id := range a.delivered { // these did arrive, so they do not count below
		a.unqueue(id)
	}
	if res, err := a.db.Exec("DELETE FROM outbox WHERE created<?", time.Now().Add(-outboxKeep).Unix()); err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			a.addEvent("undelivered", fmt.Sprintf("%d email(s) could not be sent for 7 days and were dropped", n))
		}
	} else {
		a.log.Error("prune", "err", err)
	}
	if err := a.shrink(); err != nil {
		a.log.Error("shrink database", "err", err)
	}
}

// shrink gives the space of deleted rows back to the disk. A database made before auto-vacuum was on is
// switched over once, which takes a VACUUM: it rewrites the file (about 160 KB a month of history) and
// changes no rows. That happens here and not in openDB, so it never delays a start or runs from the
// maint command, and one that fails, for example on a lock, is tried again after the next test.
func (a *App) shrink() error {
	var mode int
	if err := a.db.QueryRow("PRAGMA auto_vacuum").Scan(&mode); err != nil {
		return err
	}
	q := "PRAGMA incremental_vacuum"
	if mode != 2 {
		q = "PRAGMA auto_vacuum=INCREMENTAL; VACUUM" // one Exec: both have to run on the same connection
	}
	_, err := a.db.Exec(q)
	return err
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if n := len(s); n%2 == 1 {
		return s[n/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

// baseline is the median of the most recent healthy tests; nil until enough data exists.
func (a *App) baseline() *Baseline {
	rows, err := a.db.Query(`SELECT down,up,ping FROM tests WHERE ok=1 AND COALESCE(flag,'')='' AND COALESCE(server,'') NOT LIKE 'Cloudflare%' ORDER BY ts DESC LIMIT ?`, baselineN)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var d, u, p []float64
	for rows.Next() {
		var x, y, z float64
		if rows.Scan(&x, &y, &z) == nil {
			d, u, p = append(d, x), append(u, y), append(p, z)
		}
	}
	if len(d) < baselineMin {
		return nil
	}
	return &Baseline{Down: median(d), Up: median(u), Ping: median(p), N: len(d)}
}
