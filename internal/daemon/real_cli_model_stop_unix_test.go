//go:build !windows

package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/lumenlanai/kite/wire"
)

func modelStopHookArgv(t *testing.T, kind, path string) []string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return []string{exe, "-test.run=^TestModelStopHookCaptureProcess$", "--", kind, path}
}

func modelStopRealCLI(t *testing.T, name string) string {
	t.Helper()
	if os.Getenv("KITE_REAL_CLI_TEST") != "1" {
		t.Skip("opt in with KITE_REAL_CLI_TEST=1; never run on mac")
	}
	if runtime.GOOS != "linux" {
		t.Fatal("model-stop real CLI gates must run serially on the host's Linux machine")
	}
	p, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("required real CLI %s missing: %v", name, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, p, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("%s version: %v", name, err)
	}
	t.Logf("real CLI=%s version=%s", p, strings.TrimSpace(string(out)))
	return p
}

func modelStopStartReal(t *testing.T, bin string, args, env []string, dir string) *modelStopRealProcess {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Dir = dir
	// The session leader is also the process-group leader; cleanup kills the
	// whole group, including children holding the stub HTTP connection.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	term, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 36, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	r := &modelStopRealProcess{cmd: cmd, term: term, done: make(chan struct{}), outputDone: make(chan struct{})}
	go func() {
		defer close(r.outputDone)
		buf := make([]byte, 8192)
		for {
			n, e := term.Read(buf)
			r.mu.Lock()
			if r.output.Len() < 2<<20 {
				r.output.Write(buf[:n])
			}
			r.mu.Unlock()
			if e != nil {
				return
			}
		}
	}()
	go func() { _ = cmd.Wait(); close(r.done) }()
	t.Cleanup(func() {
		r.stop()
		for _, done := range []<-chan struct{}{r.done, r.outputDone} {
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Errorf("real CLI process/output did not close after process-group kill; TUI=%s", tuiSummaryText(r.screen(), 1500))
			}
		}
	})
	return r
}

type modelStopRealProcess struct {
	cmd        *exec.Cmd
	term       *os.File
	done       chan struct{}
	mu         sync.Mutex
	output     bytes.Buffer
	outputDone chan struct{}
	stopOnce   sync.Once
}

func (r *modelStopRealProcess) screen() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.output.String()
}

func (r *modelStopRealProcess) stop() {
	r.stopOnce.Do(func() {
		modelStopKillProcessGroup(r.cmd)
		_ = r.term.Close()
	})
}

func modelStopKillProcessGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
	}
}

func modelStopIsolatedEnv(home, base string, extra ...string) []string {
	// An allowlist prevents both provider credentials and inherited CLI settings
	// leaking into the child. HOME overrides exist ONLY in this test harness.
	env := []string{"PATH=" + os.Getenv("PATH"), "TERM=xterm-256color", "LANG=C.UTF-8", "HOME=" + home, "CODEX_HOME=" + filepath.Join(home, "codex"), "CLAUDE_CONFIG_DIR=" + filepath.Join(home, "claude"), "KITE_MODEL_STOP_CAPTURE=1", "NO_PROXY=127.0.0.1,localhost"}
	env = append(env, "ANTHROPIC_BASE_URL="+base, "ANTHROPIC_API_KEY="+modelStopLocalAPIKey, "CAP_MODEL_STOP_TEST_KEY="+modelStopLocalAPIKey, "CLAUDE_CODE_MAX_RETRIES=0", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1")
	return append(env, extra...)
}

const modelStopLocalAPIKey = "kite-local-stub-only"

func modelStopCaptured(path string) []map[string]json.RawMessage {
	b, _ := os.ReadFile(path)
	var rows []map[string]json.RawMessage
	scan := bufio.NewScanner(bytes.NewReader(b))
	scan.Buffer(make([]byte, 4096), 1<<20)
	for scan.Scan() {
		var row map[string]json.RawMessage
		if json.Unmarshal(scan.Bytes(), &row) == nil {
			rows = append(rows, row)
		}
	}
	return rows
}

func modelStopPollContext(t *testing.T, ctx context.Context, timeout time.Duration, probe func() bool, onTimeout ...func()) {
	t.Helper()
	fail := func() {
		for _, logEvidence := range onTimeout {
			logEvidence()
		}
		t.Fatal("real CLI evidence did not arrive before deadline")
	}
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		if probe() {
			return
		}
		select {
		case <-tick.C:
		case <-timer.C:
			fail()
		case <-ctx.Done():
			fail()
		}
	}
}

func TestRealCLIModelStopClaudeStopFailure(t *testing.T) {
	requireRealCLI(t)
	rows := modelStopClaudeRun(t, 529, `{"type":"error","error":{"type":"overloaded_error","message":"local overload"}}`, false)
	modelStopAssertClaudeFailure(t, rows, "server_error", wire.ModelStopClassTransient, wire.ModelStopCodeStream)
	t.Run("user_interrupt", func(t *testing.T) {
		for _, r := range modelStopClaudeRun(t, 0, "", true) {
			if string(r["kind"]) == `"StopFailure"` {
				t.Fatal("user Esc unexpectedly fires StopFailure")
			}
		}
	})
	t.Run("older_version", func(t *testing.T) {
		bin := os.Getenv("KITE_MODEL_STOP_OLD_CLAUDE_BIN")
		if bin == "" {
			t.Fatal("待核4: supply isolated old CLI via KITE_MODEL_STOP_OLD_CLAUDE_BIN; no credential/config reuse")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		home := t.TempDir()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(529)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"local old-version probe"}}`)
		}))
		defer func() { srv.CloseClientConnections(); srv.Close() }()
		cmd := exec.CommandContext(ctx, bin, "--settings", `{"hooks":{"StopFailure":[]}}`, "--print", "--model", "claude-sonnet-4-5", "Say OK")
		cmd.Env = modelStopIsolatedEnv(home, srv.URL)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Cancel = func() error { modelStopKillProcessGroup(cmd); return nil }
		cmd.WaitDelay = 2 * time.Second
		defer modelStopKillProcessGroup(cmd)
		out, err := cmd.CombinedOutput()
		t.Logf("older CLI hook-key startup exit=%v output=%s; version gate remains fail closed", err, tuiSummaryText(string(out), 1000))
		if ctx.Err() != nil {
			t.Fatal("older Claude probe exceeded its 10s deadline")
		}
	})
}

func modelStopClaudeRun(t *testing.T, status int, body string, interrupt bool) []map[string]json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), modelStopClaudeCaseTimeout)
	defer cancel()
	bin := modelStopRealCLI(t, "claude")
	home := t.TempDir()
	work := t.TempDir()
	path := filepath.Join(home, "hooks.jsonl")
	requested := make(chan struct{}, 1)
	ended := make(chan struct{})
	var proc *modelStopRealProcess
	logEvidence := func() {
		if proc != nil {
			t.Logf("待核4 TUI=%s", tuiSummaryText(proc.screen(), 1500))
		}
		rows := modelStopCaptured(path)
		t.Logf("待核4 received hooks=%d", len(rows))
		for _, row := range rows {
			t.Logf("待核4 hook kind=%s payload=%s", row["kind"], row["payload"])
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requested <- struct{}{}:
		default:
		}
		if interrupt {
			select {
			case <-r.Context().Done():
			case <-ended:
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	defer func() {
		if !modelStopCloseServer(ctx, srv, func() {
			close(ended)
			if proc != nil {
				proc.stop()
			}
		}) {
			logEvidence()
			t.Fatal("Claude case exceeded 60s while closing the local stub")
		}
	}()
	hooks := map[string]any{"StopFailure": []any{commandHookGroup(modelStopHookArgv(t, "StopFailure", path), "")}, "Stop": []any{commandHookGroup(modelStopHookArgv(t, "Stop", path), "")}}
	settings, _ := json.Marshal(map[string]any{"hooks": hooks})
	modelStopWriteClaudeConfig(t, home, work)
	proc = modelStopStartReal(t, bin, []string{"--settings", string(settings), "--model", "claude-sonnet-4-5", "--dangerously-skip-permissions", "--permission-mode", "bypassPermissions", "Say OK"}, modelStopIsolatedEnv(home, srv.URL), work)
	if interrupt {
		select {
		case <-requested:
		case <-ctx.Done():
			logEvidence()
			t.Fatal("Claude request not started before interrupt")
		}
		_, _ = proc.term.Write([]byte{0x1b})
		// Native CLI settle; no failure hook must be synthesized for user Esc.
		tick := time.NewTimer(2 * time.Second)
		defer tick.Stop()
		select {
		case <-tick.C:
		case <-ctx.Done():
			logEvidence()
			t.Fatal("Claude case exceeded 60s while settling user interrupt")
		}
	} else {
		modelStopPollContext(t, ctx, 45*time.Second, func() bool {
			for _, r := range modelStopCaptured(path) {
				if string(r["kind"]) == `"StopFailure"` {
					return true
				}
			}
			return false
		}, logEvidence)
	}
	logEvidence()
	return modelStopCaptured(path)
}

// Closing client connections alone cannot release a handler that ignores a
// disconnected peer. finish also signals the test end and stops the CLI group.
// Bound Close itself so even a broken handler cannot consume -test.timeout.
func modelStopCloseServer(ctx context.Context, srv *httptest.Server, finish func()) bool {
	finish()
	srv.CloseClientConnections()
	closed := make(chan struct{})
	go func() { srv.Close(); close(closed) }()
	select {
	case <-closed:
		return true
	case <-ctx.Done():
		return false
	}
}

const modelStopClaudeCaseTimeout = 60 * time.Second

// These approvals belong only to the private local-stub profile. Claude 2.1.314
// otherwise stops before its first request at the API-key and bypass dialogs.
func modelStopWriteClaudeConfig(t *testing.T, home, work string) {
	t.Helper()
	dir := filepath.Join(home, "claude")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(map[string]any{
		"hasCompletedOnboarding":        true,
		"theme":                         "dark",
		"projects":                      map[string]any{work: map[string]bool{"hasTrustDialogAccepted": true}},
		"customApiKeyResponses":         map[string][]string{"approved": {modelStopLocalAPIKey}, "rejected": {}},
		"bypassPermissionsModeAccepted": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), config, 0600); err != nil {
		t.Fatal(err)
	}
}

// Assert the observed local-stub envelope, not an assumed official-endpoint
// payload: 2.1.314 emits server_error for both 529 and 500, without error_details.
func modelStopAssertClaudeFailure(t *testing.T, rows []map[string]json.RawMessage, native string, class, code string) {
	t.Helper()
	found := false
	for _, row := range rows {
		if string(row["kind"]) == `"Stop"` {
			t.Fatal("Stop fired for model failure")
		}
		if string(row["kind"]) != `"StopFailure"` {
			continue
		}
		found = true
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(row["payload"], &payload); err != nil {
			t.Fatal(err)
		}
		if _, exists := payload["error_details"]; exists {
			t.Fatalf("local-stub envelope changed: unexpected error_details: %s", row["payload"])
		}
		rec, ok := normalizeVendorOutcome("claude-code", "failed", row["payload"])
		if !ok || rec.ModelStop == nil || rec.ModelStop.Native != native || rec.ModelStop.Class != class || rec.ModelStop.Code != code {
			t.Fatalf("real StopFailure not normalized: payload=%s outcome=%+v", row["payload"], rec)
		}
	}
	if !found {
		t.Fatal("no real StopFailure captured")
	}
}

func TestRealCLIModelStopClaudeServer(t *testing.T) {
	requireRealCLI(t)
	_ = modelStopRealCLI(t, "claude")
	for _, tc := range []struct {
		name   string
		status int
		body   string
		native string
		class  string
		code   string
	}{
		{"500", 500, `{"type":"error","error":{"type":"api_error","message":"local server error"}}`, "server_error", wire.ModelStopClassTransient, wire.ModelStopCodeStream},
		{"429", 429, `{"type":"error","error":{"type":"rate_limit_error","message":"local rate limit"}}`, "rate_limit", wire.ModelStopClassGeneral, wire.ModelStopCodeQuota},
		{"401", 401, `{"type":"error","error":{"type":"authentication_error","message":"local authentication error"}}`, "authentication_failed", wire.ModelStopClassGeneral, wire.ModelStopCodeLogin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := modelStopClaudeRun(t, tc.status, tc.body, false)
			modelStopAssertClaudeFailure(t, rows, tc.native, tc.class, tc.code)
		})
	}
}
