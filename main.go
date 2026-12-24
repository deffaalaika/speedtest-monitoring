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
	"time"
)

var version = "dev"

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg := loadConfig()
	if len(os.Args) > 1 && os.Args[1] == "maint" {
		if err := needDB(cfg.DataDir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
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
		case "once-cf": // one Cloudflare test, print it, store nothing
			json.NewEncoder(os.Stdout).Encode(a.runCloudflareTest(ctx))
		case "maint": // manage planned maintenance windows
			os.Exit(a.maintCLI(os.Args[2:]))
		case "test-mail", "--test-mail": // send a sample alert to check SMTP settings
			a.testMail(ctx)
		default:
			fmt.Fprintln(os.Stderr, "usage: speedtest-monitoring [once | once-cf | maint | test-mail | version]")
			os.Exit(2)
		}
		return
	}

	log.Info("starting", "version", version, "dashboard", fmt.Sprintf("http://localhost:%d", cfg.Port),
		"interval", cfg.Interval, "store", cfg.Store, "speedtest", cfg.Bin)
	served := make(chan struct{})
	go func() {
		defer close(served)
		if err := a.serve(ctx); err != nil {
			log.Error("http server", "err", err)
			stop()
		}
	}()
	a.run(ctx)
	<-served // before the database is closed
}

// testMail sends a sample incident (an alert followed by its recovery) so you can check both
// SMTP settings and how your mail client groups the two into one conversation.
func (a *App) testMail(ctx context.Context) {
	d, u, p := 121.0, 88.0, 24.0
	bad := Test{TS: time.Now().Unix(), OK: 1, Down: &d, Up: &u, Ping: &p, Server: "example", ISP: "example"}
	d2, u2, p2 := 262.0, 281.0, 5.0
	good := Test{TS: bad.TS + 60, OK: 1, Down: &d2, Up: &u2, Ping: &p2, Server: "example", ISP: "example"}
	base := a.baseline()
	if base == nil {
		base = &Baseline{Down: 260, Up: 270, Ping: 10}
	}
	subject := "[Speedtest] Test incident · " + time.Now().Format("02 Jan 15:04:05")
	root := newMsgID()
	for _, m := range []struct {
		kind    mailKind
		t       Test
		reasons []string
		id      string
	}{
		{kindAlert, bad, []string{"This is a test, not a real anomaly"}, root},
		{kindRecovery, good, nil, newMsgID()},
	} {
		_, text, body := a.buildMail(m.kind, m.t, m.reasons, base, bad.TS)
		if err := a.sendMail(ctx, subject, text, body, m.id, root); err != nil {
			fmt.Fprintln(os.Stderr, "send failed:", err)
			os.Exit(1)
		}
	}
	fmt.Println("sent 2 mails (alert + recovery, one thread) to", a.cfg.AlertTo)
}
