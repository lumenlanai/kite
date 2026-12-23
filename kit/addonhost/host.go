// Package addonhost runs local MCP plugin processes over stdio.
package addonhost

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
)

const (
	protocolVersion   = "2025-06-18"
	stderrSize        = 64 << 10
	stderrExcerptSize = 4096
	maxFrameSize      = 1 << 20
	crashThreshold    = 3
	MaxListedTools    = 128
	MaxListedBytes    = 1 << 20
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
	// Transport sends the requests plugins ask for. The default one applies
	// AllowAddress, when set, to every resolved address.
	Transport    http.RoundTripper
	AllowAddress func(netip.Addr) bool
}

type Key struct {
	InstallID     string
	Version       string
	PackageSHA256 string
	Server        string
}

type Spec struct {
	Root    string
	Data    string
	Command string
	Args    []string
	Cwd     string
	// Proxy marks a protocol 1.2 package: it may ask the host to send requests,
	// and the frames carrying them are larger.
	Proxy bool
}

func (s Spec) equal(other Spec) bool {
	return s.Root == other.Root && s.Data == other.Data && s.Command == other.Command &&
		s.Cwd == other.Cwd && s.Proxy == other.Proxy && slices.Equal(s.Args, other.Args)
}

type Request struct {
	Tool      string
	Arguments json.RawMessage
	Meta      json.RawMessage
	Timeout   time.Duration
	// Secrets are the secret credential values carried in Meta. Only these are
	// masked in stderr; the caller owns and clears them.
	Secrets [][]byte
	// Fetch is set when the host holds this call's account token.
	Fetch *Fetch
}

type CallError struct {
	Code          string
	RetryAfterSec int
	// Dispatched means a call might have reached the plugin.
	Dispatched bool
	Stderr     string
}

func (e *CallError) Error() string { return e.Code }

// PrepareFailure maps a preparation error to the code reported to the relay.
// Package, storage and queue codes pass through; every other failure, typed or
// not, is plugin_start_failed and keeps any retry hint.
func PrepareFailure(err error) (code string, retryAfterSec int) {
	var failure *CallError
	if !errors.As(err, &failure) {
		return "plugin_start_failed", 0
	}
	switch failure.Code {
	case "plugin_package_mismatch", "package_missing", "host_storage_failed", "host_busy":
		return failure.Code, failure.RetryAfterSec
	}
	return "plugin_start_failed", failure.RetryAfterSec
}

type Host struct {
	options  Options
	mu       sync.Mutex
	slots    map[Key]*slot
	retiring map[Key]*process
	closed   bool
	newPool  func(int) (*secretmem.Pool, error)
}

// closeTimeout bounds how long Close waits for plugin processes to exit.
const closeTimeout = 5 * time.Second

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
	if o.Transport == nil {
		o.Transport = newFetchTransport(o.AllowAddress)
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
	list := []byte(`{"tools":[`)
	var cursor string
	var count int
	for range 16 {
		var params any
		if cursor != "" {
			params = map[string]string{"cursor": cursor}
		}
		raw, _, err := p.exchange(ctx, h.options.Clock, h.options.InitializeTimeout, "tools/list", params)
		if err != nil {
			return nil, unavailable(time.Second, false, p.stderr.excerpt())
		}
		var page struct {
			Tools      []json.RawMessage `json:"tools"`
			NextCursor string            `json:"nextCursor"`
		}
		if json.Unmarshal(raw, &page) != nil || page.Tools == nil {
			return nil, &CallError{Code: "plugin_package_mismatch"}
		}
		for _, item := range page.Tools {
			encoded, err := json.Marshal(item)
			if err != nil {
				return nil, &CallError{Code: "plugin_package_mismatch"}
			}
			separator := 0
			if count > 0 {
				separator = 1
			}
			if count == MaxListedTools || len(list)+separator+len(encoded)+2 > MaxListedBytes {
				return append(list, ']', '}'), nil
			}
			if separator != 0 {
				list = append(list, ',')
			}
			list = append(list, encoded...)
			count++
		}
		if page.NextCursor == "" || page.NextCursor == cursor || count == MaxListedTools {
			break
		}
		cursor = page.NextCursor
	}
	return append(list, ']', '}'), nil
}

func (h *Host) Call(ctx context.Context, key Key, spec Spec, req Request) (json.RawMessage, error) {
	if req.Timeout < 0 || req.Timeout > 45*time.Second || req.Tool == "" ||
		req.Fetch != nil && (!spec.Proxy || !req.Fetch.usable()) {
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
	secrets := req.Secrets
	if req.Fetch != nil {
		secrets = append(slices.Clone(secrets), req.Fetch.Token)
	}
	p.stderr.protect(secrets, h.newPool)
	if req.Fetch != nil {
		ticket, closeTicket, err := p.openTicket(ctx, req.Fetch, h.options.Transport, req.Timeout)
		if err != nil {
			return nil, unavailable(time.Second, false, "")
		}
		defer closeTicket()
		if params.Meta, err = withTicket(req.Meta, ticket); err != nil {
			return nil, &CallError{Code: "mcp_input_invalid"}
		}
	}
	result, dispatched, err := p.exchange(ctx, h.options.Clock, req.Timeout, "tools/call", params)
	if err != nil {
		var rejection *rpcError
		if errors.As(err, &rejection) {
			return nil, rejection.callError()
		}
		// Only the call's own deadline counts as a crash. A caller that gives up
		// leaves the process running; its late response is dropped by id.
		if dispatched && errors.Is(err, errCallTimeout) {
			h.end(key, p, true)
		}
		return nil, unavailable(time.Second, dispatched, p.stderr.excerpt())
	}
	return result, nil
}

// errCallTimeout is returned when the request's own timer expires. It is kept
// apart from context errors so caller cancellation is never counted as a crash.
var errCallTimeout = errors.New("plugin call timed out")

// rpcServerBusy is the JSON-RPC code the plugin SDK returns when it refuses a
// call before running it because its concurrency limit is reached.
const rpcServerBusy = -32001

// rpcError is a JSON-RPC error answer: the plugin declined the request itself.
type rpcError struct {
	Code int `json:"code"`
}

func (e *rpcError) Error() string { return "plugin declined the request" }

// callError maps a refusal to a known failure that did not run the tool.
func (e *rpcError) callError() *CallError {
	switch e.Code {
	case rpcServerBusy:
		return unavailable(time.Second, false, "")
	case -32602:
		return &CallError{Code: "mcp_input_invalid"}
	default:
		return &CallError{Code: "ops_upstream_rejected"}
	}
}

func (h *Host) reserve(ctx context.Context, key Key, spec Spec) (*process, func(), error) {
	var p *process
	for {
		var err error
		p, err = h.ready(ctx, key, spec)
		if err != nil {
			return nil, nil, err
		}
		h.mu.Lock()
		s := h.slots[key]
		if s != nil && s.current == p {
			p.calls++
			h.mu.Unlock()
			break
		}
		// The process ended between ready and here, typically on its idle
		// deadline. While the slot still serves this spec, start over.
		retry := s != nil && s.spec.equal(spec)
		h.mu.Unlock()
		if !retry {
			return nil, nil, unavailable(time.Second, false, "")
		}
	}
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
			(key.PackageSHA256 == "" || key.PackageSHA256 == k.PackageSHA256) &&
			(key.Server == "" || key.Server == k.Server) {
			h.retireSlotLocked(k, s)
			delete(h.slots, k)
		}
	}
}

// Close stops every server, refuses new calls and waits, at most closeTimeout,
// for all plugin processes to exit.
func (h *Host) Close() error {
	h.mu.Lock()
	h.closed = true
	for k, s := range h.slots {
		h.retireSlotLocked(k, s)
		delete(h.slots, k)
	}
	exits := make([]<-chan struct{}, 0, len(h.retiring))
	for _, p := range h.retiring {
		exits = append(exits, p.exited)
	}
	h.mu.Unlock()
	if idle, ok := h.options.Transport.(interface{ CloseIdleConnections() }); ok {
		defer idle.CloseIdleConnections()
	}
	timer := h.options.Clock.NewTimer(closeTimeout)
	defer timer.Stop()
	for _, exited := range exits {
		select {
		case <-exited:
		case <-timer.C():
			return errors.New("plugin processes did not exit in time")
		}
	}
	return nil
}

func (h *Host) retireSlotLocked(k Key, s *slot) {
	close(s.stopped)
	if s.current != nil {
		h.retiring[k] = s.current
		s.current.stop()
		s.current = nil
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
		if h.closed {
			h.mu.Unlock()
			return nil, unavailable(time.Second, false, "")
		}
		if s == nil {
			s = h.slots[key]
			if s != nil && !s.spec.equal(spec) {
				// A new spec for the same key replaces the old server.
				h.retireSlotLocked(key, s)
				s = nil
			}
			if s == nil {
				stored := spec
				stored.Args = slices.Clone(spec.Args)
				s = &slot{spec: stored, stopped: make(chan struct{})}
				h.slots[key] = s
			}
		}
		if h.slots[key] != s || !s.spec.equal(spec) {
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
			s.current = newProcess(s.spec.Proxy)
			go h.run(key, s.current, s.spec)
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
	err := p.start(p.ctx, spec)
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
			// Any JSON-RPC answer, even an error, shows the process is alive.
			var rejection *rpcError
			if err != nil && !errors.As(err, &rejection) {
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
	proxy       bool
	// handlers holds one slot per goroutine serving a fetch request.
	handlers chan struct{}

	mu      sync.Mutex
	id      uint64
	pending map[uint64]chan frame
	tickets map[string]*fetchTicket
}

func newProcess(proxy bool) *process {
	ctx, cancel := context.WithCancel(context.Background())
	return &process{
		ctx: ctx, cancel: cancel,
		initialized: make(chan struct{}), done: make(chan struct{}), exited: make(chan struct{}),
		activity: make(chan struct{}, 1), writes: make(chan writeFrame), pending: make(map[uint64]chan frame),
		proxy: proxy, handlers: make(chan struct{}, maxFetchHandlers), tickets: make(map[string]*fetchTicket),
	}
}

func (p *process) stop() {
	close(p.done)
	p.cancel()
}

func (p *process) start(ctx context.Context, spec Spec) error {
	root, err := filepath.EvalSymlinks(spec.Root)
	if err != nil {
		return err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	command, ok := strings.CutPrefix(spec.Command, "./")
	if !ok || command == "" || command == "." {
		return errors.New("invalid local plugin command")
	}
	executable, err := resolvePluginPath(root, command)
	if err != nil {
		return err
	}
	data, err := filepath.Abs(spec.Data)
	if err != nil || spec.Data == "" {
		return errors.New("invalid local plugin data directory")
	}

	cwd, err := pluginWorkingDir(root, data, spec.Cwd)
	if err != nil {
		return err
	}
	expand := strings.NewReplacer("${PLUGIN_ROOT}", root, "${PLUGIN_DATA}", data)
	args := make([]string, len(spec.Args))
	for i, arg := range spec.Args {
		args[i] = expand.Replace(arg)
	}
	cmd := pluginCommand(ctx, executable, args)
	home, _ := os.UserHomeDir()
	cmd.Dir = cwd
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
		limit := maxFrameSize
		if p.proxy {
			limit = proxyFrameSize
		}
		scan.Buffer(make([]byte, 4096), limit)
		for scan.Scan() {
			var f frame
			err := json.Unmarshal(scan.Bytes(), &f)
			switch {
			case p.proxy && f.Method == fetchMethod:
				p.dispatchFetch(scan.Bytes())
			case err == nil && len(scan.Bytes()) < maxFrameSize && f.JSONRPC == "2.0" && f.Method == "" && f.ID != 0:
				p.mu.Lock()
				if ch := p.pending[f.ID]; ch != nil {
					delete(p.pending, f.ID)
					ch <- f
				}
				p.mu.Unlock()
			}
			// Only fetch requests may use the larger frame.
			oversized := len(scan.Bytes()) >= maxFrameSize && f.Method != fetchMethod
			clear(scan.Bytes())
			if oversized {
				break
			}
		}
		p.cancelTickets()
		// A plugin that closes stdout and keeps running is unusable. Kill
		// before Wait so the process group id cannot have been reused.
		_ = killProcess(cmd)
		_ = cmd.Wait()
		stopClose()
		p.stderr.finish()
		close(p.exited)
	}()
	return nil
}

func pluginWorkingDir(root, data, cwd string) (string, error) {
	switch {
	case cwd == "", cwd == "${PLUGIN_ROOT}":
		return root, nil
	case cwd == "${PLUGIN_DATA}":
		return resolvePluginPath(data, ".")
	case strings.HasPrefix(cwd, "./"):
		return resolvePluginPath(root, strings.TrimPrefix(cwd, "./"))
	case strings.HasPrefix(cwd, "${PLUGIN_ROOT}/"):
		return resolvePluginPath(root, strings.TrimPrefix(cwd, "${PLUGIN_ROOT}/"))
	case strings.HasPrefix(cwd, "${PLUGIN_DATA}/"):
		return resolvePluginPath(data, strings.TrimPrefix(cwd, "${PLUGIN_DATA}/"))
	default:
		return "", errors.New("invalid local plugin working directory")
	}
}

func resolvePluginPath(root, relative string) (string, error) {
	name := filepath.FromSlash(relative)
	if !filepath.IsLocal(name) || filepath.Clean(name) != name || strings.ContainsAny(relative, "\\:\x00") ||
		strings.Contains(relative, "${") {
		return "", errors.New("invalid local plugin path")
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(canonicalRoot, name))
	if err != nil {
		return "", err
	}
	child, err := filepath.Rel(canonicalRoot, resolved)
	if err != nil || !filepath.IsLocal(child) {
		return "", errors.New("local plugin path escapes its root")
	}
	return resolved, nil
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
	_, _, err := p.transmit(ctx, clock, timeout, f, nil)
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
		return nil, false, errCallTimeout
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
			if len(r.Error) != 0 {
				var rejection rpcError
				if json.Unmarshal(r.Error, &rejection) != nil {
					return nil, true, errors.New("invalid plugin RPC response")
				}
				return nil, true, &rejection
			}
			if len(r.Result) == 0 {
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
			return nil, true, errCallTimeout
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

// maxCredentialPool caps the locked memory one plugin process may take for
// masking its credentials.
const maxCredentialPool = 64 << 10

// protect registers secret values with the stderr guard. Values shorter than
// secretguard.MinVariantLen cannot be masked reliably, so any such value hides
// stderr for this process instead.
func (d *diagnostics) protect(secrets [][]byte, newPool func(int) (*secretmem.Pool, error)) {
	values := make([][]byte, 0, len(secrets))
	short := false
	for _, value := range secrets {
		switch {
		case len(value) >= secretguard.MinVariantLen:
			values = append(values, value)
		case len(value) > 0:
			short = true
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.finished || d.suppressed {
		return
	}
	if short {
		d.suppressLocked()
		return
	}
	if len(values) == 0 {
		return
	}
	if d.guard == nil {
		pool, err := newPool(credentialPoolSize(values))
		if err != nil {
			d.suppressLocked()
			return
		}
		d.pool = pool
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			clear(key)
			d.suppressLocked()
			return
		}
		d.guard, err = secretguard.New(secretguard.Options{Pool: pool, Key: key})
		clear(key)
		if err != nil {
			d.suppressLocked()
			return
		}
		d.registered = make(map[[sha256.Size]byte]struct{})
	}
	for _, value := range values {
		sum := sha256.Sum256(value)
		if _, known := d.registered[sum]; known {
			continue
		}
		if _, err := d.guard.Add("addon", strconv.Itoa(len(d.registered)), value); err != nil {
			// The pool cannot hold this value: hide all stderr instead.
			d.suppressLocked()
			return
		}
		d.registered[sum] = struct{}{}
	}
}

// credentialPoolSize sizes the guard's locked pool from the first credentials
// seen, with room for the same amount again when they rotate.
func credentialPoolSize(values [][]byte) int {
	size := secretguard.KeyPoolBytes()
	for _, value := range values {
		size += secretguard.EntryPoolBytes(len(value), 0)
	}
	return min(2*size, maxCredentialPool)
}

// JSONString decodes a JSON string literal into a new byte slice without an
// intermediate string, so the caller can clear it; null is an empty value.
func JSONString(raw []byte) ([]byte, bool) {
	if string(raw) == "null" {
		return nil, true
	}
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil, false
	}
	body := raw[1 : len(raw)-1]
	// Unescaping never grows the text, so out is never reallocated and no
	// partial copy is left behind.
	out := make([]byte, 0, len(body))
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' {
			out = append(out, c)
			continue
		}
		i++
		if i == len(body) {
			clear(out)
			return nil, false
		}
		switch body[i] {
		case '"', '\\', '/':
			out = append(out, body[i])
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'u':
			r, ok := hexRune(body[i+1:])
			if !ok {
				clear(out)
				return nil, false
			}
			i += 4
			if utf16.IsSurrogate(r) {
				if len(body) > i+2 && body[i+1] == '\\' && body[i+2] == 'u' {
					if low, ok := hexRune(body[i+3:]); ok && utf16.DecodeRune(r, low) != utf8.RuneError {
						r = utf16.DecodeRune(r, low)
						i += 6
					} else {
						r = utf8.RuneError
					}
				} else {
					r = utf8.RuneError
				}
			}
			out = utf8.AppendRune(out, r)
		default:
			clear(out)
			return nil, false
		}
	}
	return out, true
}

func hexRune(text []byte) (rune, bool) {
	if len(text) < 4 {
		return 0, false
	}
	var r rune
	for _, c := range text[:4] {
		switch {
		case '0' <= c && c <= '9':
			c -= '0'
		case 'a' <= c && c <= 'f':
			c = c - 'a' + 10
		case 'A' <= c && c <= 'F':
			c = c - 'A' + 10
		default:
			return 0, false
		}
		r = r<<4 | rune(c)
	}
	return r, true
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
