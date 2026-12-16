package addonhost

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
)

// C16 exercises the real stdio transport with a plugin that ignores probes.
func TestHostProbeTimeoutCircuit(t *testing.T) {
	const (
		fixtureArg = "addonhost-c16-fixture"
		value      = "fixture-only-example-token-2941"
	)
	if slices.Contains(os.Args, fixtureArg) {
		input := bufio.NewScanner(os.Stdin)
		out := json.NewEncoder(os.Stdout)
		for input.Scan() {
			var f frame
			if json.Unmarshal(input.Bytes(), &f) != nil {
				os.Exit(2)
			}
			switch f.Method {
			case "initialize":
				_ = out.Encode(frame{JSONRPC: "2.0", ID: f.ID, Result: json.RawMessage(`{"protocolVersion":"2025-06-18","capabilities":{}}`)})
			case "tools/call":
				_, _ = os.Stderr.WriteString("fixture stderr: " + value + "\n")
				_ = out.Encode(frame{JSONRPC: "2.0", ID: f.ID, Result: json.RawMessage(`{"content":[]}`)})
			}
		}
		os.Exit(0)
	}

	clock := &fixtureClock{now: time.Unix(1, 0)}
	h := New(Options{Clock: clock})
	h.newPool = func(n int) (*secretmem.Pool, error) { return secretmem.NewUnlocked(n), nil }
	h.processArgs = []string{"-test.run=^TestHostProbeTimeoutCircuit$", "--", fixtureArg}
	key := Key{InstallID: "ad_fixture", Version: "1.0.0", Server: "fixture"}
	name := "fixture-plugin"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, name)
	if err := os.Link(executable, destination); err != nil {
		body, err := os.ReadFile(executable)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(destination, body, 0700); err != nil {
			t.Fatal(err)
		}
	}
	spec := Spec{Root: root, Data: root, Command: "${PLUGIN_ROOT}/" + name}
	t.Cleanup(func() { h.Stop(Key{InstallID: key.InstallID}) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req := Request{
		Tool: "read",
		Meta: json.RawMessage(`{"com.lumenlan.kite/credentials":{"token":"` + value + `"}}`),
	}
	wait := func(what string, check func() bool) {
		t.Helper()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for !check() {
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			case <-tick.C:
			}
		}
	}
	current := func(k Key) *process {
		h.mu.Lock()
		defer h.mu.Unlock()
		if s := h.slots[k]; s != nil {
			return s.current
		}
		return nil
	}
	for crash := 1; crash <= 3; crash++ {
		if _, err := h.Call(ctx, key, spec, req); err != nil {
			t.Fatalf("start %d: %v", crash, err)
		}
		p := current(key)
		wait("redacted diagnostic", func() bool {
			text := p.stderr.excerpt()
			if strings.Contains(text, value) {
				t.Fatal("diagnostic contained the credential")
			}
			return strings.Contains(text, "fixture stderr: "+secretguard.Mask)
		})
		for miss := 1; miss <= 2; miss++ {
			wait("scheduled probe", func() bool {
				return clock.hasTimerBefore(clock.Now().Add(h.options.PingInterval))
			})
			clock.advance(h.options.PingInterval)
			wait("probe deadline", func() bool {
				return clock.hasTimerBefore(clock.Now().Add(h.options.PingTimeout))
			})
			clock.advance(h.options.PingTimeout)
			if miss == 1 && current(key) != p {
				t.Fatal("one missed probe stopped the process")
			}
		}
		wait("crash after the second missed probe", func() bool { return current(key) == nil })
		wait("plugin process exit", func() bool {
			select {
			case <-p.exited:
				return true
			default:
				return false
			}
		})
		if crash < 3 {
			clock.advance(h.options.RestartDelays[crash-1])
		}
	}
	clock.advance(h.options.RestartDelays[1])
	blocked, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	_, err = h.Call(blocked, key, spec, req)
	var unavailable *CallError
	if !errors.As(err, &unavailable) || unavailable.Code != "plugin_unavailable" ||
		unavailable.RetryAfterSec <= 0 || current(key) != nil {
		t.Fatalf("open circuit must reject the call before launching: %#v", err)
	}

	idle := key
	idle.Version = "1.0.1"
	if _, err := h.Call(ctx, idle, spec, req); err != nil {
		t.Fatal(err)
	}
	p := current(idle)
	wait("idle monitor timer", func() bool { return clock.hasTimerBefore(clock.Now().Add(h.options.PingInterval)) })
	clock.advance(h.options.IdleTimeout)
	wait("idle plugin process exit", func() bool {
		select {
		case <-p.exited:
			return current(idle) == nil
		default:
			return false
		}
	})
}

type fixtureClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fixtureTimer
}

type fixtureTimer struct {
	clock   *fixtureClock
	when    time.Time
	tick    chan time.Time
	stopped bool
}

func (c *fixtureClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixtureClock) NewTimer(d time.Duration) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &fixtureTimer{clock: c, when: c.now.Add(d), tick: make(chan time.Time, 1)}
	if d <= 0 {
		timer.tick <- c.now
		timer.stopped = true
	}
	c.timers = append(c.timers, timer)
	return timer
}

func (t *fixtureTimer) C() <-chan time.Time { return t.tick }

func (t *fixtureTimer) Stop() {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	t.stopped = true
}

func (c *fixtureClock) hasTimerBefore(when time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.timers, func(t *fixtureTimer) bool { return !t.stopped && !t.when.After(when) })
}

func (c *fixtureClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for _, t := range c.timers {
		if !t.stopped && !t.when.After(c.now) {
			t.stopped = true
			t.tick <- c.now
		}
	}
}
