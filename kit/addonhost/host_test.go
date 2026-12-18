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
	"strconv"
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
		wd, err := os.Getwd()
		if err != nil || wd != os.Getenv("PLUGIN_ROOT") || os.Args[len(os.Args)-1] != os.Getenv("PLUGIN_DATA") {
			os.Exit(2)
		}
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
			case "tools/list":
				first, last, cursor := 1, 100, "page-two"
				if params, _ := f.Params.(map[string]any); params["cursor"] == "page-two" {
					first, last, cursor = 101, 130, ""
				}
				tools := make([]map[string]string, 0, last-first+1)
				for n := first; n <= last; n++ {
					tools = append(tools, map[string]string{"name": "tool_" + strconv.Itoa(n)})
				}
				result, _ := json.Marshal(map[string]any{"tools": tools, "nextCursor": cursor})
				_ = out.Encode(frame{JSONRPC: "2.0", ID: f.ID, Result: result})
			case "tools/call":
				switch params, _ := f.Params.(map[string]any); params["name"] {
				case "hang":
					_, _ = os.Stderr.WriteString("fixture hang\n")
				case "reject":
					_ = out.Encode(frame{JSONRPC: "2.0", ID: f.ID, Error: json.RawMessage(`{"code":-32602,"message":"Unknown tool"}`)})
				default:
					_, _ = os.Stderr.WriteString("fixture stderr: " + value + "\n")
					_ = out.Encode(frame{JSONRPC: "2.0", ID: f.ID, Result: json.RawMessage(`{"content":[]}`)})
				}
			}
		}
		os.Exit(0)
	}

	clock := &fixtureClock{now: time.Unix(1, 0)}
	h := New(Options{Clock: clock})
	h.newPool = func(n int) (*secretmem.Pool, error) { return secretmem.NewUnlocked(n), nil }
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
	spec := Spec{
		Root: root, Data: t.TempDir(), Command: "./" + name,
		Args: []string{"-test.run=^TestHostProbeTimeoutCircuit$", "--", fixtureArg, "${PLUGIN_DATA}"},
	}
	t.Cleanup(func() { h.Stop(Key{InstallID: key.InstallID}) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	raw, err := h.Prepare(ctx, key, spec)
	var listed struct{ Tools []struct{ Name string } }
	if err != nil || json.Unmarshal(raw, &listed) != nil || len(listed.Tools) != MaxListedTools {
		t.Fatalf("unexpected prepared tool list: %v, %s", err, raw)
	}
	for i, tool := range listed.Tools {
		if tool.Name != "tool_"+strconv.Itoa(i+1) {
			t.Fatalf("listed tool %d is %s", i+1, tool.Name)
		}
	}
	req := Request{
		Tool:    "read",
		Meta:    json.RawMessage(`{"com.lumenlan.kite/credentials":{"token":"` + value + `"}}`),
		Secrets: [][]byte{[]byte(value)},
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
			late := false
			wait("probe deadline", func() bool {
				if clock.hasTimerBefore(clock.Now().Add(h.options.PingTimeout)) {
					return true
				}
				// Same late wake-up as the idle exit below: armed after the advance, one ping interval out.
				if miss == 1 && !late && clock.hasTimerBefore(clock.Now().Add(h.options.PingInterval)) {
					late = true
					clock.advance(h.options.PingInterval)
				}
				return false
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
	// The monitor reads the clock and arms its wake-up in two steps, and the call's release
	// wakes it; an advance between the two steps arms the wake-up from the advanced time.
	// Every timer due by now has fired, so a live one is that late wake-up: fire it once.
	late := false
	wait("idle plugin process exit", func() bool {
		select {
		case <-p.exited:
			return current(idle) == nil
		default:
		}
		if !late && clock.hasTimerBefore(clock.Now().Add(h.options.PingInterval)) {
			late = true
			clock.advance(h.options.PingInterval)
		}
		return false
	})
	h.mu.Lock()
	idleCrashes := len(h.slots[idle].crashes)
	h.mu.Unlock()
	if idleCrashes != 0 {
		t.Fatalf("idle exit counted as a crash: %d", idleCrashes)
	}

	// Callers giving up on dispatched calls are not crashes.
	held := key
	held.Version = "1.0.2"
	if _, err := h.Call(ctx, held, spec, req); err != nil {
		t.Fatal(err)
	}
	p = current(held)
	for i := 1; i <= 3; i++ {
		call, giveUp := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := h.Call(call, held, spec, Request{Tool: "hang"})
			done <- err
		}()
		wait("hanging call reaching the plugin", func() bool {
			return strings.Count(p.stderr.excerpt(), "fixture hang") == i
		})
		giveUp()
		if err := <-done; err == nil {
			t.Fatal("cancelled call succeeded")
		}
	}
	h.mu.Lock()
	crashes, circuit := len(h.slots[held].crashes), h.slots[held].circuitTill
	h.mu.Unlock()
	if current(held) != p || crashes != 0 || !circuit.IsZero() {
		t.Fatalf("cancelled calls counted as crashes: %d, circuit %v", crashes, circuit)
	}
	if _, err := h.Call(ctx, held, spec, req); err != nil {
		t.Fatalf("call after cancelled calls: %v", err)
	}

	// A JSON-RPC error is a known refusal: nothing ran and no retry is offered.
	_, err = h.Call(ctx, held, spec, Request{Tool: "reject"})
	var refused *CallError
	if !errors.As(err, &refused) || refused.Code != "mcp_input_invalid" || refused.Dispatched ||
		refused.RetryAfterSec != 0 || current(held) != p {
		t.Fatalf("plugin refusal reported as %#v", err)
	}

	closed := make(chan error, 1)
	go func() { closed <- h.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("timed out closing the host")
	}
	wait("no plugin process left", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.slots) == 0 && len(h.retiring) == 0
	})
	select {
	case <-p.exited:
	default:
		t.Fatal("plugin process still running after Close")
	}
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
