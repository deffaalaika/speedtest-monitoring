package main

import (
	"bufio"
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
		v = strings.Trim(strings.TrimSpace(v), `"'`)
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
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(k)), 64); err == nil {
		return v
	}
	return d
}

func envInt(k string, d int) int { return int(envFloat(k, float64(d))) }

func minutes(m float64) time.Duration { return time.Duration(m * float64(time.Minute)) }
func hours(h float64) time.Duration   { return time.Duration(h * float64(time.Hour)) }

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
