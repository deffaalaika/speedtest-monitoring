package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// Native speed test against Cloudflare's public speed endpoints. It is the
// fallback and retest source, so Ookla's rate limit only applies to scheduled tests.
//
// Method: several parallel HTTP/1.1 connections (HTTP/2 would multiplex them onto
// one TCP stream), a warm-up window that is thrown away, then the mean rate over
// the remaining window. Bytes are counted on the wire side of each stream.
var cfHost = "https://speed.cloudflare.com" // a var so tests can point it elsewhere

// cfTimeout bounds a whole Cloudflare test. The scheduler waits for it, so a peer that accepts the
// connection and then stays silent must not stop the monitor. A healthy test takes about 20 seconds.
var cfTimeout = 90 * time.Second

const (
	cfStreams  = 6
	cfWarmup   = 2 * time.Second
	cfDuration = 8 * time.Second // per direction, warm-up included. Cloudflare rate-limits too (HTTP 429), keep it light
	cfPings    = 12
	cfChunk    = 50_000_000 // bytes requested per download call
	cfUpChunk  = 8_000_000  // bytes per upload POST
)

func cfClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSClientConfig:     &tls.Config{},
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{}, // no HTTP/2
		MaxIdleConnsPerHost: cfStreams + 2,
		DisableCompression:  true,
	}}
}

// counter tracks bytes moved and when each sample was taken.
type counter struct{ n atomic.Int64 }

// rate runs work on all streams until the deadline and returns Mbps measured after warm-up.
func rate(ctx context.Context, c *counter, work func(context.Context)) float64 {
	cctx, cancel := context.WithTimeout(ctx, cfDuration)
	defer cancel()
	done := make(chan struct{}, cfStreams)
	for i := 0; i < cfStreams; i++ {
		go func() { work(cctx); done <- struct{}{} }()
	}
	start := time.Now()
	var b0 int64
	var t0 time.Time
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
loop:
	for {
		select {
		case <-cctx.Done():
			break loop
		case now := <-tick.C:
			if t0.IsZero() && now.Sub(start) >= cfWarmup {
				t0, b0 = now, c.n.Load()
			}
		}
	}
	t1, b1 := time.Now(), c.n.Load()
	for i := 0; i < cfStreams; i++ {
		<-done
	}
	if t0.IsZero() || t1.Sub(t0) < time.Second {
		return 0
	}
	return float64(b1-b0) * 8 / t1.Sub(t0).Seconds() / 1e6
}

type countReader struct {
	c *counter
	n int
}

func (r *countReader) Read(p []byte) (int, error) {
	if r.n <= 0 {
		return 0, io.EOF
	}
	if len(p) > r.n {
		p = p[:r.n]
	}
	r.n -= len(p) // zero bytes are fine: the path is not compressed
	r.c.n.Add(int64(len(p)))
	return len(p), nil
}

// runCloudflareTest returns a Test; failures are OK=0 with Err set, like runTest.
func (a *App) runCloudflareTest(ctx context.Context) Test {
	t := Test{TS: time.Now().Unix()}
	a.setRunning(true)
	defer a.setRunning(false)
	cl := cfClient()
	defer cl.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, cfTimeout)
	defer cancel()

	fail := func(err error) Test {
		t.Err = tail("cloudflare: "+err.Error(), 200)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Err = fmt.Sprintf("cloudflare: timeout (>%.0fs)", cfTimeout.Seconds())
		}
		return t
	}
	get := func(path string) (*http.Response, error) { // like cl.Get, but ends with ctx
		req, err := http.NewRequestWithContext(ctx, "GET", cfHost+path, nil)
		if err != nil {
			return nil, err
		}
		return cl.Do(req)
	}

	refuse := func(code int) Test { t.Err = fmt.Sprintf("%s (HTTP %d)", errRefused, code); return t }

	// Location (data center) and ping.
	colo, ip := "", ""
	if resp, err := get("/cdn-cgi/trace"); err == nil {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		for _, l := range strings.Split(string(b), "\n") {
			switch k, v, _ := strings.Cut(l, "="); k {
			case "colo":
				colo = v
			case "ip":
				ip = v
			}
		}
	}
	// Ping: wall time of a tiny request on a warm connection, minus the time
	// Cloudflare reports spending on its side (Server-Timing), as their own test does.
	var rtts []float64
	for i := 0; i < cfPings+2; i++ {
		s := time.Now()
		resp, err := get(fmt.Sprintf("/__down?bytes=0&r=%d", i))
		if err != nil {
			return fail(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return refuse(resp.StatusCode)
		}
		if i >= 2 { // first two include DNS, TCP and TLS setup
			ms := float64(time.Since(s).Microseconds())/1000 - serverTimingMs(resp.Header.Get("Server-Timing"))
			rtts = append(rtts, max(ms, 0.1))
		}
	}
	sorted := append([]float64(nil), rtts...)
	sort.Float64s(sorted)
	ping := sorted[len(sorted)/2]
	// Jitter: median absolute difference of consecutive samples (robust to one stall).
	var diffs []float64
	for i := 1; i < len(rtts); i++ {
		diffs = append(diffs, abs(rtts[i]-rtts[i-1]))
	}
	sort.Float64s(diffs)
	jit := diffs[len(diffs)/2]

	var dc, uc counter
	var refused atomic.Int32 // the HTTP status when it is not 200
	down := rate(ctx, &dc, func(c context.Context) {
		for c.Err() == nil {
			req, _ := http.NewRequestWithContext(c, "GET", fmt.Sprintf("%s/__down?bytes=%d", cfHost, cfChunk), nil)
			resp, err := cl.Do(req)
			if err != nil {
				return
			}
			if resp.StatusCode != http.StatusOK {
				refused.Store(int32(resp.StatusCode))
				resp.Body.Close()
				return
			}
			buf := make([]byte, 64<<10)
			for {
				n, err := resp.Body.Read(buf)
				dc.n.Add(int64(n))
				if err != nil {
					break
				}
			}
			resp.Body.Close()
		}
	})
	if ctx.Err() != nil {
		return fail(ctx.Err())
	}
	if code := refused.Load(); code != 0 {
		return refuse(int(code))
	}
	up := rate(ctx, &uc, func(c context.Context) {
		for c.Err() == nil {
			body := &countReader{c: &uc, n: cfUpChunk}
			req, _ := http.NewRequestWithContext(c, "POST", cfHost+"/__up", io.NopCloser(body))
			req.ContentLength = cfUpChunk
			resp, err := cl.Do(req)
			if err != nil {
				return
			}
			if resp.StatusCode != http.StatusOK {
				refused.Store(int32(resp.StatusCode))
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if refused.Load() != 0 {
				return
			}
		}
	})
	if code := refused.Load(); code != 0 {
		return refuse(int(code))
	}
	if down <= 0 || up <= 0 {
		return fail(fmt.Errorf("no throughput measured (down %.1f, up %.1f)", down, up))
	}
	t.OK, t.Down, t.Up, t.Ping, t.Jitter = 1, &down, &up, &ping, &jit
	t.Server = "Cloudflare " + colo
	t.ISP = ip
	return t
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// serverTimingMs sums the cfSpeedEdge and cfSpeedWorker durations (ms) from a
// Server-Timing header such as "cfSpeedEdge;dur=2, cfSpeedWorker;dur=21".
func serverTimingMs(h string) float64 {
	total := 0.0
	for _, part := range strings.Split(h, ",") {
		name, rest, _ := strings.Cut(strings.TrimSpace(part), ";")
		if name != "cfSpeedEdge" && name != "cfSpeedWorker" {
			continue
		}
		if _, v, ok := strings.Cut(rest, "dur="); ok {
			var f float64
			if _, err := fmt.Sscanf(v, "%f", &f); err == nil {
				total += f
			}
		}
	}
	return total
}
