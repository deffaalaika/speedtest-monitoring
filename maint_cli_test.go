package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Run from another folder, the command must not report a window that the monitor will never see.
func TestMaintNeedsTheMonitorsDatabase(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "speedtest-monitoring")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	add := func(folder string) (string, error) {
		c := exec.Command(bin, "maint", "add", "2027-01-10 01:00", "2027-01-10 05:00", "isp")
		c.Dir, c.Env = folder, []string{"PATH=/usr/bin:/bin"}
		out, err := c.CombinedOutput()
		return string(out), err
	}
	monitor, other := t.TempDir(), t.TempDir()
	db, err := openDB(filepath.Join(monitor, "data")) // the monitor has run here
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if out, err := add(monitor); err != nil || !strings.Contains(out, "added 1") {
		t.Errorf("in the monitor's folder: err=%v, output %q", err, out)
	}
	if out, err := add(other); err == nil || !strings.Contains(out, filepath.Join("data", "speedtest.db")) {
		t.Errorf("in another folder: err=%v, output %q", err, out)
	}
	if _, err := os.Stat(filepath.Join(other, "data")); err == nil {
		t.Error("a second database was made in the other folder")
	}
}
