// Command speedtest-monitoring runs periodic internet speed tests (Ookla CLI),
// keeps the history in SQLite, serves a one-page dashboard and emails you when
// the connection degrades.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

var version = "dev"

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg := loadConfig()
	db, err := openDB(cfg.DataDir)
	if err != nil {
		log.Error("open database", "err", err)
		os.Exit(1)
	}
	defer db.Close()
	a := &App{cfg: cfg, db: db, log: log}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version":
			fmt.Println("speedtest-monitoring", version)
		case "once", "--once": // run one test, print it, store nothing
			json.NewEncoder(os.Stdout).Encode(a.runTest(ctx))
		case "test-mail", "--test-mail": // send a sample alert to check SMTP settings
			a.testMail()
		default:
			fmt.Fprintln(os.Stderr, "usage: speedtest-monitoring [once | test-mail | version]")
			os.Exit(2)
		}
		return
	}

	log.Info("starting", "version", version, "dashboard", fmt.Sprintf("http://localhost:%d", cfg.Port),
		"interval", cfg.Interval, "store", cfg.Store, "speedtest", cfg.Bin)
	go func() {
		if err := a.serve(ctx); err != nil {
			log.Error("http server", "err", err)
			stop()
		}
	}()
	a.run(ctx)
}

func (a *App) testMail() {
	t := Test{TS: 0, OK: 1}
	if recent := a.recentTests(1); len(recent) == 1 && recent[0].OK == 1 {
		t = recent[0]
	} else {
		d, u, p := 121.0, 88.0, 24.0
		t.Down, t.Up, t.Ping, t.Server = &d, &u, &p, "example"
	}
	base := a.baseline()
	if base == nil {
		base = &Baseline{Down: 260, Up: 270, Ping: 10}
	}
	subject, text, body := a.buildMail(kindTest, t, []string{"This is a test email, not a real anomaly"}, base, 0)
	if err := a.sendMail(subject, text, body); err != nil {
		fmt.Fprintln(os.Stderr, "send failed:", err)
		os.Exit(1)
	}
	fmt.Println("sent to", a.cfg.AlertTo)
}
