package daemon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// 提问卡作答驱动的共用测试台：假终端、记录写入的后端、带一道原生提问的会话。

// codexAsyncTurnEnded 只是会话台起步时终端里的画面（codex 提问早已不读屏，这里不靠它判定任何事）。
// 回合已经结束：排队提示随之消失（真机：此时 Shift+← 没有任何反应），只剩正文里的题。
const codexAsyncTurnEnded = `? Which color?

  • Red
  • Green
  • Blue






• Waiting for your choice.

  Worked for 4s • 1:20 AM


› Ask Codex to do anything

  GPT-6.1 Terra low · ~/ws
  ? for shortcuts                                                                                                  ⚠ 1 warning · f2 to view`

// scriptedAskTerm 按键 → 下一屏；没登记的键不改屏。记下真正写出去的键。
// delayOn 指定的那一次按键先让旧屏多停留 delayReads 次读取，模拟终端延迟重绘。
type scriptedAskTerm struct {
	screen, delayOn, pending string
	blankWhileDelayed        bool // 延迟期间先画空屏（清屏后才重绘）
	next                     map[string]string
	pressed                  []string
	delayReads, delayLeft    int
}

func (s *scriptedAskTerm) read() string {
	if s.pending != "" {
		if s.delayLeft > 0 {
			s.delayLeft--
		} else {
			s.screen, s.pending = s.pending, ""
		}
	}
	return s.screen
}

func (s *scriptedAskTerm) press(keys []byte, _ bool, guard func(string) bool) error {
	if guard != nil && !guard(s.screen) {
		return &askStop{Reason: wire.MenuReasonChanged, Detail: "guard"}
	}
	s.pressed = append(s.pressed, string(keys))
	key := s.screen + "\x00" + string(keys)
	if n, ok := s.next[key]; ok {
		if key == s.delayOn && s.delayReads > 0 {
			s.pending, s.delayLeft = n, s.delayReads
			if s.blankWhileDelayed {
				s.screen = "\n"
			}
		} else {
			s.screen = n
		}
	}
	return nil
}

func (s *scriptedAskTerm) waitFor(_ time.Duration, pred func(string) bool) (string, bool) {
	for i := 0; i <= s.delayReads+2; i++ {
		if screen := s.read(); pred(screen) {
			return screen, true
		} else if s.pending == "" {
			return screen, false
		}
	}
	return s.screen, pred(s.screen)
}

func colorQuestion() []wire.ConvQuestion {
	return []wire.ConvQuestion{{Text: "Which color?", Options: []wire.ConvQuestionOption{{Index: 0, Label: "Red"}, {Index: 1, Label: "Green"}, {Index: 2, Label: "Blue"}}}}
}

type drivingBackend struct {
	promptWriteRecorder
	once    sync.Once
	first   chan struct{}
	onWrite func([]byte)
}

func (b *drivingBackend) Write(p []byte) (int, error) {
	n, err := b.promptWriteRecorder.Write(p)
	b.once.Do(func() { close(b.first) })
	if b.onWrite != nil {
		b.onWrite(p)
	}
	return n, err
}

func drivingRig(t *testing.T, screen string, fixture ...wire.ConvQuestion) (*ProcSupervisor, *ptySession, *drivingBackend, <-chan wire.ConvAnswerResult) {
	t.Helper()
	results := make(chan wire.ConvAnswerResult, 8)
	sup := NewProcSupervisor(context.Background(), &Config{}, func(f wire.Frame) {
		if f.Type == wire.TypeConvAnswerResult {
			var r wire.ConvAnswerResult
			_ = f.Decode(&r)
			results <- r
		}
	}, nil, zap.NewNop())
	b := &drivingBackend{first: make(chan struct{})}
	ps := newPTYSession(sup, "s-driving", ttySpecFor("codex"), "", b, 160, 45)
	t.Cleanup(func() { closeFixtureEmulator(ps) })
	ps.convVendor = "codex"
	ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: convproj.VendorCodex, Version: "test", Epoch: "driving-e"})
	qs := colorQuestion()
	if len(fixture) > 0 {
		qs = fixture
	}
	var nativeQuestions []map[string]any
	for _, q := range qs {
		var labels []string
		for _, o := range q.Options {
			labels = append(labels, o.Label)
		}
		nativeQuestions = append(nativeQuestions, map[string]any{"title": q.Text, "options": labels})
	}
	args, _ := json.Marshal(map[string]any{"questions": nativeQuestions})
	at := time.Now().UTC()
	payloads := []struct {
		kind    string
		payload any
	}{
		{"event_msg", map[string]any{"type": "task_started", "turn_id": "turn1"}},
		{"response_item", map[string]any{"type": "function_call", "name": "request_user_input_async", "call_id": "driving-call", "arguments": string(args)}},
	}
	var off int64
	for i, r := range payloads {
		raw, _ := json.Marshal(map[string]any{"type": r.kind, "ordinal": i + 1, "timestamp": at.Add(time.Duration(i) * time.Millisecond).Format(time.RFC3339Nano), "payload": r.payload})
		end := off + int64(len(raw)) + 1
		ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: raw, Off: off, End: end}}, at.UnixMilli()+10)
		off = end
	}
	item, ok := ps.convProj.QuestionItem("q:driving-call")
	if !ok || !item.WaitQueued {
		t.Fatalf("native question fixture: %+v %v", item, ok)
	}
	ps.ask = &askCard{menuID: item.MenuID}
	ps.emuMu.Lock()
	_, _ = ps.emu.Write([]byte(strings.ReplaceAll(screen, "\n", "\r\n")))
	ps.emuMu.Unlock()
	sup.mu.Lock()
	sup.sessions[ps.sessionID] = ps
	sup.sessMeta[ps.sessionID] = sessionMeta{agent: "codex", vendor: "codex"}
	sup.mu.Unlock()
	return sup, ps, b, results
}

func TestClaudeDismissDoesNotReenterInputEpoch(t *testing.T) {
	if os.Getenv("KITE_TEST_DISMISS_CHILD") != "1" {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, self, "-test.run=^TestClaudeDismissDoesNotReenterInputEpoch$", "-test.timeout=12s")
		cmd.Env = envWith(os.Environ(), map[string]string{"KITE_TEST_DISMISS_CHILD": "1"})
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			t.Fatal("Claude dismissal reentered the input epoch and blocked before its first key")
		}
		if err != nil {
			t.Fatalf("dismissal child failed: %v\n%s", err, out)
		}
		return
	}
	sup, ps, backend := claudeDismissRig(t)
	// A stationary fake panel makes the driver stop after its normal observation
	// budget. It must first write a key and release the per-key input epoch.
	_ = dismissClaudeQuestion(ps)
	backend.mu.Lock()
	writes := len(backend.writes)
	backend.mu.Unlock()
	if writes == 0 {
		t.Fatal("dismissal never reached its first native key")
	}
	sup.mu.Lock()
	latch := sup.tuiOutcomeLatchLocked(ps.sessionID)
	sup.mu.Unlock()
	if !latch.mu.TryLock() {
		t.Fatal("dismissal retained the input epoch")
	}
	latch.mu.Unlock()
}

func TestUserKeysPreemptClaudeDismissWithoutInterleaving(t *testing.T) {
	sup, ps, backend := claudeDismissRig(t)
	done := make(chan error, 1)
	go func() {
		ps.deliveryMu.Lock()
		err := dismissClaudeQuestion(ps)
		ps.deliveryMu.Unlock()
		done <- err
	}()
	select {
	case <-backend.first:
	case <-time.After(time.Second):
		t.Fatal("Claude dismissal did not reach its first complete key")
	}
	userDone := make(chan struct{})
	go func() {
		sup.WriteTermInput(wire.TermInput{SessionID: ps.sessionID}, []byte("user-key"))
		close(userDone)
	}()
	select {
	case <-userDone:
	case <-time.After(time.Second):
		t.Fatal("Claude dismissal blocked user terminal input")
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), wire.ConvReasonStopped) {
			t.Fatalf("preempted dismissal did not report stopped: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("preempted Claude dismissal retained its driver")
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.writes) != 2 || backend.writes[0].data != string(askKeyDown) || backend.writes[1].data != "user-key" {
		t.Fatalf("native and user keys interleaved or were truncated: %+v", backend.writes)
	}
}

func claudeDismissRig(t *testing.T) (*ProcSupervisor, *ptySession, *drivingBackend) {
	t.Helper()
	panel := "Conversation\n────────────────────────────────\n ☐ Color\n\nWhich color?\n\n❯ 1. Red\n     First color\n  2. Green\n     Second color\n  3. Type something.\n────────────────────────────────\n  4. Chat about this\n\nEnter to select · ↑/↓ to navigate · Esc to cancel\n"
	sup, ps, backend, _ := drivingRig(t, panel)
	ps.tty = ttySpecFor("claude-code")
	ps.convVendor = convproj.VendorClaude
	ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: convproj.VendorClaude, Version: "test", Epoch: "dismiss-e"})
	raw := []byte(`{"type":"assistant","uuid":"dismiss-message","timestamp":"2026-11-05T13:00:00Z","message":{"content":[{"type":"tool_use","id":"dismiss-call","name":"AskUserQuestion","input":{"questions":[{"header":"Color","question":"Which color?","options":[{"label":"Red","description":"First color"},{"label":"Green","description":"Second color"}]}]}}]}}`)
	ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: raw, Off: 0, End: int64(len(raw) + 1)}}, time.Now().UnixMilli())
	item, ok := ps.convProj.QuestionItem("q:dismiss-call")
	if !ok {
		t.Fatal("Claude native question fixture missing")
	}
	ps.ask = &askCard{menuID: item.MenuID, proven: true}
	sup.mu.Lock()
	sup.sessMeta[ps.sessionID] = sessionMeta{agent: "claude-code", vendor: convproj.VendorClaude}
	sup.mu.Unlock()
	return sup, ps, backend
}
