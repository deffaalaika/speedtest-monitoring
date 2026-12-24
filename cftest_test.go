package main

import (
	"context"
	"net"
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
