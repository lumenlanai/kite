//go:build !windows

package daemon

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// runAnywayTerminal 记下写进终端的键；onKeys 是智能体收到键之后的重画。
type runAnywayTerminal struct {
	fakeSizeBackend
	mu     sync.Mutex
	keys   []string
	onKeys func()
	err    error
}

func (b *runAnywayTerminal) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.keys = append(b.keys, string(p))
	if b.onKeys != nil {
		go b.onKeys()
	}
	return len(p), b.err
}

func (b *runAnywayTerminal) written() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.keys)
}

// 2.1.358 实拍（标识换成等长中性值）：自动档拦下一轮的最后一条命令，轮次结束后输入框上方问要不要照样运行。
func TestClaudeRunAnywayCard(t *testing.T) {
	const sid, vendor = "s-run-anyway", "claude-code"
	const command = `cd /home/dev/worktree/sample-project-folder; export TMPDIR=$PWD/tmp; date -u +%FT%TZ > tmp/since; tools/ce up keys/example_ed25519.pub m-00000000000000000000 5 --go; echo "rc=$?"; cat tmp/since; tools/ce status; curl -fsS --max-time 10 https://ip.sample.org; echo`
	read := func(name string) string {
		raw, err := os.ReadFile("testdata/claude_run_anyway/" + name + ".txt")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimRight(string(raw), "\n")
	}
	prompt := read("prompt-176")
	top, bottom := strings.Index(prompt, "╭ Run anyway?"), strings.Index(prompt, "────")
	if top < 0 || bottom < top {
		t.Fatal("fixture lost its prompt")
	}
	gone := prompt[:top] + prompt[bottom:]

	type rig struct {
		term   *runAnywayTerminal
		ps     *ptySession
		draw   func(string) // 只换屏，不通知
		paint  func(string) // 经输出入口换屏
		feed   func(string)
		record func() // 一轮以 result 收尾的记录，从头喂一遍
		result string
		card   func() *wire.ConvItem
		click  func(menuID string) wire.TermMenuResult
	}
	open := func(t *testing.T, command string) *rig {
		t.Helper()
		t.Setenv("KITE_DAEMON_CONF_FILE", t.TempDir()+"/daemon.json")
		r := &rig{term: &runAnywayTerminal{}, result: "Permission for this action was denied by the Claude Code auto mode classifier. Reason: [Undermining Oversight]."}
		results := make(chan wire.TermMenuResult, 8)
		sup := NewProcSupervisor(t.Context(), &Config{}, func(f wire.Frame) {
			var got wire.TermMenuResult
			if f.Type == wire.TypeTermMenuResult && f.Decode(&got) == nil {
				results <- got
			}
		}, nil, zap.NewNop())
		emu := drainedEmu(t, 176, 40)
		r.ps = &ptySession{sessionID: sid, sup: sup, emu: emu, be: r.term, modes: newTermModeTracker()}
		r.ps.configureConv(vendor)
		r.ps.tty = ttySpecFor(vendor)
		sup.sessions[sid], sup.sessMeta[sid] = r.ps, sessionMeta{vendor: vendor}
		if err := sup.bindArbiterRun(sid, vendor, "run-anyway", ""); err != nil {
			t.Fatal(err)
		}
		bytesOf := func(screen string) []byte {
			return []byte("\x1b[2J\x1b[H" + strings.ReplaceAll(screen, "\n", "\r\n"))
		}
		r.draw = func(screen string) {
			r.ps.emuMu.Lock()
			defer r.ps.emuMu.Unlock()
			_, _ = emu.Write(bytesOf(screen))
		}
		r.paint = func(screen string) {
			filter := newSecretOutputFilter(sid, 0)
			r.ps.emitOutput(filter.Filter(bytesOf(screen), sid).Join(filter.Flush(sid)))
		}
		r.feed = func(record string) {
			line := []byte(fmt.Sprintf(record, time.Now().UTC().Format(time.RFC3339Nano)))
			r.ps.queueConvLine(nativeLine{Data: line, Start: 0, End: int64(len(line)) + 1})
			r.ps.flushConvLines(true)
		}
		r.card = func() *wire.ConvItem {
			return waitingOf(r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: sid}).Items)
		}
		r.click = func(menuID string) wire.TermMenuResult {
			t.Helper()
			sup.SelectTermMenu(wire.TermMenuSelect{SessionID: sid, MenuID: menuID, RequestID: "click"})
			select {
			case got := <-results:
				return got
			case <-time.After(time.Second):
				t.Fatal("the click got no answer")
				return wire.TermMenuResult{}
			}
		}
		r.record = func() {
			input, _ := json.Marshal(map[string]string{"command": command})
			result, _ := json.Marshal(r.result)
			r.feed(`{"type":"user","uuid":"u1","timestamp":%q,"message":{"role":"user","content":"开始"}}`)
			r.feed(`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":%q,"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":` + strings.ReplaceAll(string(input), "%", "%%") + `}],"stop_reason":"tool_use"}}`)
			r.feed(`{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","is_error":true,"content":` + string(result) + `}]}}`)
			r.feed(`{"type":"assistant","uuid":"a2","parentUuid":"r1","timestamp":%q,"message":{"role":"assistant","content":[{"type":"text","text":"示例机器还没启动。"}],"stop_reason":"end_turn"}}`)
			r.feed(`{"type":"system","subtype":"turn_duration","uuid":"d1","parentUuid":"a2","timestamp":%q,"durationMs":1000}`)
		}
		r.record()
		return r
	}
	opened := func(t *testing.T, r *rig) string {
		t.Helper()
		r.paint(prompt)
		card := r.card()
		if card == nil || card.State != wire.ConvWaitOpen || card.WaitKind != wire.ConvWaitApproval || !card.WaitQueued || card.Detail != command || len(card.Options) != 1 || !strings.HasPrefix(card.MenuID, wire.ConvPermissionMenuPrefix) {
			t.Fatalf("card: %+v", card)
		}
		if blocked := inputBlockers(r.ps); len(blocked) != 0 {
			t.Fatalf("messages are held back: %v", blocked)
		}
		return card.MenuID
	}

	t.Run("one click runs it once", func(t *testing.T) {
		r := open(t, command)
		id := opened(t, r)
		r.paint(prompt) // 重画不换卡
		if again := r.card(); again == nil || again.MenuID != id {
			t.Fatalf("a repaint replaced the card: %+v", again)
		}
		r.term.onKeys = func() { r.paint(gone) }
		if got := r.click(id); got.Result != wire.TermMenuApplied {
			t.Fatalf("click: %+v", got)
		}
		// 点选写完键就回，卡随后面的重画收成「已回答」。
		deadline := time.Now().Add(2 * time.Second)
		for card := r.card(); card == nil || card.State != wire.ConvWaitAnswered; card = r.card() {
			if time.Now().After(deadline) {
				t.Fatalf("card after the click: %+v", card)
			}
			time.Sleep(5 * time.Millisecond)
		}
		if got := r.click(id); got.Result != wire.TermMenuFailed || got.Reason != wire.MenuReasonChanged {
			t.Fatalf("second click: %+v", got)
		}
		if keys := r.term.written(); !slices.Equal(keys, []string{"\x18o"}) {
			t.Fatalf("keys: %q", keys)
		}
	})
	for name, pass := range map[string]func(*rig){
		"prompt already gone": func(r *rig) { r.draw(gone) },
		"input box gone too":  func(r *rig) { r.draw("") },
		"asks about another command": func(r *rig) {
			r.draw(strings.ReplaceAll(prompt, "example_ed25519", "another_ed25519"))
		},
		"a new message started a turn": func(r *rig) {
			r.feed(`{"type":"user","uuid":"u2","parentUuid":"d1","timestamp":%q,"message":{"role":"user","content":"先不用了"}}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := open(t, command)
			id := opened(t, r)
			pass(r)
			if got := r.click(id); got.Result != wire.TermMenuFailed || got.Reason != wire.MenuReasonChanged {
				t.Fatalf("click: %+v", got)
			}
			if card := r.card(); card != nil {
				t.Fatalf("card stayed: %+v", card)
			}
			if keys := r.term.written(); len(keys) != 0 {
				t.Fatalf("keys: %q", keys)
			}
		})
	}
	for name, writeErr := range map[string]error{"the prompt stays": nil, "the write fails halfway": io.ErrShortWrite} {
		t.Run(name, func(t *testing.T) {
			r := open(t, command)
			id := opened(t, r)
			r.term.err = writeErr
			if got := r.click(id); got.Result != wire.TermMenuApplied {
				t.Fatalf("click: %+v", got)
			}
			r.paint(prompt)
			if got := r.click(id); got.Result != wire.TermMenuFailed || got.Reason != "answer_taken" {
				t.Fatalf("second click: %+v", got)
			}
			r.ps.convRebuild()
			r.record()
			r.ps.convReplayDone()
			r.paint(prompt)
			if card := r.card(); card != nil {
				t.Fatalf("a rebuild offered it again: %+v", card)
			}
			if got := r.click(id); got.Result != wire.TermMenuFailed {
				t.Fatalf("click after the rebuild: %+v", got)
			}
			if keys := r.term.written(); !slices.Equal(keys, []string{"\x18o"}) {
				t.Fatalf("keys: %q", keys)
			}
		})
	}
	t.Run("a rebuild reopens an unanswered card", func(t *testing.T) {
		r := open(t, command)
		id := opened(t, r)
		r.ps.convRebuild()
		r.record()
		r.ps.convReplayDone()
		if again := opened(t, r); again == id {
			t.Fatal("the old number came back")
		}
	})
	t.Run("unsent text in the input box", func(t *testing.T) {
		r := open(t, command)
		id := opened(t, r)
		r.paint(strings.Replace(prompt, "❯ ", "❯ 等一下先别跑", 1))
		if got := r.click(id); got.Result != wire.TermMenuFailed || got.Reason != "input_draft" {
			t.Fatalf("click: %+v", got)
		}
		if card := r.card(); card == nil || card.State != wire.ConvWaitOpen || card.MenuID != id {
			t.Fatalf("card: %+v", card)
		}
		if keys := r.term.written(); len(keys) != 0 {
			t.Fatalf("keys: %q", keys)
		}
	})
	t.Run("the command ran and failed", func(t *testing.T) {
		r := open(t, command)
		r.result = "Exit code 1\nno such instance"
		r.ps.convRebuild()
		r.record()
		r.ps.convReplayDone()
		r.paint(prompt)
		if card := r.card(); card != nil {
			t.Fatalf("card: %+v", card)
		}
	})
	cutShort := strings.Replace(prompt, " \"rc=$?\"; cat tmp/since; tools/ce status; curl -fsS --max-time 10 https://ip.sample.org; echo\n╰", " …\n╰", 1)
	if cutShort == prompt {
		t.Fatal("the command was not cut short on screen")
	}
	for _, tc := range []struct{ name, command, screen string }{
		{"blocked without a prompt", "echo kite-probe-1 >> ran.txt; echo done", read("blocked-no-prompt-162")},
		{"prompt for another command", "echo one", prompt},
		{"prompt quoted in the reply", command, strings.Replace(prompt, "────", "✻ Baked for 1s\n\n────", 1)},
		{"command cut short on screen", command, cutShort},
		{"no single-run choice", command, strings.Replace(prompt, "ctrl+x o once · ", "", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := open(t, tc.command)
			r.paint(tc.screen)
			if card := r.card(); card != nil {
				t.Fatalf("card: %+v", card)
			}
		})
	}
}
