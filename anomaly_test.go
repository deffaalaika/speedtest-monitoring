package main

import (
	"strings"
	"testing"
)

func f(v float64) *float64 { return &v }

func testCfg() Config {
	return Config{MinDown: 100, MinUp: 100, DropRatio: 0.5, PingMax: 150}
}

func TestEvaluate(t *testing.T) {
	base := &Baseline{Down: 260, Up: 270, Ping: 5}
	tests := []struct {
		name string
		t    Test
		base *Baseline
		want string // substring expected in the joined reasons; "" = healthy
	}{
		{"healthy", Test{OK: 1, Down: f(265), Up: f(280), Ping: f(4)}, base, ""},
		{"moderate dip is not an anomaly", Test{OK: 1, Down: f(180), Up: f(280), Ping: f(4)}, base, ""},
		{"below absolute floor", Test{OK: 1, Down: f(90), Up: f(280), Ping: f(4)}, base, "Download 90 Mbps, below minimum"},
		{"relative drop over 50%", Test{OK: 1, Down: f(125), Up: f(280), Ping: f(4)}, base, "down 52%"},
		{"upload floor", Test{OK: 1, Down: f(265), Up: f(17), Ping: f(4)}, base, "Upload 17 Mbps"},
		{"ping spike", Test{OK: 1, Down: f(265), Up: f(280), Ping: f(200)}, base, "Ping up to 200 ms (normal 5 ms)"},
		{"high ping but baseline is high too", Test{OK: 1, Down: f(265), Up: f(280), Ping: f(160)}, &Baseline{Down: 260, Up: 270, Ping: 90}, ""},
		{"no baseline yet, floors still apply", Test{OK: 1, Down: f(50), Up: f(280), Ping: f(4)}, nil, "Download 50 Mbps"},
		{"no baseline, ratio rule skipped", Test{OK: 1, Down: f(150), Up: f(280), Ping: f(4)}, nil, ""},
		{"failed test", Test{OK: 0, Err: "timeout"}, base, "Test failed: timeout"},
		{"failed test without message", Test{OK: 0}, nil, "Test failed: unknown"},
	}
	for _, tc := range tests {
		got := strings.Join(evaluate(tc.t, tc.base, testCfg()), "; ")
		if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %q, want contains %q", tc.name, got, tc.want)
		}
	}
}

func TestMedian(t *testing.T) {
	for _, tc := range []struct {
		in   []float64
		want float64
	}{{nil, 0}, {[]float64{3}, 3}, {[]float64{5, 1, 3}, 3}, {[]float64{4, 1, 3, 2}, 2.5}} {
		if got := median(tc.in); got != tc.want {
			t.Errorf("median(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
