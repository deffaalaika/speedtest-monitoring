package main

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime settings. Every value can be set through the
// environment or a .env file (see .env.example).
type Config struct {
	SMTPHost string
	SMTPPort int
	SMTPUser string
	SMTPPass string
	AlertTo  string

	Plan     float64       // advertised plan, Mbps
	Interval time.Duration // time between tests (5-60 min)
	Store    time.Duration // how long rows stay in the DB
	Display  time.Duration // time range shown on the dashboard

	Bind         string
	Port         int
	AllowedHosts map[string]bool
	DashboardURL string // address used in emails, "" = localhost

	// Anomaly rules
	MinDown     float64       // Mbps: below this is always an anomaly
	MinUp       float64       // Mbps
	DropRatio   float64       // fraction of the baseline median considered a drop
	PingMax     float64       // ms: ping above this AND 3x baseline is an anomaly
	RetestDelay time.Duration // wait before the confirmation test
	Cooldown    time.Duration // minimum gap between alert emails
	Reminder    time.Duration // re-notify interval while an anomaly lasts

	DataDir string
	Bin     string
}

const (
	baselineN   = 24 // number of recent healthy tests used as the "normal" baseline
	baselineMin = 6  // minimum healthy tests before ratio rules kick in
)

// envValue cleans the right-hand side of a .env line: surrounding quotes go, and so does a comment
// after the value ("30   # minutes"). A # without a space before it belongs to the value, and so does a
// quote in the middle of a quoted one ('it's').
func envValue(s string) string {
	t := strings.TrimSpace(s)
	if t != "" && (t[0] == '"' || t[0] == '\'') {
		for i := 1; i < len(t); i++ {
			if rest := t[i+1:]; t[i] == t[0] && (rest == "" || strings.HasPrefix(strings.TrimSpace(rest), "#") && strings.ContainsAny(rest[:1], " \t")) {
				return t[1:i]
			}
		}
	}
	for _, c := range []string{" #", "\t#"} {
		s, _, _ = strings.Cut(s, c)
	}
	return strings.Trim(strings.TrimSpace(s), `"'`)
}

func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = envValue(v)
		if _, set := os.LookupEnv(k); !set { // real environment wins over .env
			os.Setenv(k, v)
		}
	}
}

func envStr(k, d string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return d
}

func envFloat(k string, d float64) float64 {
	s := strings.TrimSpace(os.Getenv(k))
	if s == "" {
		return d
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s=%q is not a number, using %v\n", k, s, d)
		return d
	}
	return v
}

func envInt(k string, d int) int { return int(envFloat(k, float64(d))) }

func minutes(m float64) time.Duration { return time.Duration(m * float64(time.Minute)) }
func hours(h float64) time.Duration   { return time.Duration(h * float64(time.Hour)) }

// dashboardURL checks the address that goes into emails: a full http or https one, without a login in it.
// The value itself is not logged, it may hold a password.
func dashboardURL(s string) string {
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		fmt.Fprintln(os.Stderr, "DASHBOARD_URL is not an http(s) address without a user name, using localhost")
		return ""
	}
	return u.String()
}

func loadConfig() Config {
	loadDotEnv(envStr("ENV_FILE", ".env"))

	user := envStr("SMTP_USER", "")
	bin := envStr("SPEEDTEST_BIN", "")
	if bin == "" {
		if p, err := exec.LookPath("speedtest"); err == nil {
			bin = p
		} else {
			bin = "/opt/homebrew/bin/speedtest"
		}
	}

	interval := minutes(envFloat("INTERVAL_MIN", 30))
	interval = min(max(interval, 5*time.Minute), time.Hour) // hard cap: 1 hour

	hosts := map[string]bool{"localhost": true, "127.0.0.1": true, "[::1]": true}
	for _, h := range strings.Split(envStr("ALLOWED_HOSTS", ""), ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts[h] = true
		}
	}

	return Config{
		SMTPHost: envStr("SMTP_HOST", "smtp.gmail.com"),
		SMTPPort: envInt("SMTP_PORT", 465),
		SMTPUser: user,
		SMTPPass: strings.ReplaceAll(envStr("SMTP_PASS", ""), " ", ""),
		AlertTo:  envStr("ALERT_TO", user),

		Plan:     envFloat("PLAN_MBPS", 300),
		Interval: interval,
		Store:    hours(envFloat("STORE_DAYS", 30) * 24),
		Display:  hours(envFloat("DISPLAY_H", 48)),

		Bind:         envStr("BIND", "127.0.0.1"),
		Port:         envInt("PORT", 8765),
		AllowedHosts: hosts,
		DashboardURL: dashboardURL(envStr("DASHBOARD_URL", "")),

		MinDown:     envFloat("MIN_DOWN", 100),
		MinUp:       envFloat("MIN_UP", 100),
		DropRatio:   envFloat("DROP_RATIO", 0.5),
		PingMax:     envFloat("PING_MAX", 150),
		RetestDelay: time.Duration(envFloat("RETEST_DELAY", 120) * float64(time.Second)),
		Cooldown:    minutes(envFloat("COOLDOWN_MIN", 60)),
		Reminder:    hours(envFloat("REMINDER_H", 6)),

		DataDir: envStr("DATA_DIR", "data"),
		Bin:     bin,
	}
}
