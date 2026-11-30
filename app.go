package main

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// App wires config, storage and scheduling together.
type App struct {
	cfg       Config
	db        *sql.DB
	log       *slog.Logger
	lastFlush time.Time

	mu       sync.Mutex
	running  bool
	nextRun  time.Time
	retestAt time.Time
}

type status struct {
	Running  bool
	NextRun  time.Time
	RetestAt time.Time
}

func (a *App) setRunning(v bool) { a.mu.Lock(); a.running = v; a.mu.Unlock() }
func (a *App) setNextRun(t time.Time) {
	a.mu.Lock()
	a.nextRun = t
	a.mu.Unlock()
}
func (a *App) setRetest(t time.Time) { a.mu.Lock(); a.retestAt = t; a.mu.Unlock() }
func (a *App) status() status {
	a.mu.Lock()
	defer a.mu.Unlock()
	return status{a.running, a.nextRun, a.retestAt}
}

// run is the scheduler loop: one test cycle every cfg.Interval until ctx is cancelled.
func (a *App) run(ctx context.Context) {
	next := time.Now().Add(5 * time.Second)
	if last := a.lastTestTS(); last > 0 && time.Since(time.Unix(last, 0)) < a.cfg.Interval {
		next = time.Unix(last, 0).Add(a.cfg.Interval) // resume the schedule after a restart
	}
	a.setNextRun(next)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		if !time.Now().Before(next) {
			next = time.Now().Add(a.cfg.Interval)
			a.setNextRun(next)
			a.cycle(ctx)
			a.prune()
		}
		a.flushOutbox(false)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// cycle runs one test. A suspicious result is only treated as an anomaly after a
// second test, a couple of minutes later, confirms it.
func (a *App) cycle(ctx context.Context) {
	base := a.baseline()
	t := a.runTest(ctx)
	if ctx.Err() != nil {
		return
	}
	reasons := evaluate(t, base, a.cfg)
	if len(reasons) > 0 {
		t.Flag = "suspect"
	}
	a.saveTest(t)
	if t.OK == 1 {
		a.log.Info("test", "down", *t.Down, "up", *t.Up, "ping", *t.Ping, "flag", t.Flag)
	} else {
		a.log.Warn("test failed", "err", t.Err)
	}
	if len(reasons) == 0 {
		a.handleState(false, t, nil, base)
		return
	}
	a.log.Info("suspicious, retesting", "reasons", strings.Join(reasons, "; "), "in", a.cfg.RetestDelay)
	a.setRetest(time.Now().Add(a.cfg.RetestDelay))
	select {
	case <-ctx.Done():
		a.setRetest(time.Time{})
		return
	case <-time.After(a.cfg.RetestDelay):
	}
	a.setRetest(time.Time{})

	t2 := a.runTest(ctx)
	if ctx.Err() != nil {
		return
	}
	reasons2 := evaluate(t2, base, a.cfg)
	confirmed := len(reasons2) > 0
	if confirmed {
		t2.Flag = "anomaly"
	}
	a.saveTest(t2)
	if confirmed {
		t.Flag = "anomaly"
		a.saveTest(t)
		a.addEvent("anomaly", strings.Join(reasons2, "; "))
	} else {
		a.addEvent("blip", "Brief dip, retest normal: "+strings.Join(reasons, "; "))
	}
	a.handleState(confirmed, t2, reasons2, base)
}

// handleState drives the alert state machine: ""(ok) -> "loud" (alerted) / "silent"
// (inside the cooldown, no mail) -> back to "" with a recovery mail when it was loud.
func (a *App) handleState(confirmed bool, t Test, reasons []string, base *Baseline) {
	now := time.Now()
	active := a.kvGet("alert_active", "")
	if confirmed {
		switch {
		case active == "":
			a.kvSet("alert_since", t.TS)
			a.kvSet("alert_last_mail", now.Unix())
			if now.Sub(time.Unix(int64(a.kvFloat("last_alert_ts")), 0)) > a.cfg.Cooldown {
				a.kvSet("alert_active", "loud")
				a.kvSet("last_alert_ts", now.Unix())
				a.queueMail(kindAlert, t, reasons, base, 0)
			} else {
				a.kvSet("alert_active", "silent")
				a.addEvent("suppressed", "Anomaly again, email held back (cooldown)")
			}
		case active == "loud" && now.Sub(time.Unix(int64(a.kvFloat("alert_last_mail")), 0)) > a.cfg.Reminder:
			a.kvSet("alert_last_mail", now.Unix())
			a.queueMail(kindReminder, t, reasons, base, int64(a.kvFloat("alert_since")))
		}
		return
	}
	if active != "" {
		since := int64(a.kvFloat("alert_since"))
		a.kvSet("alert_active", "")
		if active == "loud" {
			a.queueMail(kindRecovery, t, nil, base, since)
		} else {
			a.addEvent("recovery", "Back to normal (no email sent)")
		}
	}
}
