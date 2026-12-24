package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// make install says "Installed" only when the monitor answers. The install script itself is only read
// here: running it would touch launchd.
func TestInstallWaitsForTheMonitor(t *testing.T) {
	b, err := os.ReadFile("scripts/install-launchd.sh")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	wait, done := strings.LastIndex(s, "\n\"$ROOT/scripts/wait-up.sh\""), strings.Index(s, `echo "Installed.`)
	if wait < 0 || done < wait {
		t.Fatal("install-launchd.sh reports success without asking the monitor")
	}

	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	up := func(url, more string) (string, error) {
		env := filepath.Join(t.TempDir(), ".env")
		if err := os.WriteFile(env, []byte("PORT=\""+url[strings.LastIndex(url, ":")+1:]+"\"  # dashboard\n"+more), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("scripts/wait-up.sh", env)
		cmd.Env = append(os.Environ(), "WAIT=1")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	app := httptest.NewServer(newTestApp(t).handler())
	defer app.Close()
	for _, bind := range []string{"", "BIND=0.0.0.0\n", "BIND='127.0.0.1' # only here\n"} {
		if out, err := up(app.URL, bind); err != nil || out != "" {
			t.Errorf("the monitor is up (%q): %v %s", bind, err, out)
		}
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("{}")) }))
	if _, err := up(other.URL, ""); err == nil {
		t.Error("another program on the port was taken for the monitor")
	}
	other.Close()
	if out, err := up(other.URL, ""); err == nil || !strings.Contains(out, "data/app.log") {
		t.Errorf("nothing listens: %v %q", err, out)
	}
}

// The address the scripts ask is the one the app listens on.
func TestScriptsReadBindLikeTheApp(t *testing.T) {
	for env, want := range map[string]string{
		"": "127.0.0.1", "BIND=": "127.0.0.1", "# BIND=192.0.2.1": "127.0.0.1", "PORT=9000\nBIND = '192.0.2.1' # lan": "192.0.2.1",
		"BIND=\nBIND=192.0.2.1": "127.0.0.1", "BIND=localhost": "localhost", "BIND=0.0.0.0": "127.0.0.1", "BIND=::": "[::1]", "BIND=2001:db8::1": "[2001:db8::1]",
	} {
		p := filepath.Join(t.TempDir(), ".env")
		if err := os.WriteFile(p, []byte(env+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("sh", "scripts/port.sh", p, "BIND").Output()
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Errorf("%s: %q (%v), want %q", fmt.Sprintf("%q", env), got, err, want)
		}
	}
}
