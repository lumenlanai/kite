package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

// ── 设计 A：ActiveSessions 判活跃（字节窗口 / shell 硬阻断 / await-input） ────────────────

// fakeAwaitSession 自报停在 await-input 态（原生 permission / 菜单提示），字节静默但在等用户。
type fakeAwaitSession struct {
	fakeSession
	awaiting bool
}

func (s *fakeAwaitSession) awaitingInput() bool { return s.awaiting }

var _ awaitInputProbe = (*fakeAwaitSession)(nil)

type fakeEndedSession struct {
	fakeSession
	ended bool
}

func (s *fakeEndedSession) runtimeEnded() bool { return s.ended }

var _ runtimeEndedProbe = (*fakeEndedSession)(nil)

//go:noinline
func waitOnDiagTestMutex(mu *sync.Mutex, started chan<- struct{}, sentinel string) {
	close(started)
	mu.Lock()
	runtime.KeepAlive(sentinel)
	mu.Unlock()
}

func TestStallWatchdogDumpsSanitizedStacksOnce(t *testing.T) {
	const sentinel = "diagnostic-fixture-stack-marker"
	var mu sync.Mutex
	mu.Lock()
	locked := make(chan struct{})
	go waitOnDiagTestMutex(&mu, locked, sentinel)
	<-locked
	defer mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for {
		_, waiters := daemonStacks(64 << 10)
		var found bool
		for _, waiter := range waiters {
			found = found || strings.Contains(waiter.At, "waitOnDiagTestMutex")
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("mutex waiter missing from stack summary")
		}
		time.Sleep(10 * time.Millisecond)
	}

	now := time.Now()
	l := &RelayLink{cfg: &Config{Heartbeat: 20 * time.Second}, log: zap.NewNop()}
	state := &linkDiagState{since: now.Add(-time.Minute)}
	l.diagLink.Store(state)
	var log bytes.Buffer
	w := &stallWatchdog{link: l, now: func() time.Time { return now }, out: &log}
	w.tick()
	if log.Len() > 64<<10 {
		t.Fatal("watchdog exceeded its output limit")
	}
	var stacks strings.Builder
	for _, line := range bytes.Split(bytes.TrimSpace(log.Bytes()), []byte{'\n'}) {
		if len(line) > 4000 {
			t.Fatal("watchdog log line exceeded its limit")
		}
		var part stallLine
		if err := json.Unmarshal(line, &part); err != nil {
			t.Fatal(err)
		}
		stacks.WriteString(part.Stacks)
	}
	first := stacks.String()
	if !strings.Contains(first, "goroutine") || !strings.Contains(first, "waitOnDiagTestMutex") {
		t.Fatal("watchdog did not include the sanitized call stack")
	}
	if strings.Contains(first, "(0x") || strings.Contains(first, sentinel) {
		t.Fatal("watchdog included a stack argument")
	}
	l.diagLink.Store(nil)
	w.tick()
	l.diagLink.Store(state)
	now = now.Add(time.Minute)
	log.Reset()
	w.tick()
	if !strings.Contains(log.String(), `"trigger":"heartbeat"`) || strings.Contains(log.String(), `"stacks"`) {
		t.Fatal("a second episode within ten minutes did not produce only a summary")
	}

	home := t.TempDir()
	t.Setenv("KITE_DAEMON_STALL_WATCHDOG", "0")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startStallWatchdog(ctx, l, l.log)
	startDiagTrigger(ctx, l)
	d := activeDaemonDiag.Load()
	if d == nil {
		t.Fatal("diagnostic service not started")
	}
	inWrite, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	writeDiag := func(path string, file daemonDiagFile) error {
		close(inWrite)
		<-resume
		return writeDaemonDiag(path, file)
	}
	d.writeOverride.Store(&writeDiag)
	if err := os.MkdirAll(d.dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.dir, "request"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inWrite:
	case <-time.After(2 * time.Second):
		t.Fatal("trigger file did not generate diagnostics with watchdog disabled")
	}

	mcp := newMCPServer(l, l.log)
	call := func() (rpcResponse, []byte) {
		t.Helper()
		raw, ok := mcp.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"kite_diagnose_daemon","arguments":{}}}`))
		if !ok {
			t.Fatal("diagnostic tool did not reply")
		}
		var reply rpcResponse
		if err := json.Unmarshal(raw, &reply); err != nil {
			t.Fatal(err)
		}
		result, ok := reply.Result.(map[string]any)
		if !ok || result["isError"] == true {
			t.Fatalf("diagnostic tool error: %s", raw)
		}
		return reply, raw
	}
	var path string
	for i := 0; i < 2; i++ {
		reply, raw := call()
		summary, ok := reply.Result.(map[string]any)["structuredContent"].(map[string]any)
		if !ok || summary["accepted"] != true {
			t.Fatalf("expected accepted diagnostic: %s", raw)
		}
		got, _ := summary["path"].(string)
		if got == "" || i > 0 && got != path {
			t.Fatal("concurrent diagnosis did not reuse the same path")
		}
		path = got
	}
	release()
	deadline = time.Now().Add(2 * time.Second)
	for d.current.Load().result.Load() == nil {
		if time.Now().After(deadline) {
			t.Fatal("diagnostic generation did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > 1<<20 || runtime.GOOS != "windows" && fi.Mode().Perm() != 0600 {
		t.Fatalf("diagnostic size or permissions out of bounds: %d %v", fi.Size(), fi.Mode())
	}
	files, err := filepath.Glob(filepath.Join(d.dir, "daemon-diag-*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("created %d diagnostics: %v", len(files), err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved daemonDiagFile
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Outbox.Available || saved.Conv.Available || saved.Growth.Available {
		t.Fatal("a signal without a registration was reported as available")
	}
	if bytes.Contains(raw, []byte(sentinel)) || strings.Contains(saved.Stacks, "(0x") {
		t.Fatal("diagnostic file exposed stack arguments")
	}
	found := false
	for _, waiter := range saved.Waiters {
		found = found || strings.Contains(waiter.At, "waitOnDiagTestMutex")
	}
	if !found {
		t.Fatal("diagnostic file omitted the mutex waiter")
	}
	_, reply := call()
	if !bytes.Contains(reply, []byte(`"memory"`)) || bytes.Contains(reply, []byte(`"stacks"`)) {
		t.Fatal("MCP did not return the numeric summary without stacks")
	}
}
