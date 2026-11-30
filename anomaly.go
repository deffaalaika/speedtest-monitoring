package main

import "fmt"

// evaluate returns the reasons a test looks anomalous (empty = healthy).
// It is a pure function so the rules are easy to unit test.
func evaluate(t Test, base *Baseline, c Config) []string {
	if t.OK == 0 || t.Down == nil || t.Up == nil || t.Ping == nil {
		reason := t.Err
		if reason == "" {
			reason = "unknown"
		}
		return []string{"Test failed: " + reason}
	}
	var out []string
	check := func(label string, v, floor float64, norm *float64) {
		switch {
		case v < floor:
			out = append(out, fmt.Sprintf("%s %.0f Mbps, below minimum %.0f Mbps", label, v, floor))
		case norm != nil && v < *norm*c.DropRatio:
			out = append(out, fmt.Sprintf("%s %.0f Mbps, down %.0f%% from normal (%.0f Mbps)", label, v, 100*(1-v/(*norm)), *norm))
		}
	}
	var nd, nu *float64
	if base != nil {
		nd, nu = &base.Down, &base.Up
	}
	check("Download", *t.Down, c.MinDown, nd)
	check("Upload", *t.Up, c.MinUp, nu)

	if p := *t.Ping; p > c.PingMax && (base == nil || p > 3*base.Ping) {
		norm := ""
		if base != nil {
			norm = fmt.Sprintf(" (normal %.0f ms)", base.Ping)
		}
		out = append(out, fmt.Sprintf("Ping up to %.0f ms%s", p, norm))
	}
	return out
}
