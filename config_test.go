package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// loadEnvFile runs loadConfig on a .env with this content, without any variable from the real environment.
func loadEnvFile(t *testing.T, content string) Config {
	t.Helper()
	p := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`(?m)^([A-Z_]+)=`).FindAllStringSubmatch(content, -1) {
		t.Setenv(m[1], "") // restores the old value after the test
		os.Unsetenv(m[1])
	}
	t.Setenv("ENV_FILE", p)
	return loadConfig()
}

// Every setting in .env.example can be changed in place, with the comment after it left as it is.
func TestEnvExampleCommentsAreNotPartOfTheValue(t *testing.T) {
	raw, err := os.ReadFile(".env.example")
	if err != nil {
		t.Fatal(err)
	}
	s := regexp.MustCompile(`(?m)^# ([A-Z_]+=)`).ReplaceAllString(string(raw), "$1") // turn every setting on
	for _, r := range [][2]string{
		{"SMTP_PORT=465", "SMTP_PORT=587"}, {"INTERVAL_MIN=30", "INTERVAL_MIN=15"}, {"STORE_DAYS=30", "STORE_DAYS=90"},
		{"DISPLAY_H=48", "DISPLAY_H=24"}, {"MIN_DOWN=100", "MIN_DOWN=50"}, {"DROP_RATIO=0.5", "DROP_RATIO=0.3"},
		{"PING_MAX=150", "PING_MAX=80"}, {"RETEST_DELAY=120", "RETEST_DELAY=60"}, {"COOLDOWN_MIN=60", "COOLDOWN_MIN=30"},
		{"REMINDER_H=6", "REMINDER_H=2"},
	} {
		if !strings.Contains(s, "\n"+r[0]) {
			t.Fatalf(".env.example has no %s", r[0])
		}
		s = strings.Replace(s, "\n"+r[0], "\n"+r[1], 1)
	}
	c := loadEnvFile(t, s)
	for _, x := range []struct {
		name      string
		got, want any
	}{
		{"SMTP_PORT", c.SMTPPort, 587}, {"INTERVAL_MIN", c.Interval, 15 * time.Minute}, {"STORE_DAYS", c.Store, 90 * 24 * time.Hour},
		{"DISPLAY_H", c.Display, 24 * time.Hour}, {"MIN_DOWN", c.MinDown, 50.0}, {"DROP_RATIO", c.DropRatio, 0.3},
		{"PING_MAX", c.PingMax, 80.0}, {"RETEST_DELAY", c.RetestDelay, time.Minute}, {"COOLDOWN_MIN", c.Cooldown, 30 * time.Minute},
		{"REMINDER_H", c.Reminder, 2 * time.Hour}, {"BIND", c.Bind, "127.0.0.1"},
		{"ALLOWED_HOSTS", len(c.AllowedHosts) == 4 && c.AllowedHosts["my-mac.tailnet-name.ts.net"], true},
	} {
		if x.got != x.want {
			t.Errorf("%s = %v, want %v", x.name, x.got, x.want)
		}
	}
}

func TestEnvValue(t *testing.T) {
	for in, want := range map[string]string{
		"30":                  "30",
		" 30   # minutes":     "30",
		"30\t# minutes":       "30",
		"   # nothing set":    "",
		"abcd efgh ijkl mnop": "abcd efgh ijkl mnop",
		"p#ss":                "p#ss",
		"#pass":               "#pass",
		`"a # b"  # quoted`:   "a # b",
		`'8765'`:              "8765",
		`'it's'`:              "it's",
		`'it's'	# quoted`:     "it's",
		`"a"b"`:               `a"b`,
		`"a"#b"`:              `a"#b`,
		"a@example.com":       "a@example.com",
	} {
		if got := envValue(in); got != want {
			t.Errorf("envValue(%q) = %q, want %q", in, got, want)
		}
	}
}

// The shell alias opens the port the app listens on, however the line in .env is written.
func TestShellAliasReadsThePortLikeTheApp(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("no zsh")
	}
	root := t.TempDir()
	if err := os.CopyFS(filepath.Join(root, "scripts"), os.DirFS("scripts")); err != nil {
		t.Fatal(err)
	}
	for _, env := range []string{"PORT=9123", "PORT=9123   # dashboard", `PORT="9123" # dashboard`, "PORT = '9123'", "PORT=", "# PORT=9123", "MIN_UP=5",
		"PORT=\nPORT=9000", "PORT=9123\nPORT=9000", "PORT=9123abc", "PORT=9123.0", "PORT=9123#5", "PORT='9123' x", "PORT=# none", "  PORT=\t9123\t# dashboard\r"} {
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte(env+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PORT", "")
		os.Unsetenv("PORT")
		// nothing on this machine is asked, started or opened: these commands are stand-ins
		out, err := exec.Command(zsh, "-fc", `lsof() { return 0 }; launchctl() { return 1 }; open() { echo "$1" }
			source "$1"; speed-monitoring`, "zsh", filepath.Join(root, "scripts", "shell-alias.zsh")).CombinedOutput()
		want := fmt.Sprintf("http://localhost:%d", loadEnvFile(t, env).Port)
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Errorf("%s: opened %q (%v), want %s", env, got, err, want)
		}
	}
}
