package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// claudeQueueBackend 模拟 Claude Code 2.1.318 忙时的输入框与排队（形态同 testdata/claude-2.1.318-send-now.txt）：
// 回车把输入框里的话排进队、记录里写一行 enqueue；排队非空、输入框空着时提示「Press up to edit queued messages」；
// ↑ 把排队整体弹回输入框（以换行相连）、每句记一行 popAll；退格一次删一个字。
type claudeQueueBackend struct {
	promptWriteRecorder
	mu      sync.Mutex
	ps      *ptySession
	box     string
	queue   []string
	ups     int
	records []string // 要喂给记录投影的行（解锁后再喂，与真实的文件跟随一样是异步到达）
}

func (b *claudeQueueBackend) render() {
	var screen strings.Builder
	screen.WriteString("● Working on the current long turn\n\n")
	for i, q := range b.queue {
		screen.WriteString("❯ " + q + "\n")
		if i == len(b.queue)-1 {
			screen.WriteString("  ctrl+x ctrl+s to send now\n")
		}
		screen.WriteString("\n")
	}
	screen.WriteString(strings.Repeat("─", 90) + "\n")
	if b.box == "" && len(b.queue) > 0 {
		screen.WriteString("❯ \x1b[2mPress up to edit queued messages\x1b[0m\n")
	} else {
		screen.WriteString("❯ " + b.box + "\n")
	}
	screen.WriteString(strings.Repeat("─", 90) + "\n  ⏵⏵ auto mode on (shift+tab to cycle)")
	b.ps.emuMu.Lock()
	_, _ = b.ps.emu.Write([]byte("\x1b[?1049h\x1b[2J\x1b[3J\x1b[H\x1b[?2004h" + strings.ReplaceAll(screen.String(), "\n", "\r\n")))
	b.ps.emuMu.Unlock()
	select {
	case b.ps.outputTick <- struct{}{}:
	default:
	}
}

func queueRecord(op, content string) string {
	line, _ := json.Marshal(map[string]any{"type": "queue-operation", "operation": op, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "content": content})
	return string(line)
}

func (b *claudeQueueBackend) Write(data []byte) (int, error) {
	b.mu.Lock()
	_, _ = b.promptWriteRecorder.Write(data)
	s := string(data)
	switch {
	case s == "\r":
		if b.box != "" {
			b.queue = append(b.queue, b.box)
			b.records = append(b.records, queueRecord("enqueue", b.box))
			b.box = ""
		}
	case s == stopWithdrawKey:
		b.ups++
		if len(b.queue) > 0 && b.box == "" {
			for _, q := range b.queue {
				b.records = append(b.records, queueRecord("popAll", q))
			}
			b.box = strings.Join(b.queue, "\n")
			b.queue = nil
		}
	case strings.Trim(s, "\x7f") == "":
		r := []rune(b.box)
		b.box = string(r[:max(0, len(r)-utf8.RuneCountInString(s))])
	default:
		b.box += strings.TrimSuffix(strings.TrimPrefix(s, bracketedPasteStart), bracketedPasteEnd)
	}
	b.render()
	recs := b.records
	b.records = nil
	b.mu.Unlock()
	for _, r := range recs {
		b.ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: []byte(r)}}, time.Now().UnixMilli())
	}
	return len(data), nil
}

func (b *claudeQueueBackend) state() (box string, queue []string, ups int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.box, append([]string(nil), b.queue...), b.ups
}

type queueWithdrawFixture struct {
	sup    *ProcSupervisor
	ps     *ptySession
	be     *claudeQueueBackend
	mu     sync.Mutex
	frames []wire.Frame
}

func newQueueWithdrawFixture(t *testing.T) *queueWithdrawFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	f := &queueWithdrawFixture{}
	f.sup = NewProcSupervisor(ctx, &Config{}, func(fr wire.Frame) { f.mu.Lock(); f.frames = append(f.frames, fr); f.mu.Unlock() }, nil, zap.NewNop())
	f.sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
	f.be = &claudeQueueBackend{}
	f.ps = newPTYSession(f.sup, "s-claude-queue", ttySpecFor("claude-code"), "", f.be, 150, 35)
	f.be.ps = f.ps
	// 生产装配：记录投影、配对、配对回报全按会话创建时那一套接上。
	f.ps.configureConv("claude-code", "2.1.318")
	line, _ := json.Marshal(map[string]any{"type": "assistant", "uuid": "busy-assistant", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "message": map[string]any{"id": "native-busy", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Still working"}}}})
	f.ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: line, Off: 0, End: int64(len(line)) + 1}}, time.Now().UnixMilli())
	f.be.render()
	f.sup.sessions[f.ps.sessionID] = f.ps
	f.sup.sessMeta[f.ps.sessionID] = sessionMeta{agent: "claude-code", vendor: "claude-code"}
	t.Cleanup(func() {
		cancel()
		closeFixtureEmulator(f.ps)
	})
	return f
}

// send 走送达入口（立即发送）把一句话写进忙着的 Claude：它进了 Claude 自己的排队。
func (f *queueWithdrawFixture) send(t *testing.T, id, text string) {
	t.Helper()
	res := f.sup.deliverOnce(wire.TermDeliver{SessionID: f.ps.sessionID, DeliveryID: id, Text: text, Generation: "busy-generation", Source: "web", WhenBusy: "interject", NativeQueue: true})
	if res.Outcome != wire.DeliverWritten || res.Reason != "native_queued" {
		t.Fatalf("%s 应进 Claude 自己的排队：%+v screen=%q", id, res, f.ps.renderEmuPlaintext())
	}
}

func (f *queueWithdrawFixture) withdrawnReceipts() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for _, fr := range f.frames {
		var res wire.TermDelivered
		if fr.Type == wire.TypeTermDelivered && fr.Decode(&res) == nil && res.Outcome == wire.DeliverFailed && res.Reason == "withdrawn" {
			out[res.DeliveryID]++
		}
	}
	return out
}

// 撤回 Claude 排队的核心路径（用户 2026-11-07 定：撤回 = 排队里的全部退回待发送）：
// 两句云鸢送的、中间夹一句终端里敲的，全在 Claude 的排队里 → 撤回 → 只按一次 ↑、输入框删净、
// 三句按原先后回报（云鸢送的带编号），那两条在本地结案为已撤回、各回执一次，不再等它们出现在记录里。
func TestQueueWithdrawReturnsWholeClaudeQueue(t *testing.T) {
	f := newQueueWithdrawFixture(t)
	f.send(t, "d1", "先看测试")
	if _, err := f.be.Write([]byte(bracketedPasteStart + "终端里排的一句" + bracketedPasteEnd)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.be.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	f.send(t, "d2", "再看文档，最后跑一遍")
	if n := f.ps.convProj.NativeQueued(); n != 3 {
		t.Fatalf("夹具：排队里应有 3 句，got %d", n)
	}

	res := f.sup.handleQueueWithdraw(wire.TermQueueWithdraw{SessionID: f.ps.sessionID, RequestID: "r1"})

	want := []wire.TermQueueWithdrawItem{{DeliveryID: "d1", Text: "先看测试"}, {Text: "终端里排的一句"}, {DeliveryID: "d2", Text: "再看文档，最后跑一遍"}}
	if res.Outcome != wire.QueueWithdrawn || !res.InputCleared || len(res.Items) != len(want) {
		t.Fatalf("撤回结果 %+v", res)
	}
	for i := range want {
		if res.Items[i] != want[i] {
			t.Fatalf("第 %d 句 %+v，want %+v（全部 %+v）", i, res.Items[i], want[i], res.Items)
		}
	}
	box, queue, ups := f.be.state()
	if ups != 1 || box != "" || len(queue) != 0 {
		t.Fatalf("应只按一次 ↑ 并删净输入框：ups=%d box=%q queue=%v", ups, box, queue)
	}
	if got := f.withdrawnReceipts(); got["d1"] != 1 || got["d2"] != 1 || len(got) != 2 {
		t.Fatalf("两条云鸢送达各回执一次「已撤回」：%v", got)
	}
	ledger, err := loadDeliveryLedger(f.sup.deliveryDir(f.ps.sessionID))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"d1", "d2"} {
		if _, e := ledger.entry(id); e == nil || e.Outcome != wire.DeliverFailed || e.Reason != "withdrawn" {
			t.Fatalf("%s 的本地账本应结案为已撤回：%+v", id, e)
		}
		if _, pending := f.ps.convPairing.Text(id); pending {
			t.Fatalf("%s 撤回后不该再等它出现在记录里", id)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for f.ps.pairs.get("d1") != nil || f.ps.pairs.get("d2") != nil {
		if time.Now().After(deadline) {
			t.Fatal("等配对的协程撤回后没有退出")
		}
		time.Sleep(time.Millisecond)
	}
}

// 撤回不成的几种情形：排队留在原处、一个键都不按（或按了也如实报没确认），不动用户输入框里的字。
func TestQueueWithdrawLeavesQueueWhenItCannot(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		prepare      func(t *testing.T, f *queueWithdrawFixture)
		wantUps      int
	}{
		{"排队已空", wire.QueueWithdrawNothing, func(*testing.T, *queueWithdrawFixture) {}, 0},
		{"输入框里有没发出的字", wire.QueueWithdrawInputBusy, func(t *testing.T, f *queueWithdrawFixture) {
			f.send(t, "d1", "先看测试")
			_, _ = f.be.Write([]byte(bracketedPasteStart + "还没发的草稿" + bracketedPasteEnd))
		}, 0},
		{"停在提问上", wire.QueueWithdrawAsking, func(t *testing.T, f *queueWithdrawFixture) {
			f.send(t, "d1", "先看测试")
			f.ps.askOpen.Store(true)
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQueueWithdrawFixture(t)
			tc.prepare(t, f)
			_, before, _ := f.be.state()
			res := f.sup.handleQueueWithdraw(wire.TermQueueWithdraw{SessionID: f.ps.sessionID, RequestID: "r1"})
			box, queue, ups := f.be.state()
			if res.Outcome != wire.QueueWithdrawUnavailable || res.Reason != tc.reason || ups != tc.wantUps || len(res.Items) != 0 {
				t.Fatalf("result=%+v ups=%d", res, ups)
			}
			if strings.Join(queue, "|") != strings.Join(before, "|") || len(f.withdrawnReceipts()) != 0 {
				t.Fatalf("撤回没成，排队与记录都不该变：queue=%v before=%v receipts=%v", queue, before, f.withdrawnReceipts())
			}
			if tc.reason == wire.QueueWithdrawInputBusy && box != "还没发的草稿" {
				t.Fatalf("用户输入框里的字被动了：%q", box)
			}
		})
	}
}
