package main

import (
	"compress/gzip"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed web/index.html
var webFS embed.FS

type stat struct {
	Min float64 `json:"min"`
	Med float64 `json:"med"`
	Max float64 `json:"max"`
	Avg float64 `json:"avg"`
}

func statOf(v []float64) *stat {
	if len(v) == 0 {
		return nil
	}
	s := stat{Min: v[0], Max: v[0], Med: median(v)}
	sum := 0.0
	for _, x := range v {
		s.Min, s.Max = min(s.Min, x), max(s.Max, x)
		sum += x
	}
	s.Avg = sum / float64(len(v))
	return &s
}

// rangeOf reads the ?hours= query parameter (any positive number, e.g. 6, 48 or 240).
// Values are clamped to [1 hour, STORE_DAYS]; def is used when the parameter is absent or invalid.
func (a *App) rangeOf(r *http.Request, def time.Duration) time.Duration {
	h, err := strconv.ParseFloat(r.URL.Query().Get("hours"), 64)
	if err != nil || h <= 0 {
		return def
	}
	return min(max(time.Duration(h*float64(time.Hour)), time.Hour), a.cfg.Store)
}

func (a *App) apiData(window time.Duration) map[string]any {
	rows := a.testsSince(time.Now().Add(-window))
	var d, u, p []float64
	for _, r := range rows {
		if r.OK == 1 && r.Down != nil {
			d, u, p = append(d, *r.Down), append(u, *r.Up), append(p, *r.Ping)
		}
	}
	st := a.status()
	last, good, stale := a.latest()
	unix := func(t time.Time) float64 {
		if t.IsZero() {
			return 0
		}
		return float64(t.UnixNano()) / 1e9
	}
	return map[string]any{
		"now":       float64(time.Now().UnixNano()) / 1e9,
		"plan":      a.cfg.Plan,
		"interval":  a.cfg.Interval.Seconds(),
		"retention": window.Seconds(), // the range actually served (after clamping)
		"store":     a.cfg.Store.Seconds(),
		"running":   st.Running,
		"next_run":  unix(st.NextRun),
		"retest_at": unix(st.RetestAt),
		"alert":     a.kvGet("alert_active", ""),
		"baseline":  a.baseline(),
		"maint":     a.listMaint(time.Now().Add(-window).Unix()),
		"grace":     maintGrace.Seconds(),
		"last":      last, // the latest test and the latest good one, also when they are older than the range
		"last_ok":   good,
		"stale":     stale,
		"rows":      rows,
		"stats":     map[string]*stat{"down": statOf(d), "up": statOf(u), "ping": statOf(p)},
		"ok_count":  len(d),
		"total":     len(rows),
	}
}

// latest returns the newest test, the newest successful one (nil when there is none among the last 48),
// and whether the newest is stale: older than two intervals plus two hours. That leaves room for a
// rate-limit rest; past it the scheduler is stuck or was off, even though the process answers.
func (a *App) latest() (last, good *Test, stale bool) {
	recent := a.recentTests(48) // oldest first; also covers a monitor that was off for a day
	for i := len(recent) - 1; i >= 0 && good == nil; i-- {
		if recent[i].OK == 1 && recent[i].Down != nil {
			good = &recent[i]
		}
	}
	if n := len(recent); n > 0 {
		last = &recent[n-1]
		stale = time.Since(time.Unix(last.TS, 0)) > 2*a.cfg.Interval+2*time.Hour
	}
	return last, good, stale
}

// apiSummary is the small status card a dashboard hub (such as homelab) shows for this app.
// status is idle (no tests yet), ok, warn (the latest test failed, looks suspicious, or is stale) or
// alert (a confirmed anomaly is active). The numbers come from the latest successful test, and series
// holds the download speeds of the last 24 hours, oldest first, with null for failed tests.
func (a *App) apiSummary() map[string]any {
	rows := a.testsSince(time.Now().Add(-24 * time.Hour))
	series := make([]*float64, 0, len(rows))
	for _, r := range rows {
		series = append(series, r.Down)
	}

	last, good, stale := a.latest()
	status, updated := "idle", int64(0)
	if last != nil {
		status, updated = "ok", last.TS
		if (last.Flag != "maint" && (last.OK == 0 || last.Flag != "")) || stale {
			status = "warn"
		}
	}
	if a.kvGet("alert_active", "") != "" {
		status = "alert"
	}

	var down, up, ping *float64
	if good != nil {
		down, up, ping = good.Down, good.Up, good.Ping
	}
	return map[string]any{
		"status":   status,
		"updated":  updated,
		"notice":   a.maintNotice(time.Now()),
		"headline": map[string]any{"label": "Download", "value": down, "unit": "Mbps", "target": a.cfg.Plan},
		"metrics": []map[string]any{
			{"label": "Upload", "value": up, "unit": "Mbps"},
			{"label": "Ping", "value": ping, "unit": "ms"},
		},
		"series": series,
	}
}

// page returns one page of the whole stored history (newest first), not just the dashboard window.
// Optional filters: hours (range), status=issues|failed (tests only), sort (tests: newest, oldest,
// down, up, ping; events: newest, oldest). Sort and status values are whitelisted, never interpolated.
func (a *App) page(r *http.Request, table string, scan func(rowScanner) (any, error)) map[string]any {
	clamp := func(key string, def, hi int) int {
		n, err := strconv.Atoi(r.URL.Query().Get(key))
		if err != nil {
			return def
		}
		return min(max(n, 0), hi)
	}
	limit, offset := max(clamp("limit", 15, 100), 1), clamp("offset", 0, 10_000_000)

	where := "ts>=?"
	args := []any{time.Now().Add(-a.rangeOf(r, a.cfg.Store)).Unix()}
	sorts := map[string]string{"newest": "ts DESC", "oldest": "ts ASC"}
	cols := "ts,kind,msg"
	if table == "tests" {
		cols = testCols
		sorts["down"], sorts["up"], sorts["ping"] = "down IS NULL, down ASC", "up IS NULL, up ASC", "ping IS NULL, ping DESC"
		switch r.URL.Query().Get("status") {
		case "issues":
			where += " AND (ok=0 OR COALESCE(flag,'')<>'')"
		case "failed":
			where += " AND ok=0"
		}
	}
	order, ok := sorts[r.URL.Query().Get("sort")]
	if !ok {
		order = sorts["newest"]
	}
	if table == "events" {
		order += ", id " + strings.Fields(order)[1]
	}

	var total int
	a.db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE "+where, args...).Scan(&total)
	rows, err := a.db.Query(fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY %s LIMIT ? OFFSET ?", cols, table, where, order),
		append(args, limit, offset)...)
	out := []any{}
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			if v, err := scan(rows); err == nil {
				out = append(out, v)
			}
		}
	}
	return map[string]any{"total": total, "offset": offset, "limit": limit, "rows": out}
}

type rowScanner interface{ Scan(...any) error }

func (a *App) handler() http.Handler {
	index, _ := webFS.ReadFile("web/index.html")
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(index)
	})
	mux.HandleFunc("GET /api/data", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.apiData(a.rangeOf(r, a.cfg.Display))) })
	mux.HandleFunc("GET /api/summary", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.apiSummary()) })
	mux.HandleFunc("GET /api/tests", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, a.page(r, "tests", func(s rowScanner) (any, error) { return scanTest(s) }))
	})
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, a.page(r, "events", func(s rowScanner) (any, error) {
			var e Event
			err := s.Scan(&e.TS, &e.Kind, &e.Msg)
			return e, err
		}))
	})
	return a.guard(gzipAPI(mux))
}

type gzipWriter struct {
	http.ResponseWriter
	io.Writer
}

func (g gzipWriter) Write(b []byte) (int, error) { return g.Writer.Write(b) }

// gzipAPI compresses JSON responses. A 30-day range is ~1,400 rows, which shrinks about 10x,
// and that matters when the dashboard is opened over a mobile connection.
func gzipAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		zw := gzip.NewWriter(w)
		defer zw.Close()
		next.ServeHTTP(gzipWriter{w, zw}, r)
	})
}

// guard rejects requests whose Host header is not allow-listed (blocks DNS rebinding)
// and sets conservative headers.
func (a *App) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if !a.cfg.AllowedHosts[host] {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// serve answers requests until ctx is cancelled, and returns once the open ones are finished (3 seconds at most).
func (a *App) serve(ctx context.Context) error {
	srv := &http.Server{
		Addr:              net.JoinHostPort(a.cfg.Bind, strconv.Itoa(a.cfg.Port)),
		Handler:           a.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	down := make(chan struct{})
	go func() {
		defer close(down)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	<-down // ListenAndServe returns as soon as the shutdown begins
	return nil
}
