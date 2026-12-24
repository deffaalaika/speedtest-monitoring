package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// Stopping lets a request that is being answered finish; only then may the database be closed.
func TestStoppingFinishesOpenRequests(t *testing.T) {
	a := newTestApp(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0") // borrow a free port
	if err != nil {
		t.Fatal(err)
	}
	a.cfg.Bind, a.cfg.Port = "127.0.0.1", ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	served := make(chan error, 1)
	go func() { served <- a.serve(ctx) }()
	url := fmt.Sprintf("http://127.0.0.1:%d", a.cfg.Port)
	for i := 0; ; i++ {
		if resp, err := http.Get(url + "/"); err == nil {
			resp.Body.Close()
			break
		} else if i == 50 {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	busy, err := a.db.Begin() // takes the only connection, so the request below has to wait
	if err != nil {
		t.Fatal(err)
	}
	answer := make(chan error, 1)
	go func() {
		resp, err := http.Get(url + "/api/summary")
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		answer <- err
	}()
	time.Sleep(200 * time.Millisecond)
	stop()
	select {
	case <-served:
		t.Error("the server reported it was done with a request still open")
	case <-time.After(300 * time.Millisecond):
	}
	busy.Rollback()
	if err := <-answer; err != nil {
		t.Errorf("the open request was cut off: %v", err)
	}
	if !t.Failed() {
		if err := <-served; err != nil {
			t.Error(err)
		}
	}
}
