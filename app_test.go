package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newTestApp(t *testing.T) *App {
	t.Helper()
	db, err := openDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfg := testCfg()
	cfg.Plan, cfg.Interval, cfg.Display, cfg.Store = 300, 30*time.Minute, 48*time.Hour, 30*24*time.Hour
	cfg.Cooldown, cfg.Reminder, cfg.Port = time.Hour, 6*time.Hour, 8765
	cfg.AllowedHosts = map[string]bool{"localhost": true, "127.0.0.1": true}
	return &App{cfg: cfg, db: db, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func seed(a *App, n int) {
	now := time.Now().Unix()
	for i := 0; i < n; i++ {
		a.saveTest(Test{TS: now - int64(n-1-i)*1800, OK: 1, Down: f(265), Up: f(280), Ping: f(5), Server: "srv"})
	}
}

func TestBaselineNeedsEnoughHealthyTests(t *testing.T) {
	a := newTestApp(t)
	seed(a, baselineMin-1)
	if a.baseline() != nil {
		t.Fatal("baseline should be nil with too few tests")
	}
	seed(a, 10)
	b := a.baseline()
	if b == nil || b.Down != 265 {
		t.Fatalf("unexpected baseline %+v", b)
	}
}

func TestBaselineIgnoresFlaggedTests(t *testing.T) {
	a := newTestApp(t)
	seed(a, 10)
	a.saveTest(Test{TS: time.Now().Unix() + 5, OK: 1, Down: f(10), Up: f(10), Ping: f(5), Flag: "anomaly"})
	if b := a.baseline(); b == nil || b.Down != 265 {
		t.Fatalf("anomalous test leaked into baseline: %+v", b)
	}
}

func TestAlertStateMachine(t *testing.T) {
	a := newTestApp(t)
	a.cfg.SMTPUser = "" // sending fails, mail stays queued in the outbox
	bad := Test{TS: time.Now().Unix(), OK: 1, Down: f(40), Up: f(280), Ping: f(5)}
	good := Test{TS: time.Now().Unix() + 60, OK: 1, Down: f(265), Up: f(280), Ping: f(5)}

	a.handleState(true, bad, []string{"x"}, nil)
	if got := a.kvGet("alert_active", ""); got != "loud" {
		t.Fatalf("state after first confirmed anomaly = %q, want loud", got)
	}
	a.handleState(true, bad, []string{"x"}, nil) // still bad: no second mail before the reminder interval
	a.handleState(false, good, nil, nil)
	if got := a.kvGet("alert_active", ""); got != "" {
		t.Fatalf("state after recovery = %q, want empty", got)
	}
	var n int
	a.db.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&n)
	if n != 2 { // one alert + one recovery
		t.Fatalf("outbox has %d mails, want 2", n)
	}

	// A new anomaly inside the cooldown must not send a loud alert.
	a.handleState(true, bad, []string{"x"}, nil)
	if got := a.kvGet("alert_active", ""); got != "silent" {
		t.Fatalf("state inside cooldown = %q, want silent", got)
	}
}

func TestMailsOfTheSameDayShareAThread(t *testing.T) {
	a := newTestApp(t)
	a.cfg.SMTPUser = "" // keep mails queued
	bad := Test{TS: time.Now().Unix(), OK: 1, Down: f(40), Up: f(280), Ping: f(5)}
	good := Test{TS: time.Now().Unix() + 60, OK: 1, Down: f(265), Up: f(280), Ping: f(5)}
	a.handleState(true, bad, []string{"x"}, nil)
	a.handleState(false, good, nil, nil)
	// a second incident later the same day: cooldown would hold the mail back, so lift it
	a.kvSet("last_alert_ts", int64(0))
	a.handleState(true, bad, []string{"x"}, nil)

	rows, err := a.db.Query("SELECT subject, msg_id, thread_id FROM outbox ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var subjects, ids, roots []string
	for rows.Next() {
		var s, m, r string
		rows.Scan(&s, &m, &r)
		subjects, ids, roots = append(subjects, s), append(ids, m), append(roots, r)
	}
	if len(subjects) != 3 {
		t.Fatalf("got %d mails, want alert + recovery + second alert", len(subjects))
	}
	for i := range subjects {
		if subjects[i] != subjects[0] {
			t.Errorf("subjects differ, Gmail would split the thread: %q vs %q", subjects[i], subjects[0])
		}
		if roots[i] != ids[0] {
			t.Errorf("mail %d: thread root should be the day's first mail %q, got %q", i, ids[0], roots[i])
		}
	}
	if ids[0] == ids[1] || ids[1] == ids[2] {
		t.Error("each mail needs its own Message-ID")
	}

	// next day -> brand new thread
	a.kvSet("mail_day", "2000-01-01")
	a.kvSet("last_alert_ts", int64(0))
	a.kvSet("alert_active", "")
	a.handleState(true, bad, []string{"x"}, nil)
	var newRoot, newID string
	a.db.QueryRow("SELECT msg_id, thread_id FROM outbox ORDER BY id DESC LIMIT 1").Scan(&newID, &newRoot)
	if newRoot == ids[0] || newRoot != newID {
		t.Errorf("a new day should start a fresh thread, got root %q (old %q)", newRoot, ids[0])
	}
}

func TestHTTP(t *testing.T) {
	a := newTestApp(t)
	seed(a, 40)
	h := a.handler()
	get := func(path, host string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if c := get("/", "localhost:8765").Code; c != 200 {
		t.Errorf("index = %d", c)
	}
	if c := get("/", "evil.example").Code; c != 403 {
		t.Errorf("foreign Host header = %d, want 403", c)
	}
	var page struct {
		Total int    `json:"total"`
		Limit int    `json:"limit"`
		Rows  []Test `json:"rows"`
	}
	json.Unmarshal(get("/api/tests?limit=999&offset=30", "127.0.0.1").Body.Bytes(), &page)
	if page.Total != 40 || page.Limit != 100 || len(page.Rows) != 10 {
		t.Errorf("paging: %+v", page)
	}
	var data struct {
		Rows    []Test `json:"rows"`
		OKCount int    `json:"ok_count"`
	}
	json.Unmarshal(get("/api/data", "localhost").Body.Bytes(), &data)
	if data.OKCount != 40 || len(data.Rows) != 40 {
		t.Errorf("api/data: ok=%d rows=%d", data.OKCount, len(data.Rows))
	}
}
