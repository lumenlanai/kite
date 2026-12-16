// Package addonhost runs local MCP plugin processes over stdio.
package addonhost

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
)

const (
	protocolVersion   = "2025-06-18"
	stderrSize        = 64 << 10
	stderrExcerptSize = 4096
	maxFrameSize      = 1 << 20
	crashThreshold    = 3
)

type Clock interface {
	Now() time.Time
	NewTimer(time.Duration) Timer
}

type Timer interface {
	C() <-chan time.Time
	Stop()
}

type realClock struct{}
type realTimer struct{ *time.Timer }

func (realClock) Now() time.Time                 { return time.Now() }
func (realClock) NewTimer(d time.Duration) Timer { return realTimer{time.NewTimer(d)} }
func (t realTimer) C() <-chan time.Time          { return t.Timer.C }
func (t realTimer) Stop()                        { t.Timer.Stop() }

type Options struct {
	Clock             Clock
	InitializeTimeout time.Duration
	PingInterval      time.Duration
	PingTimeout       time.Duration
	IdleTimeout       time.Duration
	CrashWindow       time.Duration
	CircuitDuration   time.Duration
	RestartDelays     [2]time.Duration
}

type Key struct {
	InstallID string
	Version   string
	Server    string
}

type Spec struct {
	Root    string
	Data    string
	Command string
}

type Request struct {
	Tool      string
	Arguments json.RawMessage
	Meta      json.RawMessage
	Timeout   time.Duration
}

type CallError struct {
	Code          string
	RetryAfterSec int
	// Dispatched means a call might have reached the plugin.
	Dispatched bool
	Stderr     string
}

func (e *CallError) Error() string { return e.Code }

type Host struct {
	options     Options
	mu          sync.Mutex
	slots       map[Key]*slot
	retiring    map[Key]*process
	newPool     func(int) (*secretmem.Pool, error)
	processArgs []string
}

type slot struct {
	spec        Spec
	current     *process
	crashes     []time.Time
	restartAt   time.Time
	circuitTill time.Time
	stopped     chan struct{}
}

func New(o Options) *Host {
	if o.Clock == nil {
		o.Clock = realClock{}
	}
	for target, fallback := range map[*time.Duration]time.Duration{
		&o.InitializeTimeout: 10 * time.Second, &o.PingInterval: time.Minute,
		&o.PingTimeout: 5 * time.Second, &o.IdleTimeout: 10 * time.Minute,
		&o.CrashWindow: 5 * time.Minute, &o.CircuitDuration: 5 * time.Minute,
		&o.RestartDelays[0]: time.Second, &o.RestartDelays[1]: 5 * time.Second,
	} {
		if *target <= 0 {
			*target = fallback
		}
	}
	return &Host{
		options: o, slots: make(map[Key]*slot), retiring: make(map[Key]*process), newPool: secretmem.New,
	}
}

// Prepare starts the server if needed and returns its MCP tools/list result.
func (h *Host) Prepare(ctx context.Context, key Key, spec Spec) (json.RawMessage, error) {
	p, release, err := h.reserve(ctx, key, spec)
	if err != nil {
		return nil, err
	}
	defer release()
	result, _, err := p.exchange(ctx, h.options.Clock, h.options.InitializeTimeout, "tools/list", nil)
	if err != nil {
		return nil, unavailable(time.Second, false, p.stderr.excerpt())
	}
	return result, nil
}

func (h *Host) Call(ctx context.Context, key Key, spec Spec, req Request) (json.RawMessage, error) {
	if req.Timeout < 0 || req.Timeout > 45*time.Second || req.Tool == "" {
		return nil, &CallError{Code: "mcp_input_invalid"}
	}
	if req.Timeout == 0 {
		req.Timeout = 30 * time.Second
	}
	if len(req.Arguments) == 0 {
		req.Arguments = json.RawMessage("{}")
	}
	params := struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      json.RawMessage `json:"_meta,omitempty"`
	}{req.Tool, req.Arguments, req.Meta}
	p, release, err := h.reserve(ctx, key, spec)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := p.stderr.protect(req.Meta, h.newPool); err != nil {
		return nil, &CallError{Code: "mcp_input_invalid"}
	}
	result, dispatched, err := p.exchange(ctx, h.options.Clock, req.Timeout, "tools/call", params)
	if err != nil {
		if dispatched && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			h.end(key, p, true)
		}
		return nil, unavailable(time.Second, dispatched, p.stderr.excerpt())
	}
	return result, nil
}

func (h *Host) reserve(ctx context.Context, key Key, spec Spec) (*process, func(), error) {
	p, err := h.ready(ctx, key, spec)
	if err != nil {
		return nil, nil, err
	}
	h.mu.Lock()
	s := h.slots[key]
	if s == nil || s.current != p {
		h.mu.Unlock()
		return nil, nil, unavailable(time.Second, false, "")
	}
	p.calls++
	h.mu.Unlock()
	release := func() {
		h.mu.Lock()
		p.calls--
		p.lastUse = h.options.Clock.Now()
		select {
		case p.activity <- struct{}{}:
		default:
		}
		h.mu.Unlock()
	}
	return p, release, nil
}

// Stop terminates every server matching the key. A blank server selects all
// servers for the installation and a blank version selects all its versions.
func (h *Host) Stop(key Key) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, s := range h.slots {
		if k.InstallID == key.InstallID && (key.Version == "" || key.Version == k.Version) &&
			(key.Server == "" || key.Server == k.Server) {
			close(s.stopped)
			if s.current != nil {
				h.retiring[k] = s.current
				s.current.stop()
			}
			delete(h.slots, k)
		}
	}
}

func (h *Host) ready(ctx context.Context, key Key, spec Spec) (*process, error) {
	if key.InstallID == "" || key.Version == "" || key.Server == "" {
		return nil, &CallError{Code: "mcp_input_invalid"}
	}
	var s *slot
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h.mu.Lock()
		if s == nil {
			s = h.slots[key]
			if s == nil {
				s = &slot{spec: spec, stopped: make(chan struct{})}
				h.slots[key] = s
			}
		}
		if h.slots[key] != s || s.spec != spec {
			h.mu.Unlock()
			return nil, unavailable(time.Second, false, "")
		}
		now := h.options.Clock.Now()
		if !s.circuitTill.IsZero() {
			if remaining := s.circuitTill.Sub(now); remaining > 0 {
				h.mu.Unlock()
				return nil, unavailable(remaining, false, "")
			}
			s.crashes, s.circuitTill, s.restartAt = nil, time.Time{}, time.Time{}
		}
		if delay := s.restartAt.Sub(now); delay > 0 {
			h.mu.Unlock()
			timer := h.options.Clock.NewTimer(delay)
			select {
			case <-ctx.Done():
			case <-s.stopped:
			case <-timer.C():
			}
			timer.Stop()
			continue
		}
		if p := h.retiring[key]; p != nil {
			h.mu.Unlock()
			select {
			case <-ctx.Done():
			case <-s.stopped:
			case <-p.exited:
			}
			continue
		}
		if s.current == nil {
			s.current = newProcess()
			go h.run(key, s.current, spec)
		}
		p := s.current
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.initialized:
			if p.initErr != nil {
				return nil, p.initErr
			}
			return p, nil
		case <-p.done:
			return nil, unavailable(time.Second, false, p.stderr.excerpt())
		}
	}
}

func (h *Host) run(key Key, p *process, spec Spec) {
	defer func() {
		p.cancel()
		<-p.exited
		h.mu.Lock()
		if h.retiring[key] == p {
			delete(h.retiring, key)
		}
		h.mu.Unlock()
	}()
	err := p.start(p.ctx, spec, h.processArgs)
	if err != nil {
		close(p.exited)
	} else {
		err = h.initialize(p.ctx, p)
	}
	if err != nil {
		p.initErr = unavailable(time.Second, false, p.stderr.excerpt())
		h.end(key, p, true)
		close(p.initialized)
		return
	}
	h.mu.Lock()
	p.lastUse = h.options.Clock.Now()
	h.mu.Unlock()
	close(p.initialized)
	h.monitor(p.ctx, key, p)
}

func (h *Host) initialize(ctx context.Context, p *process) error {
	params := map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "kite", "version": "1"},
	}
	raw, _, err := p.exchange(ctx, h.options.Clock, h.options.InitializeTimeout, "initialize", params)
	if err != nil {
		return err
	}
	var info struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(raw, &info) != nil || info.ProtocolVersion != protocolVersion {
		return errors.New("plugin_protocol_unsupported")
	}
	return p.send(ctx, h.options.Clock, h.options.InitializeTimeout, frame{JSONRPC: "2.0", Method: "notifications/initialized"})
}

func (h *Host) monitor(ctx context.Context, key Key, p *process) {
	nextPing := h.options.Clock.Now().Add(h.options.PingInterval)
	missed := 0
	for {
		h.mu.Lock()
		now := h.options.Clock.Now()
		wakeAt := nextPing
		if p.calls == 0 {
			idleAt := p.lastUse.Add(h.options.IdleTimeout)
			if !idleAt.After(now) {
				h.endLocked(key, p, false)
				h.mu.Unlock()
				return
			}
			if idleAt.Before(wakeAt) {
				wakeAt = idleAt
			}
		}
		h.mu.Unlock()
		if !now.Before(nextPing) {
			_, _, err := p.exchange(ctx, h.options.Clock, h.options.PingTimeout, "ping", nil)
			if err != nil {
				missed++
				if missed == 2 {
					h.end(key, p, true)
					return
				}
			} else {
				missed = 0
			}
			nextPing = now.Add(h.options.PingInterval)
			continue
		}
		timer := h.options.Clock.NewTimer(wakeAt.Sub(now))
		select {
		case <-p.exited:
			timer.Stop()
			h.end(key, p, true)
			return
		case <-ctx.Done():
			timer.Stop()
			return
		case <-p.activity:
		case <-timer.C():
		}
		timer.Stop()
	}
}

func (h *Host) end(key Key, p *process, crashed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.endLocked(key, p, crashed)
}

func (h *Host) endLocked(key Key, p *process, crashed bool) {
	s := h.slots[key]
	if s == nil || s.current != p {
		return
	}
	s.current = nil
	h.retiring[key] = p
	p.stop()
	if !crashed {
		return
	}
	now := h.options.Clock.Now()
	s.crashes = slices.DeleteFunc(s.crashes, func(at time.Time) bool {
		return now.Sub(at) >= h.options.CrashWindow
	})
	s.crashes = append(s.crashes, now)
	if len(s.crashes) >= crashThreshold {
		s.circuitTill = now.Add(h.options.CircuitDuration)
		return
	}
	s.restartAt = now.Add(h.options.RestartDelays[min(len(s.crashes)-1, len(h.options.RestartDelays)-1)])
}

func unavailable(after time.Duration, dispatched bool, stderr string) *CallError {
	seconds := int(after / time.Second)
	if after%time.Second != 0 {
		seconds++
	}
	return &CallError{Code: "plugin_unavailable", RetryAfterSec: max(1, seconds), Dispatched: dispatched, Stderr: stderr}
}

type frame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      uint64          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

type writeFrame struct {
	ctx  context.Context
	data []byte
	done chan error
}

type process struct {
	ctx         context.Context
	cancel      context.CancelFunc
	initialized chan struct{}
	initErr     error
	done        chan struct{}
	exited      chan struct{}
	activity    chan struct{}
	writes      chan writeFrame
	stderr      diagnostics
	lastUse     time.Time
	calls       int

	mu      sync.Mutex
	id      uint64
	pending map[uint64]chan frame
}

func newProcess() *process {
	ctx, cancel := context.WithCancel(context.Background())
	return &process{
		ctx: ctx, cancel: cancel,
		initialized: make(chan struct{}), done: make(chan struct{}), exited: make(chan struct{}),
		activity: make(chan struct{}, 1), writes: make(chan writeFrame), pending: make(map[uint64]chan frame),
	}
}

func (p *process) stop() {
	close(p.done)
	p.cancel()
}

func (p *process) start(ctx context.Context, spec Spec, args []string) error {
	root, err := filepath.EvalSymlinks(spec.Root)
	if err != nil {
		return err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	command, ok := strings.CutPrefix(spec.Command, "${PLUGIN_ROOT}/")
	if !ok {
		return errors.New("invalid local plugin command")
	}
	executable, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(command)))
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(root, executable)
	if err != nil || !filepath.IsLocal(relative) {
		return errors.New("local plugin command is outside its package")
	}
	data, err := filepath.Abs(spec.Data)
	if err != nil || spec.Data == "" {
		return errors.New("invalid local plugin data directory")
	}

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, executable, args...)
	} else {
		// Apply both core limits before exec so the plugin and its children inherit zero.
		shellArgs := []string{"-c", `ulimit -S -c 0 && ulimit -H -c 0 && exec "$@"`, "addon", executable}
		cmd = exec.CommandContext(ctx, "/bin/sh", append(shellArgs, args...)...)
	}
	home, _ := os.UserHomeDir()
	cmd.Dir = root
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "PLUGIN_ROOT=" + root, "PLUGIN_DATA=" + data}
	cmd.Stderr = &p.stderr
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return err
	}
	go p.writeLoop(stdin)
	go func() {
		// Drain stdout before Wait closes its pipe. On cancellation, closing
		// stdout also releases the scanner if a descendant still has the fd.
		stopClose := context.AfterFunc(ctx, func() { _ = stdout.Close() })
		scan := bufio.NewScanner(stdout)
		scan.Buffer(make([]byte, 4096), maxFrameSize)
		for scan.Scan() {
			var f frame
			if json.Unmarshal(scan.Bytes(), &f) == nil && f.JSONRPC == "2.0" && f.Method == "" && f.ID != 0 {
				p.mu.Lock()
				if ch := p.pending[f.ID]; ch != nil {
					delete(p.pending, f.ID)
					ch <- f
				}
				p.mu.Unlock()
			}
			clear(scan.Bytes())
		}
		// A plugin that closes stdout and keeps running is unusable.
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		stopClose()
		p.stderr.finish()
		close(p.exited)
	}()
	return nil
}

func (p *process) writeLoop(stdin io.WriteCloser) {
	defer stdin.Close()
	for {
		select {
		case <-p.done:
			return
		case item := <-p.writes:
			err := item.ctx.Err()
			if err == nil {
				_, err = stdin.Write(item.data)
			}
			if err == nil {
				_, err = io.WriteString(stdin, "\n")
			}
			clear(item.data)
			item.done <- err
		}
	}
}

func (p *process) send(ctx context.Context, clock Clock, timeout time.Duration, f frame) error {
	_, err := p.transmit(ctx, clock, timeout, f, nil)
	return err
}

func (p *process) exchange(ctx context.Context, clock Clock, timeout time.Duration, method string, params any) (json.RawMessage, bool, error) {
	ch := make(chan frame, 1)
	p.mu.Lock()
	p.id++
	id := p.id
	p.pending[id] = ch
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
	}()
	return p.transmit(ctx, clock, timeout, frame{JSONRPC: "2.0", ID: id, Method: method, Params: params}, ch)
}

func (p *process) transmit(ctx context.Context, clock Clock, timeout time.Duration, f frame, response <-chan frame) (json.RawMessage, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	data, err := json.Marshal(f)
	if err != nil {
		return nil, false, err
	}
	if len(data) >= maxFrameSize {
		clear(data)
		return nil, false, errors.New("plugin request exceeds frame limit")
	}
	timer := clock.NewTimer(timeout)
	defer timer.Stop()
	item := writeFrame{ctx: ctx, data: data, done: make(chan error, 1)}
	select {
	case <-ctx.Done():
		clear(data)
		return nil, false, ctx.Err()
	case <-timer.C():
		clear(data)
		return nil, false, context.DeadlineExceeded
	case <-p.done:
		clear(data)
		return nil, false, io.ErrClosedPipe
	case <-p.exited:
		clear(data)
		return nil, false, io.ErrClosedPipe
	case p.writes <- item:
	}
	for {
		select {
		case err := <-item.done:
			if err != nil || response == nil {
				return nil, true, err
			}
		case r := <-response:
			if len(r.Error) != 0 || len(r.Result) == 0 {
				return nil, true, errors.New("invalid plugin RPC response")
			}
			return r.Result, true, nil
		case <-p.done:
			return nil, true, io.ErrClosedPipe
		case <-p.exited:
			return nil, true, io.EOF
		case <-ctx.Done():
			return nil, true, ctx.Err()
		case <-timer.C():
			return nil, true, context.DeadlineExceeded
		}
	}
}

type diagnostics struct {
	mu            sync.Mutex
	ring          [stderrSize]byte
	offset        int
	size          int
	truncated     bool
	suppressed    bool
	finished      bool
	excerptAtExit string
	pool          *secretmem.Pool
	guard         *secretguard.Guard
	registered    map[[sha256.Size]byte]struct{}
}

func (d *diagnostics) Write(data []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := len(data)
	if d.suppressed {
		return n, nil
	}
	if n >= len(d.ring) {
		data = data[n-len(d.ring):]
	}
	first := copy(d.ring[d.offset:], data)
	copy(d.ring[:], data[first:])
	d.offset = (d.offset + len(data)) % len(d.ring)
	d.truncated = d.truncated || d.size+n > len(d.ring)
	d.size = min(d.size+n, len(d.ring))
	return n, nil
}

func (d *diagnostics) protect(meta json.RawMessage, newPool func(int) (*secretmem.Pool, error)) error {
	var fields struct {
		Credentials map[string]string `json:"com.lumenlan.kite/credentials"`
	}
	if len(meta) > 0 && json.Unmarshal(meta, &fields) != nil {
		return errors.New("invalid plugin metadata")
	}
	if len(fields.Credentials) == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.finished || d.suppressed {
		return nil
	}
	if d.guard == nil {
		pool, err := newPool(1 << 20)
		if err != nil {
			d.suppressLocked()
			return nil
		}
		d.pool = pool
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			clear(key)
			d.suppressLocked()
			return nil
		}
		d.guard, err = secretguard.New(secretguard.Options{Pool: pool, Key: key})
		clear(key)
		if err != nil {
			d.suppressLocked()
			return nil
		}
		d.registered = make(map[[sha256.Size]byte]struct{})
	}
	for _, value := range fields.Credentials {
		if value == "" {
			continue
		}
		raw := []byte(value)
		sum := sha256.Sum256(raw)
		if _, known := d.registered[sum]; !known {
			_, err := d.guard.Add("addon", strconv.Itoa(len(d.registered)), raw)
			if err != nil {
				clear(raw)
				d.suppressLocked()
				return nil
			}
			d.registered[sum] = struct{}{}
		}
		clear(raw)
	}
	return nil
}

func (d *diagnostics) suppressLocked() {
	d.suppressed = true
	clear(d.ring[:])
	d.releaseLocked()
}

func (d *diagnostics) releaseLocked() {
	if d.guard != nil {
		d.guard.Close()
		d.guard = nil
	}
	if d.pool != nil {
		_ = d.pool.Close()
		d.pool = nil
	}
	d.registered = nil
}

func (d *diagnostics) finish() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.excerptAtExit = d.excerptLocked()
	d.finished = true
	clear(d.ring[:])
	d.releaseLocked()
}

func (d *diagnostics) excerpt() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.finished {
		return d.excerptAtExit
	}
	return d.excerptLocked()
}

func (d *diagnostics) excerptLocked() string {
	if d.suppressed || (d.truncated && d.guard != nil) {
		return secretguard.Mask
	}
	raw := make([]byte, 0, d.size)
	if d.size == len(d.ring) {
		raw = append(raw, d.ring[d.offset:]...)
		raw = append(raw, d.ring[:d.offset]...)
	} else {
		raw = append(raw, d.ring[:d.size]...)
	}
	defer clear(raw)
	clean := raw
	if d.guard != nil {
		stream := secretguard.NewStream(d.guard)
		clean = stream.Write(raw)
		clean = append(clean, stream.Close()...)
		defer clear(clean)
	}
	if len(clean) > stderrExcerptSize {
		clean = clean[len(clean)-stderrExcerptSize:]
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, string(clean))
}
