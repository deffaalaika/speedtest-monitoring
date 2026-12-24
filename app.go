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
	nextFlush time.Time           // no mail retry before this
	delivered map[int64]bool      // sent, but the outbox row could not be deleted yet
	hold      map[int64]time.Time // mails not to try again before this

	mu       sync.Mutex
	running  bool
	nextRun  time.Time
	retestAt time.Time

	throttles int // consecutive Ookla rate-limit refusals
}

const (
	maxThrottleWait = 2 * time.Hour
	minThrottleWait = 90 * time.Minute // Ookla needs ~1.5 h without tests to recover
)

// throttleWait is how long to pause after the n-th consecutive refusal:
// 2x, 4x, ... the interval, capped at maxThrottleWait.
func (a *App) throttleWait() time.Duration {
	return min(max(a.cfg.Interval<<min(a.throttles, 4), minThrottleWait), maxThrottleWait)
}

// ooklaThrottled backs the schedule off after an Ookla refusal that was covered
// by the Cloudflare fallback.
func (a *App) ooklaThrottled() {
	a.throttles++
	a.setNextRun(time.Now().Add(a.throttleWait()))
}

// handleThrottle records a refused test as an event (not as a failed test, not
// as an anomaly) and returns true so the caller stops the cycle.
func (a *App) handleThrottle(t Test) bool {
	if !t.throttled() {
		return false
	}
	a.throttles++
	wait := a.throttleWait()
	a.log.Warn("ookla rate limit, backing off", "wait", wait)
	a.addEvent("throttled", "Ookla rate limit hit, test skipped. Next try in "+wait.Round(time.Minute).String())
	a.setNextRun(time.Now().Add(wait))
	return true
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
	for ctx.Err() == nil {
		if !time.Now().Before(next) {
			next = time.Now().Add(a.cfg.Interval)
			a.setNextRun(next)
			a.cycle(ctx)
			if a.throttles > 0 {
				next = a.status().NextRun // cycle pushed it out
			}
			a.prune()
		}
		a.flushOutbox(ctx, false)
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
	fellBack := false
	if t.throttled() && ctx.Err() == nil {
		a.log.Warn("ookla rate limit, falling back to Cloudflare")
		cf := a.runCloudflareTest(ctx)
		if cf.OK == 1 {
			a.addEvent("fallback", "Ookla rate limit hit, used Cloudflare for this test")
			t, fellBack = cf, true
			a.ooklaThrottled() // still back off Ookla
		} // else t stays Ookla's refusal, and handleThrottle below skips this round
	}
	if ctx.Err() != nil || a.handleThrottle(t) {
		return
	}
	if !fellBack {
		a.throttles = 0
	}
	reasons := evaluate(t, base, a.cfg)
	if a.maintGate(ctx, &t, reasons) {
		return
	}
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
		a.handleState(ctx, false, t, nil, base)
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

	// The confirmation test uses Cloudflare so it never spends Ookla's hourly budget.
	t2 := a.runCloudflareTest(ctx)
	if ctx.Err() != nil {
		return
	}
	if t2.refused() {
		// Cannot confirm. Do not alert on an unconfirmed dip; the next run, at its usual time, decides.
		a.addEvent("unconfirmed", "Bad result not confirmed, retest "+t2.Err+": "+strings.Join(reasons, "; "))
		return
	}
	reasons2 := evaluate(t2, base, a.cfg)
	if a.maintGate(ctx, &t2, reasons2) { // maintenance began while waiting for the confirmation
		t.Flag = "maint"
		a.saveTest(t)
		return
	}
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
	a.handleState(ctx, confirmed, t2, reasons2, base)
}

// handleState drives the alert state machine: ""(ok) -> "loud" (alerted) / "silent"
// (inside the cooldown, no mail yet; "loud" if it outlasts the cooldown) -> back to "" with a recovery mail when it was loud.
func (a *App) handleState(ctx context.Context, confirmed bool, t Test, reasons []string, base *Baseline) {
	now := time.Now()
	active := a.kvGet("alert_active", "")
	if confirmed {
		if active == "" {
			a.kvSet("alert_since", t.TS)
		}
		over := func(key string, wait time.Duration) bool { // a time in the future means the clock was wrong back then
			last := time.Unix(int64(a.kvFloat(key)), 0)
			return now.Sub(last) > wait || last.After(now)
		}
		cooled := over("last_alert_ts", a.cfg.Cooldown)
		switch {
		case active != "loud" && cooled: // new, or held back until now: the cooldown delays a mail, it never cancels it
			a.kvSet("alert_active", "loud")
			a.kvSet("last_alert_ts", now.Unix())
			a.kvSet("alert_last_mail", now.Unix())
			a.queueMail(ctx, kindAlert, t, reasons, base, 0)
		case active == "":
			a.kvSet("alert_active", "silent")
			a.addEvent("suppressed", "Anomaly again, email held back (cooldown)")
		case active == "loud" && over("alert_last_mail", a.cfg.Reminder):
			a.kvSet("alert_last_mail", now.Unix())
			a.queueMail(ctx, kindReminder, t, reasons, base, int64(a.kvFloat("alert_since")))
		}
		return
	}
	if active != "" {
		since := int64(a.kvFloat("alert_since"))
		a.kvSet("alert_active", "")
		if active == "loud" {
			a.queueMail(ctx, kindRecovery, t, nil, base, since)
		} else {
			a.addEvent("recovery", "Back to normal (no email sent)")
		}
	}
}
