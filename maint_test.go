package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMaintPhase(t *testing.T) {
	m := Maint{Start: 1000, End: 2000}
	g := int64(maintGrace.Seconds())
	for _, c := range []struct {
		ts   int64
		want string
	}{{999, ""}, {1000, "active"}, {1999, "active"}, {2000, "grace"}, {2000 + g - 1, "grace"}, {2000 + g, ""}} {
		if got := maintPhase(m, c.ts); got != c.want {
			t.Errorf("phase(%d) = %q, want %q", c.ts, got, c.want)
		}
	}
	m.Closed = true
	if maintPhase(m, 1500) != "" {
		t.Error("closed window must have no phase")
	}
}

// failingBin is a speedtest binary that always fails, so a cycle yields a failed test.
func failingBin(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "fail.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\necho boom >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCycleInsideMaintenanceIsQuiet(t *testing.T) {
	a := newTestApp(t)
	a.cfg.Bin, a.cfg.RetestDelay = failingBin(t), time.Millisecond
	seed(a, 10)
	now := time.Now()
	a.addMaint(now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix(), "isp")

	a.cycle(context.Background())
	last := a.recentTests(1)[0]
	if last.Flag != "maint" {
		t.Fatalf("flag = %q, want maint", last.Flag)
	}
	if got := a.kvGet("alert_active", ""); got != "" {
		t.Fatalf("alert state = %q during maintenance", got)
	}
	var n int
	a.db.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&n)
	if n != 0 {
		t.Fatalf("outbox has %d mails, want 0", n)
	}
	if b := a.baseline(); b == nil || b.Down != 265 {
		t.Fatalf("maintenance test leaked into baseline: %+v", b)
	}
	if s := a.apiSummary(); s["status"] != "ok" || s["notice"] == "" {
		t.Fatalf("summary during maintenance = %v / %q", s["status"], s["notice"])
	}
}

func TestBadTestInGraceStaysQuiet(t *testing.T) {
	a := newTestApp(t)
	a.cfg.Bin, a.cfg.RetestDelay = failingBin(t), time.Millisecond
	a.cfg.SMTPUser = ""
	seed(a, 10)
	now := time.Now()
	a.addMaint(now.Add(-2*time.Hour).Unix(), now.Add(-10*time.Minute).Unix(), "")
	a.cycle(context.Background())
	if f := a.recentTests(1)[0].Flag; f != "maint" {
		t.Fatalf("bad test in grace flag = %q, want maint", f)
	}
	// well after the grace the window no longer covers new tests
	if m, _ := a.maintAt(now.Add(time.Hour).Unix()); m != nil {
		t.Fatal("window must not cover a test long after its grace")
	}
}

func TestMaintNoticeAndCLI(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	if a.maintNotice(now) != "" {
		t.Fatal("no windows, no notice")
	}
	if a.maintCLI([]string{"add", now.Add(24 * time.Hour).Format("2006-01-02 15:04"), now.Add(28 * time.Hour).Format("2006-01-02 15:04"), "isp", "mail"}) != 0 {
		t.Fatal("cli add failed")
	}
	if n := a.maintNotice(now); n == "" || n[:11] != "Maintenance" {
		t.Fatalf("upcoming notice = %q", n)
	}
	if a.maintCLI([]string{"add", "bad", "bad"}) == 0 {
		t.Fatal("bad time must fail")
	}
	ms := a.listMaint(0)
	if len(ms) != 1 || ms[0].Note != "isp mail" {
		t.Fatalf("windows = %+v", ms)
	}
	if a.maintCLI([]string{"rm", "1"}) != 0 || len(a.listMaint(0)) != 0 {
		t.Fatal("rm failed")
	}
}

func TestMaintGate(t *testing.T) {
	a := newTestApp(t)
	a.cfg.SMTPUser = ""
	now := time.Now()
	id, _ := a.addMaint(now.Add(-2*time.Hour).Unix(), now.Add(-10*time.Minute).Unix(), "")

	// healthy test in grace closes the window, stretches its end, and is handled normally
	good := Test{TS: now.Unix(), OK: 1, Down: f(265), Up: f(280), Ping: f(5)}
	if a.maintGate(context.Background(), &good, nil) || good.Flag != "" {
		t.Fatal("healthy test in grace must fall through unflagged")
	}
	m := a.listMaint(0)[0]
	if !m.Closed || m.End < now.Unix() || m.ID != id {
		t.Fatalf("window not closed with end stretched: %+v", m)
	}
	if mm, _ := a.maintAt(now.Unix()); mm != nil {
		t.Fatal("closed window still covers tests")
	}

	// healthy test inside an active window clears an alert raised before it
	a.addMaint(now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix(), "")
	a.kvSet("alert_active", "loud")
	a.kvSet("alert_since", now.Add(-3*time.Hour).Unix())
	ok := Test{TS: now.Unix() + 1, OK: 1, Down: f(265), Up: f(280), Ping: f(5)}
	if !a.maintGate(context.Background(), &ok, nil) || ok.Flag != "maint" {
		t.Fatal("test in active window must be flagged maint")
	}
	if a.kvGet("alert_active", "") != "" {
		t.Fatal("healthy maint test must clear the earlier alert")
	}
	if m := a.listMaint(0); m[len(m)-1].Label == "" || m[len(m)-1].EndHM == "" {
		t.Fatal("label and end_hm must be filled for the page")
	}
}

// The ISP extends the maintenance and a second window is added: the page and the tests follow the one
// that runs longest, and the first one is not "over" while the second is still running.
func TestOverlappingWindows(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	add := func(from, to time.Duration) {
		t.Helper()
		if _, err := a.addMaint(now.Add(from).Unix(), now.Add(to).Unix(), ""); err != nil {
			t.Fatal(err)
		}
	}
	add(-4*time.Hour, -10*time.Minute) // announced
	add(-3*time.Hour, 2*time.Hour)     // extended
	want := "Maintenance until " + now.Add(2*time.Hour).Format("15:04")
	for _, at := range []time.Duration{0, -time.Hour} { // the first one is over, and both are running
		if got := a.maintNotice(now.Add(at)); got != want {
			t.Errorf("notice at %v = %q, want %q", at, got, want)
		}
	}
	good := Test{TS: now.Unix(), OK: 1, Down: f(265), Up: f(280), Ping: f(5)}
	if !a.maintGate(context.Background(), &good, nil) || good.Flag != "maint" {
		t.Errorf("a test inside the second window has flag %q, want maint", good.Flag)
	}
	over := func() (n int) {
		a.db.QueryRow("SELECT COUNT(*) FROM events WHERE msg LIKE 'Maintenance over%'").Scan(&n)
		return
	}
	if over() != 0 {
		t.Error("the first window was reported as over while the second one is running")
	}
}

// A healthy test ends the maintenance, also when two windows ended shortly after each other: the next
// bad test is a real one.
func TestHealthyTestEndsEveryWindowInGrace(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	a.addMaint(now.Add(-4*time.Hour).Unix(), now.Add(-15*time.Minute).Unix(), "")
	a.addMaint(now.Add(-3*time.Hour).Unix(), now.Add(-10*time.Minute).Unix(), "")
	later, _ := a.addMaint(now.Add(time.Hour).Unix(), now.Add(2*time.Hour).Unix(), "")
	good := Test{TS: now.Unix(), OK: 1, Down: f(265), Up: f(280), Ping: f(5)}
	if a.maintGate(context.Background(), &good, nil) {
		t.Fatal("a healthy test in grace must be handled normally")
	}
	if m, phase := a.maintAt(now.Unix() + 60); m != nil {
		t.Errorf("window %d is still in %s after a healthy test", m.ID, phase)
	}
	if m, _ := a.maintAt(now.Add(90 * time.Minute).Unix()); m == nil || m.ID != later {
		t.Errorf("the next window was closed too: %+v", m)
	}
}

func TestWindowLongerThanADayNamesItsLastDay(t *testing.T) {
	a := newTestApp(t)
	at := func(s string) time.Time {
		t.Helper()
		x, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	start, end := at("2027-03-06 23:00"), at("2027-03-08 05:00") // Saturday to Monday
	id, _ := a.addMaint(start.Unix(), end.Unix(), "")
	zone := end.Format(" MST")
	for now, want := range map[string]string{
		"2027-03-06 08:00": "Maintenance Sat 6 Mar 23:00–Mon 8 Mar 05:00" + zone,
		"2027-03-07 01:00": "Maintenance until Mon 8 Mar 05:00",
		"2027-03-07 20:00": "Maintenance until 05:00", // the next morning
	} {
		if got := a.maintNotice(at(now)); got != want {
			t.Errorf("%s: %q, want %q", now, got, want)
		}
	}
	a.delMaint(id)
	a.addMaint(start.Unix(), at("2027-03-07 05:00").Unix(), "") // one night needs no second date
	if got, want := a.maintNotice(at("2027-03-06 08:00")), "Maintenance Sat 6 Mar 23:00–05:00"+zone; got != want {
		t.Errorf("one night: %q, want %q", got, want)
	}

	a.addMaint(time.Now().Add(-time.Hour).Unix(), time.Now().Add(48*time.Hour).Unix(), "")
	if m, _ := a.maintAt(time.Now().Unix()); m == nil || m.EndHM != time.Unix(m.End, 0).Format("Mon 2 Jan 15:04") {
		t.Errorf("the banner does not name the last day: %+v", m)
	}
}
