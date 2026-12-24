package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// silentCloudflare points the Cloudflare test at a server that accepts connections and never answers.
func silentCloudflare(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		var held []net.Conn // kept, or the garbage collector would hang up on the client
		defer func() {
			for _, c := range held {
				c.Close()
			}
		}()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			held = append(held, c)
		}
	}()
	old := cfHost
	cfHost = "http://" + ln.Addr().String()
	t.Cleanup(func() { cfHost = old; ln.Close() })
}

// Stopping the monitor ends a Cloudflare test that is waiting for an answer.
func TestCloudflareTestStopsWithTheMonitor(t *testing.T) {
	silentCloudflare(t)
	a := newTestApp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan Test, 1)
	go func() { done <- a.runCloudflareTest(ctx) }()
	select {
	case r := <-done:
		if r.OK != 0 || r.Err == "" {
			t.Fatalf("got %+v, want a failed test", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("still waiting for the silent server 3 s after the monitor was stopped")
	}
}

// A silent server during the confirmation test counts as a failed test, so the anomaly is confirmed
// and mailed, and the schedule goes on.
func TestSilentRetestIsAnAnomaly(t *testing.T) {
	silentCloudflare(t)
	old := cfTimeout
	cfTimeout = 300 * time.Millisecond
	defer func() { cfTimeout = old }()
	a := newTestApp(t)
	a.cfg.SMTPUser = "" // sending fails, mail stays queued in the outbox
	a.cfg.Bin, a.cfg.RetestDelay = failingBin(t), time.Millisecond
	done := make(chan struct{})
	go func() { a.cycle(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the scheduler is stuck in the confirmation test")
	}
	var msg string
	a.db.QueryRow("SELECT msg FROM events WHERE kind='anomaly'").Scan(&msg)
	if a.kvGet("alert_active", "") != "loud" || !strings.Contains(msg, "timeout") {
		t.Fatalf("alert %q, event %q", a.kvGet("alert_active", ""), msg)
	}
}

// answeringCloudflare points the Cloudflare test at a server that answers every request with this status.
func answeringCloudflare(t *testing.T, code int) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(code)
		w.Write(make([]byte, 6000)) // an error page
	}))
	old := cfHost
	cfHost = srv.URL
	t.Cleanup(func() { cfHost = old; srv.Close() })
}

// An error page is not a measurement.
func TestCloudflareErrorPageIsNotAResult(t *testing.T) {
	for _, code := range []int{403, 429, 503} {
		answeringCloudflare(t, code)
		if r := newTestApp(t).runCloudflareTest(context.Background()); r.OK != 0 || r.Down != nil || !strings.Contains(r.Err, strconv.Itoa(code)) {
			t.Errorf("HTTP %d: ok=%d err=%q, want a refused test without numbers", code, r.OK, r.Err)
		}
	}
}

// Cloudflare refusing the confirmation test says nothing about Ookla: no blame, no longer wait.
func TestRefusedRetestKeepsTheSchedule(t *testing.T) {
	answeringCloudflare(t, http.StatusTooManyRequests)
	a := newTestApp(t)
	a.cfg.Bin, a.cfg.RetestDelay = failingBin(t), time.Millisecond
	next := time.Now().Add(a.cfg.Interval)
	a.setNextRun(next)
	a.cycle(context.Background())
	if a.throttles != 0 || !a.status().NextRun.Equal(next) {
		t.Errorf("the next test moved by %v", a.status().NextRun.Sub(next))
	}
	var kind, msg string
	a.db.QueryRow("SELECT kind, msg FROM events").Scan(&kind, &msg)
	if kind != "unconfirmed" || strings.Contains(msg, "Ookla") {
		t.Errorf("event %s: %q", kind, msg)
	}
	if got := a.kvGet("alert_active", ""); got != "" || len(a.recentTests(5)) != 1 {
		t.Errorf("alert %q, %d tests stored, want no alert and only the first test", got, len(a.recentTests(5)))
	}
}

// Stopping also ends a speed test whose program left a child behind that keeps the output open.
func TestStoppingEndsTheSpeedTest(t *testing.T) {
	a := newTestApp(t)
	a.cfg.Bin = filepath.Join(t.TempDir(), "slow.sh")
	if err := os.WriteFile(a.cfg.Bin, []byte("#!/bin/sh\nsleep 6\necho done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	a.runTest(ctx)
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("took %v to stop", d)
	}
}
