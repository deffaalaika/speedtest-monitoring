package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// maintGrace is how long after a window's end a bad test is still treated as part of the
// maintenance (ISPs overrun). A healthy test inside the grace closes the window early.
const maintGrace = 30 * time.Minute

// Maint is a planned maintenance window announced by the ISP. Tests inside it are flagged
// "maint" and never alert, retest or enter the baseline.
type Maint struct {
	ID     int64  `json:"id"`
	Start  int64  `json:"start"`
	End    int64  `json:"end"`
	Note   string `json:"note"`
	Closed bool   `json:"closed"` // ended early: a healthy test showed up in the grace period
	Label  string `json:"label"`  // window in this machine's local time, e.g. "Thu 17 Dec 01:00\u201305:00 WIB"
	EndHM  string `json:"end_hm"` // end time, local, with its date when that is a day or more away
}

// maintPhase is "active" between Start and End, "grace" for maintGrace after End, else "".
// A window that was closed early is never in any phase.
func maintPhase(m Maint, ts int64) string {
	switch {
	case m.Closed:
		return ""
	case ts >= m.Start && ts < m.End:
		return "active"
	case ts >= m.End && ts < m.End+int64(maintGrace.Seconds()):
		return "grace"
	}
	return ""
}

func (a *App) addMaint(start, end int64, note string) (int64, error) {
	if end <= start {
		return 0, fmt.Errorf("end must be after start")
	}
	res, err := a.db.Exec("INSERT INTO maintenance(start,end,note,created) VALUES(?,?,?,?)", start, end, note, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (a *App) listMaint(since int64) []Maint {
	rows, err := a.db.Query("SELECT id,start,end,COALESCE(note,''),closed FROM maintenance WHERE end+?>=? ORDER BY start", int64(maintGrace.Seconds()), since)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []Maint{}
	for rows.Next() {
		var m Maint
		var c int
		if rows.Scan(&m.ID, &m.Start, &m.End, &m.Note, &c) == nil {
			m.Closed = c == 1
			m.Label, m.EndHM = fmtWindow(m), fmtEnd(m.End, time.Now())
			out = append(out, m)
		}
	}
	return out
}

// maintAt returns the window (and its phase) that covers ts, or nil. Windows may touch or overlap, for
// example when the ISP extends one: the one that ends last counts, so a running window always wins over
// one in its grace period.
func (a *App) maintAt(ts int64) (*Maint, string) {
	var last *Maint
	for _, m := range a.listMaint(ts - 86400) {
		if maintPhase(m, ts) != "" && (last == nil || m.End > last.End) {
			last = &m
		}
	}
	if last == nil {
		return nil, ""
	}
	return last, maintPhase(*last, ts)
}

// closeMaint ends every window in its grace period early at ts (the healthy test that proved the line is back).
func (a *App) closeMaint(ts int64) {
	a.db.Exec("UPDATE maintenance SET closed=1, end=? WHERE closed=0 AND end<=? AND end+?>?", ts, ts, int64(maintGrace.Seconds()), ts)
}

// maintGate decides whether test t belongs to a maintenance window. If so it flags and stores it
// (no retest, no alert, no baseline) and returns true; the caller stops. A healthy test in the grace
// period closes the window and returns false so normal handling resumes. A healthy test inside the
// window still clears an alert that was raised before it started.
func (a *App) maintGate(ctx context.Context, t *Test, reasons []string) bool {
	m, phase := a.maintAt(t.TS)
	if m == nil {
		return false
	}
	if phase == "grace" && len(reasons) == 0 {
		a.closeMaint(t.TS)
		a.addEvent("maintenance", "Maintenance over, connection healthy")
		return false
	}
	t.Flag = "maint"
	a.saveTest(*t)
	a.log.Info("test during maintenance", "phase", phase, "ok", t.OK)
	if len(reasons) == 0 && a.kvGet("alert_active", "") != "" {
		a.handleState(ctx, false, *t, nil, a.baseline())
	}
	return true
}

func (a *App) delMaint(id int64) bool {
	res, err := a.db.Exec("DELETE FROM maintenance WHERE id=?", id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// maintNotice is the one-line heads-up for the hub and the page: the running window, or the next
// one starting within two days. Empty when there is nothing to say.
func (a *App) maintNotice(now time.Time) string {
	switch m, phase := a.maintAt(now.Unix()); phase {
	case "active":
		return "Maintenance until " + fmtEnd(m.End, now)
	case "grace":
		return "Maintenance over, still watching"
	}
	for _, m := range a.listMaint(now.Unix()) {
		if !m.Closed && m.Start > now.Unix() && m.Start-now.Unix() < 48*3600 {
			return "Maintenance " + fmtWindow(m)
		}
	}
	return ""
}

// fmtEnd is an end time as seen from another moment: within a day the clock time is enough (23:00–05:00
// ends the next morning), and anything further away needs its date.
func fmtEnd(end int64, from time.Time) string {
	e := time.Unix(end, 0)
	if e.Sub(from) >= 24*time.Hour {
		return e.Format("Mon 2 Jan 15:04")
	}
	return e.Format("15:04")
}

func fmtWindow(m Maint) string {
	s := time.Unix(m.Start, 0)
	return s.Format("Mon 2 Jan 15:04") + "–" + fmtEnd(m.End, s) + time.Unix(m.End, 0).Format(" MST")
}

const maintUsage = `usage: speedtest-monitoring maint list
       speedtest-monitoring maint add "2026-12-17 01:00" "2026-12-17 05:00" [note...]
       speedtest-monitoring maint rm <id>
times are local time of this machine`

// needDB refuses to work on a database that is not there. .env and DATA_DIR are relative to the current
// folder, so from another folder openDB would make a new, empty one that the running monitor never reads.
func needDB(dir string) error {
	p, err := filepath.Abs(filepath.Join(dir, "speedtest.db"))
	if err != nil {
		return err
	}
	if _, err := os.Stat(p); err != nil {
		return fmt.Errorf("no monitor database: %w\nrun this from the folder the monitor runs in (after its first start), or set DATA_DIR", err)
	}
	return nil
}

func (a *App) maintCLI(args []string) int {
	switch {
	case len(args) == 1 && args[0] == "list":
		for _, m := range a.listMaint(0) {
			st := ""
			if m.Closed {
				st = " (closed early)"
			}
			fmt.Printf("%d  %s  %s%s\n", m.ID, fmtWindow(m), m.Note, st)
		}
	case len(args) >= 3 && args[0] == "add":
		s, err1 := time.ParseInLocation("2006-01-02 15:04", args[1], time.Local)
		e, err2 := time.ParseInLocation("2006-01-02 15:04", args[2], time.Local)
		if err1 != nil || err2 != nil {
			fmt.Fprintln(os.Stderr, "bad time, use \"YYYY-MM-DD HH:MM\"")
			return 2
		}
		id, err := a.addMaint(s.Unix(), e.Unix(), strings.Join(args[3:], " "))
		if err != nil {
			fmt.Fprintln(os.Stderr, "add failed:", err)
			return 1
		}
		fmt.Printf("added %d: %s\n", id, fmtWindow(Maint{Start: s.Unix(), End: e.Unix()}))
	case len(args) == 2 && args[0] == "rm":
		var id int64
		if _, err := fmt.Sscan(args[1], &id); err != nil || !a.delMaint(id) {
			fmt.Fprintln(os.Stderr, "no such window")
			return 1
		}
		fmt.Println("removed", id)
	default:
		fmt.Fprintln(os.Stderr, maintUsage)
		return 2
	}
	return 0
}
