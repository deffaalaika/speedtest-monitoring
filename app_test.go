package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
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

	a.handleState(context.Background(), true, bad, []string{"x"}, nil)
	if got := a.kvGet("alert_active", ""); got != "loud" {
		t.Fatalf("state after first confirmed anomaly = %q, want loud", got)
	}
	a.handleState(context.Background(), true, bad, []string{"x"}, nil) // still bad: no second mail before the reminder interval
	a.handleState(context.Background(), false, good, nil, nil)
	if got := a.kvGet("alert_active", ""); got != "" {
		t.Fatalf("state after recovery = %q, want empty", got)
	}
	var n int
	a.db.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&n)
	if n != 2 { // one alert + one recovery
		t.Fatalf("outbox has %d mails, want 2", n)
	}

	// A new anomaly inside the cooldown must not send a loud alert.
	a.handleState(context.Background(), true, bad, []string{"x"}, nil)
	if got := a.kvGet("alert_active", ""); got != "silent" {
		t.Fatalf("state inside cooldown = %q, want silent", got)
	}
}

// An anomaly that starts inside the cooldown and outlasts it is mailed once the cooldown is over,
// and gets its reminders and its recovery mail like any other.
func TestHeldBackAnomalyIsMailedAfterTheCooldown(t *testing.T) {
	a := newTestApp(t)
	a.cfg.SMTPUser = "" // sending fails, mail stays queued in the outbox
	mails := func() (n int) { a.db.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&n); return }
	wait := func(d time.Duration) { // move everything the state machine remembers into the past
		for _, k := range []string{"last_alert_ts", "alert_last_mail", "alert_since"} {
			a.kvSet(k, int64(a.kvFloat(k))-int64(d.Seconds()))
		}
	}
	bad := Test{TS: time.Now().Unix(), OK: 0, Err: "no route"}
	good := Test{TS: time.Now().Unix(), OK: 1, Down: f(265), Up: f(280), Ping: f(5)}
	a.handleState(context.Background(), true, bad, []string{"x"}, nil) // first outage: mailed
	wait(20 * time.Minute)
	a.handleState(context.Background(), false, good, nil, nil) // back: recovery mail
	wait(20 * time.Minute)
	a.handleState(context.Background(), true, bad, []string{"x"}, nil) // down again after 40 min: held back
	if got := a.kvGet("alert_active", ""); got != "silent" || mails() != 2 {
		t.Fatalf("inside the cooldown: state %q, %d mails, want silent and 2", got, mails())
	}
	wait(30 * time.Minute)
	a.handleState(context.Background(), true, bad, []string{"x"}, nil) // still down after 70 min
	if got := a.kvGet("alert_active", ""); got != "loud" || mails() != 3 {
		t.Fatalf("after the cooldown: state %q, %d mails, want loud and 3", got, mails())
	}
	wait(30 * time.Minute)
	a.handleState(context.Background(), true, bad, []string{"x"}, nil) // no second alert
	if mails() != 3 {
		t.Fatalf("%d mails half an hour later, want 3", mails())
	}
	a.db.Exec("DELETE FROM outbox") // all delivered
	wait(6 * time.Hour)
	a.handleState(context.Background(), true, bad, []string{"x"}, nil) // reminder
	a.handleState(context.Background(), false, good, nil, nil)         // recovery
	if mails() != 2 {
		t.Fatalf("%d mails, want a reminder and a recovery", mails())
	}
}

// A held-back anomaly stays held back during planned maintenance, also when the cooldown ends inside it,
// and is mailed by the first bad test after the maintenance.
func TestHeldBackAnomalyWaitsForTheEndOfMaintenance(t *testing.T) {
	a := newTestApp(t)
	a.cfg.SMTPUser = "" // sending fails, mail stays queued in the outbox
	mails := func() (n int) { a.db.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&n); return }
	now := time.Now()
	a.kvSet("alert_active", "silent")
	a.kvSet("alert_since", now.Add(-90*time.Minute).Unix())
	a.kvSet("last_alert_ts", now.Add(-2*time.Hour).Unix()) // the cooldown is over
	id, err := a.addMaint(now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix(), "")
	if err != nil {
		t.Fatal(err)
	}
	silentCloudflare(t)
	old := cfTimeout
	cfTimeout = 100 * time.Millisecond
	defer func() { cfTimeout = old }()
	a.cfg.Bin, a.cfg.RetestDelay = failingBin(t), time.Millisecond
	a.cycle(context.Background())
	if got := a.kvGet("alert_active", ""); got != "silent" || mails() != 0 {
		t.Fatalf("during maintenance: state %q, %d mails, want silent and 0", got, mails())
	}
	a.delMaint(id)
	a.cycle(context.Background())
	if got := a.kvGet("alert_active", ""); got != "loud" || mails() != 1 {
		t.Fatalf("after maintenance: state %q, %d mails, want loud and 1", got, mails())
	}
}

// Short outages inside the cooldown never send a mail, however many there are.
func TestShortOutagesInsideTheCooldownAreNotMailed(t *testing.T) {
	a := newTestApp(t)
	a.cfg.SMTPUser = ""
	a.kvSet("last_alert_ts", time.Now().Add(-30*time.Minute).Unix())
	bad := Test{TS: time.Now().Unix(), OK: 0, Err: "no route"}
	good := Test{TS: time.Now().Unix(), OK: 1, Down: f(265), Up: f(280), Ping: f(5)}
	for range 3 {
		a.handleState(context.Background(), true, bad, []string{"x"}, nil)
		a.handleState(context.Background(), false, good, nil, nil)
	}
	a.kvSet("last_alert_ts", time.Now().Add(-2*time.Hour).Unix())
	a.handleState(context.Background(), false, good, nil, nil) // the cooldown is over and the line is fine
	var n int
	a.db.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&n)
	if n != 0 {
		t.Fatalf("%d mails, want none", n)
	}
}

// A clock that was ahead when the last alert went out must not hold back alerts until it is that late again.
func TestLastAlertInTheFutureDoesNotHoldBackAlerts(t *testing.T) {
	a := newTestApp(t)
	a.cfg.SMTPUser = ""
	a.kvSet("last_alert_ts", time.Now().Add(48*time.Hour).Unix())
	a.handleState(context.Background(), true, Test{TS: time.Now().Unix(), OK: 0, Err: "no route"}, []string{"x"}, nil)
	if got := a.kvGet("alert_active", ""); got != "loud" {
		t.Fatalf("state %q, want loud", got)
	}

	// The same for the reminders of an alert that is still going on.
	a.db.Exec("DELETE FROM outbox")
	a.kvSet("alert_last_mail", time.Now().Add(48*time.Hour).Unix())
	a.handleState(context.Background(), true, Test{TS: time.Now().Unix(), OK: 0, Err: "no route"}, []string{"x"}, nil)
	var n int
	a.db.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&n)
	if n != 1 {
		t.Fatalf("%d mails, want a reminder", n)
	}
}

func TestMailsOfTheSameDayShareAThread(t *testing.T) {
	a := newTestApp(t)
	a.cfg.SMTPUser = "" // keep mails queued
	bad := Test{TS: time.Now().Unix(), OK: 1, Down: f(40), Up: f(280), Ping: f(5)}
	good := Test{TS: time.Now().Unix() + 60, OK: 1, Down: f(265), Up: f(280), Ping: f(5)}
	a.handleState(context.Background(), true, bad, []string{"x"}, nil)
	a.handleState(context.Background(), false, good, nil, nil)
	// a second incident later the same day: cooldown would hold the mail back, so lift it
	a.kvSet("last_alert_ts", int64(0))
	a.handleState(context.Background(), true, bad, []string{"x"}, nil)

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
	a.handleState(context.Background(), true, bad, []string{"x"}, nil)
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

func TestRangeFilterAndSort(t *testing.T) {
	a := newTestApp(t)
	now := time.Now().Unix()
	// 10 days of hourly tests: newest 5 days fast, older ones slow; one failure and one flagged blip
	for i := 0; i < 240; i++ {
		d := 265.0
		if i < 120 {
			d = 150
		}
		a.saveTest(Test{TS: now - 1800 - int64(239-i)*3600, OK: 1, Down: f(d + float64(i%7)), Up: f(280), Ping: f(5), Server: "s"})
	}
	a.saveTest(Test{TS: now - 100, OK: 0, Err: "timeout"})
	a.saveTest(Test{TS: now - 200, OK: 1, Down: f(60), Up: f(280), Ping: f(5), Flag: "anomaly"})
	h := a.handler()
	get := func(path string, v any) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "localhost"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if v != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
		}
		return rec
	}
	type pageT struct {
		Total int    `json:"total"`
		Rows  []Test `json:"rows"`
	}

	var p pageT
	get("/api/tests?limit=100&hours=24", &p) // last 24 h: 24 hourly + 2 extra
	if p.Total != 26 {
		t.Errorf("hours=24 -> %d rows, want 26", p.Total)
	}
	get("/api/tests?limit=100&hours=100000", &p) // clamped to STORE_DAYS (30), so everything
	if p.Total != 242 {
		t.Errorf("huge range -> %d rows, want 242", p.Total)
	}
	get("/api/tests?status=issues&limit=100", &p)
	if p.Total != 2 {
		t.Errorf("status=issues -> %d, want 2", p.Total)
	}
	get("/api/tests?status=failed", &p)
	if p.Total != 1 || p.Rows[0].OK != 0 {
		t.Errorf("status=failed -> %+v", p)
	}
	get("/api/tests?sort=down&limit=3", &p) // slowest download first, failed tests (NULL) last
	if len(p.Rows) != 3 || *p.Rows[0].Down != 60 {
		t.Errorf("sort=down first row: %+v", p.Rows)
	}
	get("/api/tests?sort=oldest&limit=1", &p)
	if p.Rows[0].TS >= now-239*3600+1 {
		t.Errorf("sort=oldest returned a recent row: %d", p.Rows[0].TS)
	}
	get("/api/tests?"+url.Values{"sort": {"ts; DROP TABLE tests"}, "status": {"x'"}}.Encode(), &p) // unknown values fall back to defaults
	if p.Total != 242 {
		t.Errorf("garbage params changed the result: %d", p.Total)
	}

	var data struct {
		Retention float64 `json:"retention"`
		Store     float64 `json:"store"`
		Total     int     `json:"total"`
	}
	get("/api/data", &data) // default window = DISPLAY_H (48 h)
	if data.Retention != 48*3600 || data.Total != 50 {
		t.Errorf("default window: retention=%v total=%d, want 48h / 50", data.Retention, data.Total)
	}
	get("/api/data?hours=168", &data)
	if data.Retention != 168*3600 || data.Total != 170 {
		t.Errorf("7 days: retention=%v total=%d, want 168h / 170", data.Retention, data.Total)
	}
	get("/api/data?hours=99999", &data)
	if data.Retention != data.Store {
		t.Errorf("range must be clamped to the store: %v vs %v", data.Retention, data.Store)
	}
	get("/api/data?hours=-5", &data)
	if data.Retention != 48*3600 {
		t.Errorf("invalid range should fall back to default, got %v", data.Retention)
	}
}

func TestGzipAPI(t *testing.T) {
	a := newTestApp(t)
	seed(a, 50)
	req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req.Host = "localhost"
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	a.handler().ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("response not gzipped")
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.NewDecoder(zr).Decode(&v); err != nil || v["plan"] == nil {
		t.Fatalf("gzipped body is not valid JSON: %v", err)
	}
}

func TestThrottleIsNotAnOutage(t *testing.T) {
	a := newTestApp(t)
	if a.handleThrottle(Test{OK: 0, Err: "boom"}) {
		t.Fatal("ordinary failure must not count as throttle")
	}
	if !a.handleThrottle(Test{OK: 0, Err: errThrottled}) {
		t.Fatal("rate limit not detected")
	}
	if got := a.throttleWait(); got != minThrottleWait {
		t.Fatalf("first wait = %v, want %v", got, minThrottleWait)
	}
	for i := 0; i < 6; i++ {
		a.handleThrottle(Test{Err: errThrottled})
	}
	if got := a.throttleWait(); got != maxThrottleWait {
		t.Fatalf("wait = %v, want cap %v", got, maxThrottleWait)
	}
	if n := len(a.testsSince(time.Now().Add(-time.Hour))); n != 0 {
		t.Fatalf("throttled tests must not be stored, got %d", n)
	}
}

func TestCloudflare429IsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("bytes") != "0" && r.URL.Path == "/__down" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Server-Timing", "cfSpeedEdge;dur=2, cfSpeedWorker;dur=21")
		w.Write(nil)
	}))
	defer srv.Close()
	old := cfHost
	cfHost = srv.URL
	defer func() { cfHost = old }()
	a := newTestApp(t)
	if got := a.runCloudflareTest(context.Background()); !got.refused() {
		t.Fatalf("429 not mapped to a refusal: %+v", got)
	}
	if got := serverTimingMs("cfSpeedEdge;dur=2, cfSpeedWorker;dur=21"); got != 23 {
		t.Fatalf("serverTimingMs = %v, want 23", got)
	}
}

func TestSummaryForHub(t *testing.T) {
	a := newTestApp(t)
	h := a.handler()
	sum := func() (s struct {
		Status   string `json:"status"`
		Headline struct {
			Label  string   `json:"label"`
			Value  *float64 `json:"value"`
			Unit   string   `json:"unit"`
			Target float64  `json:"target"`
		} `json:"headline"`
		Metrics []struct {
			Label string   `json:"label"`
			Value *float64 `json:"value"`
		} `json:"metrics"`
		Series  []*float64 `json:"series"`
		Updated int64      `json:"updated"`
	}) {
		req := httptest.NewRequest(http.MethodGet, "/api/summary", nil)
		req.Host = "localhost"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("summary = %d", rec.Code)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	if s := sum(); s.Status != "idle" || s.Headline.Value != nil {
		t.Fatalf("empty db: %+v", s)
	}

	seed(a, 10)
	s := sum()
	if s.Status != "ok" || s.Headline.Value == nil || *s.Headline.Value != 265 || s.Headline.Target != 300 {
		t.Fatalf("healthy: %+v", s)
	}
	if len(s.Metrics) != 2 || s.Metrics[0].Label != "Upload" || *s.Metrics[1].Value != 5 {
		t.Fatalf("metrics: %+v", s.Metrics)
	}
	if len(s.Series) != 10 || s.Updated == 0 {
		t.Fatalf("series=%d updated=%d", len(s.Series), s.Updated)
	}

	// A failed latest test keeps the last good numbers but warns, and leaves a gap in the series.
	a.saveTest(Test{TS: time.Now().Unix() + 1, OK: 0, Err: "timeout"})
	s = sum()
	if s.Status != "warn" || *s.Headline.Value != 265 || s.Series[len(s.Series)-1] != nil {
		t.Fatalf("failed latest: %+v", s)
	}

	a.kvSet("alert_active", "loud")
	if s := sum(); s.Status != "alert" {
		t.Fatalf("alert: %q", s.Status)
	}
}

func TestSummaryStaleAndAllFailed(t *testing.T) {
	a := newTestApp(t)
	h := a.handler()
	get := func() (s struct {
		Status   string `json:"status"`
		Headline struct {
			Value *float64 `json:"value"`
		} `json:"headline"`
	}) {
		req := httptest.NewRequest(http.MethodGet, "/api/summary", nil)
		req.Host = "localhost"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		json.Unmarshal(rec.Body.Bytes(), &s)
		return s
	}
	// Last good test 4 hours ago with a 30 min interval: the scheduler is stuck.
	a.saveTest(Test{TS: time.Now().Add(-4 * time.Hour).Unix(), OK: 1, Down: f(265), Up: f(280), Ping: f(5)})
	if s := get(); s.Status != "warn" || s.Headline.Value == nil {
		t.Fatalf("stale: %+v", s)
	}
	// 48 failures in a row: no good numbers left in the window, so the headline is null.
	now := time.Now().Unix()
	for i := 0; i < 48; i++ {
		a.saveTest(Test{TS: now - int64(47-i)*60, OK: 0, Err: "timeout"})
	}
	if s := get(); s.Status != "warn" || s.Headline.Value != nil {
		t.Fatalf("all failed: %+v", s)
	}
}

func TestPageLinksKit(t *testing.T) {
	a := newTestApp(t)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	a.handler().ServeHTTP(rec, req)
	body := rec.Body.String()
	for _, want := range []string{`<link rel="stylesheet" href="/assets/kit.css">`, `<script src="/assets/kit.js" defer></script>`, `kit.onRefresh = `, `--bg:#07080a`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	for _, bad := range []string{"text-transform:uppercase", "--mono:"} {
		if strings.Contains(body, bad) {
			t.Errorf("page still has %s", bad)
		}
	}
}

func TestPageVarsAreDefined(t *testing.T) {
	page, _ := webFS.ReadFile("web/index.html")
	defined := map[string]bool{}
	for _, m := range regexp.MustCompile(`(--[a-z0-9-]+)\s*:`).FindAllStringSubmatch(string(page), -1) {
		defined[m[1]] = true
	}
	for _, m := range regexp.MustCompile(`var\((--[a-z0-9-]+)`).FindAllStringSubmatch(string(page), -1) {
		if !defined[m[1]] {
			t.Errorf("var(%s) is used but not defined in the page, so it breaks without the hub's kit", m[1])
		}
	}
	for _, m := range regexp.MustCompile(`css\('(--[a-z0-9-]+)'\)`).FindAllStringSubmatch(string(page), -1) {
		if !defined[m[1]] {
			t.Errorf("charts read %s, which the page does not define", m[1])
		}
	}
}

// The page header is about now: it needs the latest tests also when the chosen range has none.
func TestDataCarriesTheLatestTestsForAnyRange(t *testing.T) {
	a := newTestApp(t)
	get := func() (d struct {
		Rows   []Test `json:"rows"`
		Last   *Test  `json:"last"`
		LastOK *Test  `json:"last_ok"`
		Stale  bool   `json:"stale"`
	}) {
		req := httptest.NewRequest(http.MethodGet, "/api/data?hours=6", nil)
		req.Host = "localhost"
		rec := httptest.NewRecorder()
		a.handler().ServeHTTP(rec, req)
		if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := get(); d.Last != nil || d.LastOK != nil || d.Stale {
		t.Fatalf("empty database: %+v", d)
	}
	old := time.Now().Add(-9 * time.Hour).Unix()
	a.saveTest(Test{TS: old, OK: 1, Down: f(265), Up: f(280), Ping: f(5)})
	a.saveTest(Test{TS: old + 1800, OK: 0, Err: "timeout"})
	d := get()
	if len(d.Rows) != 0 || !d.Stale {
		t.Fatalf("rows=%d stale=%v, want no rows and stale", len(d.Rows), d.Stale)
	}
	if d.Last == nil || d.Last.TS != old+1800 || d.LastOK == nil || d.LastOK.TS != old {
		t.Fatalf("last=%+v last_ok=%+v", d.Last, d.LastOK)
	}
}

// Mail is read on a phone, where localhost is the phone itself.
func TestMailLinksToTheConfiguredAddress(t *testing.T) {
	t.Setenv("ENV_FILE", "/dev/null")
	t.Setenv("DASHBOARD_URL", "http://my-machine/speed/")
	a := newTestApp(t)
	bad := Test{TS: time.Now().Unix(), OK: 0, Err: "timeout"}
	_, text, _ := a.buildMail(kindAlert, bad, []string{"x"}, nil, 0)
	if !strings.Contains(text, "http://localhost:8765 (only on the machine that runs the monitor)") {
		t.Errorf("without DASHBOARD_URL the text must say where the link opens:\n%s", text)
	}
	a.cfg = loadConfig()
	_, text, body := a.buildMail(kindAlert, bad, []string{"x"}, nil, 0)
	if !strings.Contains(text, "Dashboard: http://my-machine/speed/\n") || !strings.Contains(body, `href="http://my-machine/speed/"`) {
		t.Errorf("the mail does not link to DASHBOARD_URL:\n%s\n%s", text, body)
	}
}

// Only a web address may become the link in a mail; anything else keeps the default.
func TestDashboardURLIsValidated(t *testing.T) {
	t.Setenv("ENV_FILE", "/dev/null")
	for in, want := range map[string]string{
		"":                       "",
		"http://my-machine/":     "http://my-machine/",
		"https://example.com/s/": "https://example.com/s/",
		"my-machine":             "",
		"my-machine:8765":        "",
		"javascript:alert(1)":    "",
		"file:///etc/hosts":      "",
		"http://":                "",
		"http://:8765":           "",
		"http://me:secret@host/": "",
		"http://my machine/":     "",
	} {
		t.Setenv("DASHBOARD_URL", in)
		if got := loadConfig().DashboardURL; got != want {
			t.Errorf("DASHBOARD_URL=%q gave %q, want %q", in, got, want)
		}
	}
}

// Emails are plain black on white: greys only, nothing below 13px, no tracked capitals, one bold figure.
func TestMailIsNeutral(t *testing.T) {
	a := newTestApp(t)
	seed(a, 10)
	a.saveTest(Test{TS: time.Now().Unix() + 1, OK: 0, Err: "timeout"})
	a.saveTest(Test{TS: time.Now().Unix() + 2, OK: 1, Down: f(40), Up: f(30), Ping: f(25), Flag: "anomaly"})
	for _, kind := range []mailKind{kindAlert, kindReminder, kindRecovery, kindTest} {
		_, text, body := a.buildMail(kind, Test{TS: time.Now().Unix(), OK: 1, Down: f(40), Up: f(30), Ping: f(25)}, []string{"Download <low>"}, a.baseline(), 1)
		for _, m := range regexp.MustCompile(`#([0-9a-f]{2})([0-9a-f]{2})([0-9a-f]{2})\b`).FindAllStringSubmatch(body, -1) {
			if m[1] != m[2] || m[2] != m[3] {
				t.Errorf("%s: %s is a colour", kind, m[0])
			}
		}
		for _, m := range regexp.MustCompile(`font-size:(\d+)px`).FindAllStringSubmatch(body, -1) {
			if n, _ := strconv.Atoi(m[1]); n < 13 {
				t.Errorf("%s: text at %dpx", kind, n)
			}
		}
		title := mailTitles[kind]
		if up := strings.ToUpper(title); strings.Contains(body, up) || strings.Contains(text, up) || strings.Contains(body, "letter-spacing") {
			t.Errorf("%s: the title is in tracked capitals", kind)
		}
		if n := strings.Count(body, "font-weight:600") + strings.Count(body, "font-weight:700"); n != 1 {
			t.Errorf("%s: %d bold pieces, want one", kind, n)
		}
		if !strings.Contains(body, title) || !strings.Contains(body, "Download &lt;low&gt;") {
			t.Errorf("%s: title or escaped reason missing", kind)
		}
	}
}
