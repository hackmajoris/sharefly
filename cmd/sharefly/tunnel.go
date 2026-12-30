package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"sync"
	"syscall"
	"time"
)

const (
	tunnelOff   = "off"
	tunnelQuick = "quick"
	tunnelToken = "token"

	quickURLWait     = 30 * time.Second
	tunnelMaxBackoff = 30 * time.Second
	tunnelStopWait   = 5 * time.Second
	tunnelCheckEvery = 5 * time.Second
	tunnelStuckAfter = 2 * time.Minute
)

var quickURLPattern = regexp.MustCompile(`https://[a-z0-9]+(?:-[a-z0-9]+)+\.trycloudflare\.com`)

// metricsPattern finds the loopback address of cloudflared's metrics server, which also answers /ready.
var metricsPattern = regexp.MustCompile(`Starting metrics server on (127\.0\.0\.1:\d+)/metrics`)

// edgeAddrs are Cloudflare's tunnel endpoints; either one answering means the network is back.
var edgeAddrs = []string{"region1.v2.argotunnel.com:7844", "region2.v2.argotunnel.com:7844"}

func validateTunnel(v string) error {
	switch v {
	case tunnelOff, tunnelQuick, tunnelToken:
		return nil
	}
	return fmt.Errorf("%q is not a tunnel mode: use off, quick or token", v)
}

// tunnel runs cloudflared as a child of the server, restarting it if it exits, and records the URL of a quick tunnel.
type tunnel struct {
	mode       string
	token      string
	target     string
	bin        string
	minBackoff time.Duration
	checkEvery time.Duration
	stuckAfter time.Duration
	edgeUp     func(context.Context) bool

	mu    sync.Mutex
	url   string
	ready chan struct{}
	once  sync.Once
}

var (
	errNoTunnelToken = errors.New(`tunnel is "token" but tunnel-token is not set: sharefly config set tunnel-token <token>`)
	errNoPublicURL   = errors.New(`tunnel is "token" but public-url is not set: sharefly config set public-url <your tunnel hostname>`)
)

// newTunnel returns nil for mode off. It fails early, before the server binds anything, when the tunnel can't run.
func newTunnel(mode, token, publicAddr string) (*tunnel, error) {
	if err := validateTunnel(mode); err != nil {
		return nil, err
	}
	if mode == tunnelOff {
		return nil, nil
	}
	if mode == tunnelToken && token == "" {
		return nil, errNoTunnelToken
	}
	bin, err := exec.LookPath("cloudflared")
	if err != nil {
		return nil, fmt.Errorf("tunnel is %q but cloudflared isn't installed: brew install cloudflared", mode)
	}
	return &tunnel{
		mode: mode, token: token, target: "http://" + dialAddr(publicAddr), bin: bin,
		minBackoff: time.Second, checkEvery: tunnelCheckEvery, stuckAfter: tunnelStuckAfter, edgeUp: edgeReachable,
		ready: make(chan struct{}),
	}, nil
}

func (t *tunnel) args() []string {
	if t.mode == tunnelQuick {
		return []string{"tunnel", "--no-autoupdate", "--url", t.target}
	}
	return []string{"tunnel", "--no-autoupdate", "run"}
}

// URL returns the quick tunnel's public URL, or "" until cloudflared has reported one.
func (t *tunnel) URL() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.url
}

func (t *tunnel) setURL(u string) {
	t.mu.Lock()
	changed := u != t.url
	t.url = u
	t.mu.Unlock()
	if changed {
		log.Printf("public url (quick tunnel): %s", u)
	}
	t.once.Do(func() { close(t.ready) })
}

func (t *tunnel) waitURL(timeout time.Duration) bool {
	select {
	case <-t.ready:
		return true
	case <-time.After(timeout):
		return false
	}
}

// run keeps cloudflared running until ctx is done, backing off between restarts.
func (t *tunnel) run(ctx context.Context) {
	backoff := t.minBackoff
	for {
		started := time.Now()
		err := t.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			backoff = t.minBackoff
		}
		log.Printf("cloudflared exited (%v); restarting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, tunnelMaxBackoff)
	}
}

// edgeReachable reports whether a Cloudflare tunnel endpoint accepts TCP connections.
func edgeReachable(ctx context.Context) bool {
	d := net.Dialer{Timeout: 3 * time.Second}
	for _, addr := range edgeAddrs {
		if conn, err := d.DialContext(ctx, "tcp", addr); err == nil {
			_ = conn.Close()
			return true
		}
	}
	return false
}

// disconnected reports whether cloudflared says it has no edge connection. Only its explicit 503 counts:
// a failed request says nothing about the tunnel.
func disconnected(ctx context.Context, c *http.Client, metricsAddr string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+metricsAddr+"/ready", nil)
	if err != nil {
		return false
	}
	resp, err := c.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusServiceUnavailable
}

// watch calls restart once when cloudflared has no connection although the edge is reachable. After an outage
// cloudflared can sit in a retry delay for minutes; a fresh process connects at once. It restarts when the edge has
// come back, or after stuckAfter without a connection. Two reachable checks in a row are needed, so that cloudflared
// gets a chance to reconnect by itself.
func (t *tunnel) watch(ctx context.Context, metricsAddr string, restart func()) {
	c := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	tick := time.NewTicker(t.checkEvery)
	defer tick.Stop()
	var downSince time.Time
	var edgeWasDown bool
	reachable := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !disconnected(ctx, c, metricsAddr) {
			downSince, edgeWasDown, reachable = time.Time{}, false, 0
			continue
		}
		if downSince.IsZero() {
			downSince = time.Now()
		}
		if !t.edgeUp(ctx) {
			if !edgeWasDown && ctx.Err() == nil {
				log.Printf("tunnel down: Cloudflare is unreachable, waiting for the network")
			}
			edgeWasDown, reachable = true, 0
			continue
		}
		reachable++
		down := time.Since(downSince)
		if reachable >= 2 && (edgeWasDown || down >= t.stuckAfter) && ctx.Err() == nil {
			log.Printf("tunnel down for %s but Cloudflare is reachable; restarting cloudflared", down.Round(time.Second))
			restart()
			return
		}
	}
}

func (t *tunnel) runOnce(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, t.bin, t.args()...)
	if t.mode == tunnelToken {
		cmd.Env = append(os.Environ(), "TUNNEL_TOKEN="+t.token)
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = tunnelStopWait
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		return err
	}
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		watching := false
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			line := sc.Text()
			log.Printf("cloudflared: %s", line)
			if t.mode == tunnelQuick {
				if u := quickURLPattern.FindString(line); u != "" {
					t.setURL(u)
				}
			}
			// token mode only: restarting a quick tunnel would change its URL and break every link
			if t.mode == tunnelToken && !watching {
				if m := metricsPattern.FindStringSubmatch(line); m != nil {
					watching = true
					go t.watch(ctx, m[1], cancel)
				}
			}
		}
		_, _ = io.Copy(io.Discard, pr)
	}()
	err := cmd.Wait()
	_ = pw.Close()
	<-scanned
	return err
}
