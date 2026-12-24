package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const testTimeout = 180 * time.Second

// errThrottled marks a test Ookla refused ("Too many requests received").
// That says nothing about the connection, so it is never treated as an outage.
const errThrottled = "rate limited by Ookla (too many requests)"

func (t Test) throttled() bool { return t.Err == errThrottled }

// errRefused starts the error of a test that Cloudflare answered with something else than the test data
// (429, 403, 503, ...). The line works well enough to get that answer, so like errThrottled it is never
// treated as an outage, and it is not a measurement either.
const errRefused = "refused by Cloudflare"

func (t Test) refused() bool { return strings.HasPrefix(t.Err, errRefused) }

type ooklaLine struct {
	Type     string `json:"type"`
	Level    string `json:"level"`
	Message  string `json:"message"`
	Download struct {
		Bandwidth float64 `json:"bandwidth"` // bytes per second
	} `json:"download"`
	Upload struct {
		Bandwidth float64 `json:"bandwidth"`
	} `json:"upload"`
	Ping struct {
		Latency float64  `json:"latency"`
		Jitter  *float64 `json:"jitter"`
	} `json:"ping"`
	PacketLoss *float64 `json:"packetLoss"`
	ISP        string   `json:"isp"`
	Server     struct {
		Name     string `json:"name"`
		Location string `json:"location"`
	} `json:"server"`
}

// runTest executes the Ookla CLI once and converts the result to Mbps.
// Failures are returned as a Test with OK=0 and Err set, never as a Go error.
func (a *App) runTest(ctx context.Context) Test {
	t := Test{TS: time.Now().Unix()}
	a.setRunning(true)
	defer a.setRunning(false)

	cctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, a.cfg.Bin, "--accept-license", "--accept-gdpr", "-f", "json")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second // after a kill, do not wait for a child that still holds the output open
	runErr := cmd.Run()

	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		t.Err = "timeout (>180s)"
		return t
	}
	var res *ooklaLine
	logErr := ""
	for _, line := range strings.Split(stdout.String(), "\n") {
		var o ooklaLine
		if json.Unmarshal([]byte(line), &o) != nil {
			continue
		}
		switch {
		case o.Type == "result":
			o := o
			res = &o
		case o.Type == "log" && o.Level == "error":
			logErr = o.Message
		}
	}
	if res == nil {
		msg := logErr
		if msg == "" {
			msg = strings.TrimSpace(stderr.String())
		}
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		if msg == "" {
			msg = "no result"
		}
		if strings.Contains(strings.ToLower(msg), "too many requests") {
			t.Err = errThrottled
			return t
		}
		t.Err = tail(msg, 200)
		return t
	}
	down := res.Download.Bandwidth * 8 / 1e6
	up := res.Upload.Bandwidth * 8 / 1e6
	ping := res.Ping.Latency
	t.OK, t.Down, t.Up, t.Ping, t.Jitter, t.Loss = 1, &down, &up, &ping, res.Ping.Jitter, res.PacketLoss
	t.Server = fmt.Sprintf("%s, %s", res.Server.Name, res.Server.Location)
	t.ISP = res.ISP
	return t
}

func tail(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[len(r)-n:])
	}
	return s
}
