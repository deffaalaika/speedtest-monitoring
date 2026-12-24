package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The README lists every command main.go knows and every source file.
func TestReadmeIsComplete(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	readme, src := read("README.md"), read("main.go")
	_, commands, _ := strings.Cut(readme, "## Commands")
	commands, _, _ = strings.Cut(commands, "\n## ")
	_, usage, _ := strings.Cut(src, "usage: ")
	usage, _, _ = strings.Cut(usage, "\n")
	for _, m := range regexp.MustCompile(`case "([a-z-]+)"`).FindAllStringSubmatch(src, -1) {
		if !strings.Contains(commands, "speedtest-monitoring "+m[1]) {
			t.Errorf("README Commands lacks %q", m[1])
		}
		if !regexp.MustCompile(`[\[ ]` + m[1] + `[\] ]`).MatchString(usage) {
			t.Errorf("the usage line lacks %q", m[1])
		}
	}
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if !strings.HasSuffix(f, "_test.go") && !strings.Contains(readme, "\n"+f+" ") {
			t.Errorf("README Development lacks %s", f)
		}
	}
}
