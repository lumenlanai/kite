package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

func realCLIStallWindow() time.Duration {
	seconds, err := strconv.Atoi(os.Getenv("KITE_REAL_CLI_STALL_SECONDS"))
	if err != nil || seconds < 15 || seconds > 600 {
		seconds = 45
	}
	return time.Duration(seconds) * time.Second
}

type stallJudge struct {
	window         time.Duration
	start, changed time.Time
	signature      string
	startBytes     int64
}

func newStallJudge(window time.Duration) *stallJudge { return &stallJudge{window: window} }

func (j *stallJudge) observe(now time.Time, sig string, bytes int64, busy bool) bool {
	if j.start.IsZero() {
		j.start = now
	}
	if !busy {
		j.changed = time.Time{}
		return false
	}
	if j.changed.IsZero() || sig != j.signature {
		j.signature, j.changed, j.startBytes = sig, now, bytes
		return false
	}
	return now.Sub(j.changed) >= j.window
}

type stallVerdict struct {
	kind, detail, raw       string
	silent, elapsed, window time.Duration
	bytes                   int64
}

func (j *stallJudge) verdict(now time.Time, kind, detail, raw string, bytes int64) stallVerdict {
	return stallVerdict{kind: kind, silent: now.Sub(j.changed), elapsed: now.Sub(j.start), window: j.window, bytes: bytes - j.startBytes, detail: detail, raw: raw}
}

func tailBytes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	s = s[len(s)-limit:]
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

func (v stallVerdict) report() string {
	reason := "静默"
	if v.bytes >= 1024 {
		reason = fmt.Sprintf("一直有输出但没有新内容（%d 字节）", v.bytes)
	}
	header := fmt.Sprintf("%s：%s；无新内容 %v，窗口 %v，总等待 %v\n", v.kind, reason, v.silent, v.window, v.elapsed)
	body := header + tailBytes(v.detail, 4096) + "\n原始输出尾部：" + fmt.Sprintf("%q", tailBytes(v.raw, 1024))
	return header + tailBytes(body[len(header):], 8192-len(header))
}

func screenSignature(screen string) string {
	var b strings.Builder
	for _, line := range strings.Split(string(stripANSI([]byte(screen))), "\n") {
		if claudeWorkingLine(line) {
			continue
		}
		for _, c := range line {
			if unicode.IsSpace(c) || unicode.IsDigit(c) || strings.ContainsRune("·✢✳✶✻✽*•◦●○◐◓◑◒", c) || c >= 0x2800 && c <= 0x28ff {
				continue
			}
			b.WriteRune(c)
		}
	}
	return b.String()
}

func eventSignature(line string) string {
	line = strings.NewReplacer(`\n`, "", `\r`, "", `\t`, "").Replace(line)
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, line)
}
func progressSignature(p wire.RemoteAgentProgress) string {
	return fmt.Sprintf("%q/%q/%q", p.Code, p.Action, p.Text)
}
func ptyRawTail(ps *ptySession) string {
	ps.ringMu.Lock()
	defer ps.ringMu.Unlock()
	return tailBytes(string(ps.ring), 1024)
}

func ptyObserve(ps *ptySession) (string, int64, bool, string) {
	raw, seq, _, _ := ps.Snapshot()
	screen := string(stripANSI(raw))
	lines := strings.Split(screen, "\n")
	busy := false
	if ps.convProj != nil {
		_, state := ps.convProj.CurrentTurn()
		busy = state == wire.ConvTurnRunning
	}
	nonempty := make([]string, 0, len(lines))
	for index, line := range lines {
		busy = busy || (index >= len(lines)-8 && claudeWorkingLine(line))
		if strings.TrimSpace(line) != "" {
			nonempty = append(nonempty, line)
		}
	}
	if len(nonempty) > 40 {
		nonempty = nonempty[len(nonempty)-40:]
	}
	return screenSignature(screen), seq, busy, strings.Join(nonempty, "\n")
}

func realCLIWait(t *testing.T, ps *ptySession, within, interval time.Duration, ready func() bool) bool {
	t.Helper()
	window := realCLIStallWindow()
	judge := newStallJudge(window)
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if ready() {
			return true
		}
		if ps != nil && within > window {
			sig, seq, busy, screen := ptyObserve(ps)
			now := time.Now()
			if judge.observe(now, sig, seq, busy) {
				t.Log(judge.verdict(now, "读屏", screen, ptyRawTail(ps), seq).report())
				return false
			}
		}
		time.Sleep(interval)
	}
	return false
}

type watchedOutput struct {
	mu     sync.Mutex
	raw    string
	count  int64
	output *capWriter
}

func (w *watchedOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.raw = tailBytes(w.raw+string(p), 1024)
	w.count += int64(len(p))
	w.mu.Unlock()
	return w.output.Write(p)
}

func runRealCLIWatched(t *testing.T, ctx context.Context, cmd *exec.Cmd, timeout time.Duration, enabled bool) cappedProcResult {
	if !enabled || timeout <= realCLIStallWindow() {
		return runCappedProcess(ctx, cmd, timeout)
	}
	out, stderr := &watchedOutput{}, &watchedOutput{output: &capWriter{limit: maxRemoteOutputBytes}}
	var lines []string
	var signature string
	var changes int64
	out.output = &capWriter{limit: maxRemoteOutputBytes, onLine: func(line string) {
		out.mu.Lock()
		defer out.mu.Unlock()
		if sig := eventSignature(line); sig != "" && sig != signature {
			signature = sig
			changes++
		}
		lines = append(lines, tailBytes(line, 300))
		lines = lines[max(0, len(lines)-20):]
	}}
	outGuard, errGuard := newRuntimeGuardWriter(out), newRuntimeGuardWriter(stderr)
	cmd.Stdout, cmd.Stderr = outGuard, errGuard
	cmd.WaitDelay = 5 * time.Second
	setProcGroup(cmd)
	if err := cmd.Start(); err != nil {
		return cappedProcResult{exitCode: -1, startErr: err}
	}
	clearEnvSecret(cmd)
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		outGuard.Close()
		errGuard.Close()
		done <- err
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	watchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	judge := newStallJudge(realCLIStallWindow())
	for {
		select {
		case err := <-done:
			return cappedProcResult{stdout: out.output.String(), stderr: stderr.output.String(), exitCode: exitCodeOf(err)}
		case now := <-ticker.C:
			out.mu.Lock()
			if judge.observe(now, strconv.FormatInt(changes, 10), out.count, true) {
				verdict := judge.verdict(now, "事件流", strings.Join(lines, "\n"), out.raw, out.count)
				out.mu.Unlock()
				killProcGroup(cmd)
				<-done
				stderr.mu.Lock()
				verdict.raw += stderr.raw
				stderr.mu.Unlock()
				t.Fatal(verdict.report())
			}
			out.mu.Unlock()
		case <-watchCtx.Done():
			killProcGroup(cmd)
			<-done
			return cappedProcResult{stdout: out.output.String(), stderr: stderr.output.String(), exitCode: -1, timedOut: errors.Is(watchCtx.Err(), context.DeadlineExceeded), cancelled: errors.Is(watchCtx.Err(), context.Canceled)}
		}
	}
}

func runRemoteAgentWatched(t *testing.T, link *RelayLink, req wire.RemoteAgentRequest) wire.RemoteAgentResponse {
	vendor := wire.VendorOf(req.Agent)
	argv, ok := remoteAgentArgv(vendor, req.Prompt)
	_, streamed := headlessStreamArgs(vendor, argv)
	if !ok || !streamed || req.MaxRuntimeSeconds > 0 && time.Duration(req.MaxRuntimeSeconds)*time.Second <= realCLIStallWindow() {
		return link.runRemoteAgent(req)
	}
	frames := make(chan wire.Frame, 256)
	link.mu.Lock()
	original := link.send
	link.send = frames
	link.mu.Unlock()
	defer func() {
		link.mu.Lock()
		link.send = original
		link.mu.Unlock()
	}()
	done := make(chan wire.RemoteAgentResponse, 1)
	go func() { done <- link.runRemoteAgent(req) }()
	judge := newStallJudge(realCLIStallWindow())
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var count int64
	var last string
	var lines []string
	for {
		select {
		case response := <-done:
			return response
		case frame := <-frames:
			if original != nil {
				select {
				case original <- frame:
				default:
				}
			}
			if frame.Type == wire.TypeRemoteAgentProgress {
				var progress wire.RemoteAgentProgress
				if frame.Decode(&progress) == nil && progress.ReqID == req.ReqID {
					if sig := progressSignature(progress); sig != last {
						last = sig
						count++
					}
					lines = append(lines, tailBytes(string(frame.Payload), 300))
					lines = lines[max(0, len(lines)-20):]
				}
			}
		case now := <-ticker.C:
			if judge.observe(now, strconv.FormatInt(count, 10), count, true) {
				verdict := judge.verdict(now, "事件流", strings.Join(lines, "\n"), "", count)
				link.cancelRemoteAgent(req.ReqID)
				<-done
				t.Fatal(verdict.report())
			}
		}
	}
}

func TestCLIStallJudgeFailsWithinAMinute(t *testing.T) {
	if os.Getenv("KITE_STALL_FIXTURE") == "1" {
		cmd := exec.Command("sh", "-c", `sleep 30 & echo $! > "$KITE_STALL_PID"; echo '{"type":"turn.started"}'; wait`)
		runRealCLIWatched(t, context.Background(), cmd, time.Minute, true)
		t.Fatal("stalled process unexpectedly completed")
	}
	start := time.Unix(1, 0)
	j := newStallJudge(45 * time.Second)
	if j.observe(start, "same", 0, true) || j.observe(start.Add(20*time.Second), "same", 0, true) ||
		j.observe(start.Add(44*time.Second), "same", 2000, true) || !j.observe(start.Add(45*time.Second), "same", 2000, true) {
		t.Fatal("stall verdict did not match the 45-second window")
	}
	v := j.verdict(start.Add(45*time.Second), "事件流", "turn.started", "\n\n", 2000)
	if len(v.report()) > 8192 || !strings.Contains(v.report(), "turn.started") || !strings.Contains(v.report(), "2000") || !strings.Contains(v.report(), `\n\n`) {
		t.Fatal("stall report lost diagnostic output")
	}
	if j.observe(start.Add(46*time.Second), "same", 2000, false) || j.observe(start.Add(47*time.Second), "same", 2000, true) ||
		!j.observe(start.Add(92*time.Second), "same", 2000, true) || !strings.Contains(j.verdict(start.Add(92*time.Second), "事件流", "", "", 2000).report(), "静默") {
		t.Fatal("idle interval did not reset the window")
	}
	if screenSignature("work 12 ⠋") != screenSignature("work 13 ⠙") || eventSignature(`{"x": "\n"}`) != eventSignature(`{"x": ""}`) {
		t.Fatal("spinner, timer or blank event counted as progress")
	}
	heartbeat := newStallJudge(45 * time.Second)
	idle, moving := newStallJudge(45*time.Second), newStallJudge(45*time.Second)
	for i := 0; i <= 5; i++ {
		p := wire.RemoteAgentProgress{Code: "working", At: int64(i * 15)}
		if heartbeat.observe(start.Add(time.Duration(i)*15*time.Second), progressSignature(p), int64(i), true) != (i >= 3) ||
			idle.observe(start.Add(time.Duration(i)*10*time.Second), "same", 0, false) ||
			moving.observe(start.Add(time.Duration(i)*10*time.Second), strconv.Itoa(i), int64(i), true) {
			t.Fatal("unchanged heartbeat must stall after 45 seconds")
		}
	}
	if runtime.GOOS != "windows" {
		bin, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		pidFile := filepath.Join(t.TempDir(), "pid")
		cmd := exec.Command(bin, "-test.run=^TestCLIStallJudgeFailsWithinAMinute$")
		cmd.Env = append(os.Environ(), "KITE_STALL_FIXTURE=1", "KITE_REAL_CLI_STALL_SECONDS=15", "KITE_STALL_PID="+pidFile)
		begin := time.Now()
		output, err := cmd.CombinedOutput()
		if elapsed := time.Since(begin); err == nil || elapsed < 15*time.Second || elapsed > 20*time.Second || !strings.Contains(string(output), "turn.started") {
			t.Fatalf("stalled process was not stopped in time: elapsed=%v err=%v output=%s", elapsed, err, output)
		}
		if pid, err := os.ReadFile(pidFile); err != nil || exec.Command("kill", "-0", strings.TrimSpace(string(pid))).Run() == nil {
			t.Fatalf("stalled process group was not reaped: %v", err)
		}
	}
}

func TestClaudeFooterShellCount(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
	}{
		{"busy-1shell-screen.json", 1}, {"idle-after-turn-2shells-screen.json", 2}, {"busy-noshell-after-bg-done-screen.json", 0},
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", "claude_shells", tc.name))
		if err != nil {
			t.Fatal(err)
		}
		var sample struct {
			Text string `json:"text"`
		}
		if err = json.Unmarshal(raw, &sample); err != nil {
			t.Fatal(err)
		}
		lines := splitVisibleLines([]byte(sample.Text))
		if n, ok := claudeFooterShells(lines); !ok || n != tc.n {
			t.Fatalf("%s: n=%d ok=%v", tc.name, n, ok)
		}
		if tc.n == 0 {
			if _, ok := claudeFooterShells(lines[:len(lines)-3]); ok {
				t.Fatal("missing footer must not report zero")
			}
		}
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "claude_shells", "turn-done-with-background-frames.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recorded []struct {
		Frame wire.Frame `json:"frame"`
	}
	if json.Unmarshal(raw, &recorded) != nil {
		t.Fatal("recorded turn frames")
	}
	found := false
	for _, entry := range recorded {
		if entry.Frame.Type == wire.TypeTurnDone {
			var done wire.TurnDone
			if entry.Frame.Decode(&done) != nil || liveShellCount(done.Background) != 2 {
				t.Fatalf("recorded background: %+v", done.Background)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("recorded sample has no turn.done")
	}

}
