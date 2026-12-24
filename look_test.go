package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Nothing below 13px, form fields at 16px on a touch screen (iPhone Safari zooms in on smaller ones),
// and every kind of event has a name on the page.
func TestPageTypeAndEventNames(t *testing.T) {
	raw, err := webFS.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	if m := regexp.MustCompile(`(font-size:|font = ')(\d|1[0-2])px`).FindString(page); m != "" {
		t.Errorf("text below 13px: %s", m)
	}
	if !strings.Contains(page, "@media(pointer:coarse){select{font-size:16px") {
		t.Error("select is below 16px on a touch screen")
	}
	names := regexp.MustCompile(`const L = \{[^}]*\}`).FindString(page)
	files, _ := os.ReadDir(".")
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		src, _ := os.ReadFile(f.Name())
		for _, m := range regexp.MustCompile(`addEvent\("([a-z]+)"`).FindAllStringSubmatch(string(src), -1) {
			if !strings.Contains(names, m[1]+":") {
				t.Errorf("event %q (%s) has no name on the page", m[1], f.Name())
			}
		}
	}
}
