package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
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

func (a *App) apiData() map[string]any {
	rows := a.testsSince(time.Now().Add(-a.cfg.Display))
	var d, u, p []float64
	for _, r := range rows {
		if r.OK == 1 && r.Down != nil {
			d, u, p = append(d, *r.Down), append(u, *r.Up), append(p, *r.Ping)
		}
	}
	st := a.status()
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
		"retention": a.cfg.Display.Seconds(),
		"running":   st.Running,
		"next_run":  unix(st.NextRun),
		"retest_at": unix(st.RetestAt),
		"alert":     a.kvGet("alert_active", ""),
		"baseline":  a.baseline(),
		"rows":      rows,
		"stats":     map[string]*stat{"down": statOf(d), "up": statOf(u), "ping": statOf(p)},
		"ok_count":  len(d),
		"total":     len(rows),
	}
}

// page returns one page of the whole stored history (newest first), not just the dashboard window.
func (a *App) page(r *http.Request, table, order string, scan func(rowScanner) (any, error)) map[string]any {
	clamp := func(key string, def, hi int) int {
		n, err := strconv.Atoi(r.URL.Query().Get(key))
		if err != nil {
			return def
		}
		return min(max(n, 0), hi)
	}
	limit, offset := max(clamp("limit", 15, 100), 1), clamp("offset", 0, 10_000_000)
	var total int
	a.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&total)
	cols := "ts,kind,msg"
	if table == "tests" {
		cols = testCols
	}
	rows, err := a.db.Query(fmt.Sprintf("SELECT %s FROM %s ORDER BY %s LIMIT ? OFFSET ?", cols, table, order), limit, offset)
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
	mux.HandleFunc("GET /api/data", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.apiData()) })
	mux.HandleFunc("GET /api/tests", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, a.page(r, "tests", "ts DESC", func(s rowScanner) (any, error) { return scanTest(s) }))
	})
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, a.page(r, "events", "ts DESC, id DESC", func(s rowScanner) (any, error) {
			var e Event
			err := s.Scan(&e.TS, &e.Kind, &e.Msg)
			return e, err
		}))
	})
	return a.guard(mux)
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

func (a *App) serve(ctx context.Context) error {
	srv := &http.Server{
		Addr:              net.JoinHostPort(a.cfg.Bind, strconv.Itoa(a.cfg.Port)),
		Handler:           a.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
