//go:build !windows

package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// 覆盖 Codex 官方协议的送达行为。夹具取自 Codex 0.161.0 和 0.167.0 的
// 协议帧（testdata/codex_appserver），经生产的送达入口下发。

// T1：空闲时直发——握手回 ready，带轮次标记的那一次发出唯一一个 turn/start，按发送编号配上后回 delivered。
func TestCodexIdleSendStartsOneTurn(t *testing.T) {
	for _, version := range codexReplayVersions() {
		t.Run(version, func(t *testing.T) {
			ensureCodexReplayVersion(t, version)
			r := newCodexProtoRig(t, version)
			r.srv.answerTurnStart("turn-1")
			cmd := wire.TermDeliver{DeliveryID: "dlv-idle", Text: "hello codex", Source: "web"}
			if res := r.deliver(cmd); res.Outcome != wire.DeliverReady {
				t.Fatalf("握手应回 ready：%+v", res)
			}
			cmd.Generation = "g1"
			if res := r.deliver(cmd); res.Outcome != wire.DeliverDelivered {
				t.Fatalf("空闲直发应 delivered：%+v", res)
			}
			starts := r.srv.callsOf("turn/start")
			if len(starts) != 1 || starts[0].Params["clientUserMessageId"] != "dlv-idle" || codexInputText(t, starts[0]) != "hello codex" {
				t.Fatalf("turn/start 应只有一次且带发送编号：%+v", starts)
			}
			// 同一编号重放：账本去重，不再发第二次。
			if res := r.deliver(cmd); res.Outcome != wire.DeliverDelivered {
				t.Fatalf("重放应回原结局：%+v", res)
			}
			if n := len(r.srv.callsOf("turn/start")); n != 1 {
				t.Fatalf("重放又发了一次 turn/start（共 %d 次）", n)
			}
		})
	}
}

// T2/T3/T11/T12：codex 忙（命令执行中、工具调用间隙、自动压缩上下文）时，普通发送的握手回
// waiting/waiting_turn，一个字节都不发给 codex；轮末线程变闲后同一条再握手才放行。压缩那一段按 0.167.0
// 自动压缩轮的录制顺序推（命令执行 → contextCompaction 开始 / 结束 → 回复，状态全程 active）。
func TestCodexBusyHandshakeWaitsForTurnEnd(t *testing.T) {
	var dir string
	tailWritten := make(chan error, 1)
	writerStarted, releaseWrite := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseWrite) })
	defer release()
	t.Run("cleanup drains writes", func(t *testing.T) {
		r := newCodexProtoRig(t, "0.167.0")
		dir = filepath.Dir(r.sup.state.path)
		r.busyTurn(t, "turn-busy")
		cmd := wire.TermDeliver{DeliveryID: "dlv-busy", Text: "after this turn", Source: "web"}
		for _, step := range []struct{ frame, item, what string }{
			{"item/started.commandExecution", "call_cmd", "命令执行中"},
			{"item/completed.commandExecution", "call_cmd", "命令刚结束、下一步还没开始"},
			{"item/started.contextCompaction", "cmp_1", "自动压缩上下文"},
			{"item/completed.contextCompaction", "cmp_1", "压缩完、这一轮接着跑"},
			{"item/completed.agentMessage", "", "工具调用间隙：一段回复写完了，这一轮还没结束"},
		} {
			r.srv.push(step.frame, map[string]string{"TURN": "turn-busy", "ITEM": step.item})
			r.waitState(t, step.what, func() bool { return r.cs.turnID == "turn-busy" })
			if res := r.deliver(cmd); res.Outcome != wire.DeliverWaiting || res.Reason != wire.WaitTurn {
				t.Fatalf("%s时握手应回 waiting/%s：%+v", step.what, wire.WaitTurn, res)
			}
		}
		if n := len(r.srv.callsOf("turn/start")) + len(r.srv.callsOf("thread/queue/add")) + len(r.srv.callsOf("turn/steer")); n != 0 {
			t.Fatalf("忙时不该发任何输入，实际发了 %d 次", n)
		}
		r.srv.endTurn("turn-busy", "completed")
		r.waitState(t, "轮末变闲", r.idlePred)
		if res := r.deliver(cmd); res.Outcome != wire.DeliverReady {
			t.Fatalf("轮末后握手应放行：%+v", res)
		}
		// C2：关闭时仍有一次账本写入在队列里。必须先等它退出再删 TempDir。
		r.cs.effect(func() {
			<-r.cs.done
			close(writerStarted)
			<-releaseWrite
			tailWritten <- saveDeliveryLedger(r.sup.deliveryDir(r.ps.sessionID), deliveryLedger{})
		})
		cleanupDone := make(chan struct{})
		go func() { r.cleanup(); close(cleanupDone) }()
		<-writerStarted
		select {
		case <-cleanupDone:
			// Cleanup 若提前返回，把写入留到子测试删完目录后再放行，稳定照出重建目录。
		case <-time.After(100 * time.Millisecond):
			// 只检查它在等待受控写入；实际写入退出由通道确认，不按磁盘快慢猜。
			release()
			<-cleanupDone
		}
	})
	if t.Failed() {
		return
	}
	release()
	if err := <-tailWritten; err != nil {
		t.Fatalf("C2: 收尾写入失败：%v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("C2: 测试结束后临时目录又被写回：%s (%v)", dir, err)
	}

}

// T3：relay 判闲、daemon 判忙——带轮次标记的发送撞上忙，不开新一轮，进 codex 自己的排队，
// 轮末由 codex 单独发出，只送一次。
func TestCodexGenerationSendRacingBusyQueuesNatively(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.busyTurn(t, "turn-race")
	r.srv.handle("thread/queue/add", func(q *codexReplayReq) {
		q.reply("thread/queue/add.result", map[string]string{"CLIENT": q.str("clientUserMessageId")})
	})
	res := r.deliver(wire.TermDeliver{DeliveryID: "dlv-race", Text: "raced", Source: "web", Generation: "g-race"})
	if res.Outcome != wire.DeliverWritten || res.Reason != "native_queued" {
		t.Fatalf("撞上忙应进 codex 排队：%+v", res)
	}
	if n := len(r.srv.callsOf("turn/start")); n != 0 {
		t.Fatalf("忙时不该开新一轮（turn/start %d 次）", n)
	}
	r.srv.endTurn("turn-race", "completed")
	r.srv.startTurn("turn-next", "dlv-race") // codex 轮末把排队那条单独发成下一轮
	if d := r.receipt(t, "dlv-race"); d.Outcome != wire.DeliverDelivered {
		t.Fatalf("轮末应补 delivered：%+v", d)
	}
}

// T4：立即发送并进当前一轮，只有 clientId 回执确认送达。
func TestCodexSendNowSteersCurrentTurn(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.busyTurn(t, "turn-q")
	r.srv.handle("turn/steer", func(q *codexReplayReq) {
		q.reply("turn/steer.result", map[string]string{"TURN": q.str("expectedTurnId")})
		r.srv.push("item/completed.userMessage", map[string]string{"TURN": q.str("expectedTurnId"), "CLIENT": q.str("clientUserMessageId")})
	})
	res := r.deliver(wire.TermDeliver{DeliveryID: "dlv-now", Text: "send now", Source: "web", Generation: "g-q", Join: true, NativeQueue: true, WhenBusy: "interject"})
	if res.Outcome != wire.DeliverDelivered {
		t.Fatalf("立即发送应凭 clientId 回执送达：%+v", res)
	}
	steers := r.srv.callsOf("turn/steer")
	if len(steers) != 1 || steers[0].Params["expectedTurnId"] != "turn-q" || steers[0].Params["clientUserMessageId"] != "dlv-now" || codexInputText(t, steers[0]) != "send now" {
		t.Fatalf("应只并进当前一轮一次且带编号：%+v", steers)
	}
	if len(r.srv.callsOf("thread/queue/add")) != 0 || len(r.srv.callsOf("turn/start")) != 0 {
		t.Fatal("忙时立即发送不应排队或开新一轮")
	}
}

// T9：MCP 插话两次——各自 turn/steer 进当前这一轮，各送达一次，不碰终端输入框。
func TestCodexMCPInterjectSteersEachOnce(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.busyTurn(t, "turn-steer")
	r.srv.handle("turn/steer", func(q *codexReplayReq) {
		q.reply("turn/steer.result", map[string]string{"TURN": q.str("expectedTurnId")})
		r.srv.push("item/completed.userMessage", map[string]string{"TURN": q.str("expectedTurnId"), "CLIENT": q.str("clientUserMessageId")})
	})
	for _, id := range []string{"mcp-1", "mcp-2"} {
		res := r.deliver(wire.TermDeliver{DeliveryID: id, Text: "note " + id, Source: "mcp", Generation: "g-steer", Join: true})
		if res.Outcome != wire.DeliverDelivered {
			t.Fatalf("%s 插话应 delivered：%+v", id, res)
		}
	}
	steers := r.srv.callsOf("turn/steer")
	if len(steers) != 2 || steers[0].Params["expectedTurnId"] != "turn-steer" || steers[1].Params["clientUserMessageId"] != "mcp-2" {
		t.Fatalf("应各 steer 一次：%+v", steers)
	}
	if writes := r.termWrites(); writes != "" {
		t.Fatalf("新路径不该往终端写字：%q", writes)
	}
}

// C2
func TestCodexSteerAfterTurnEndWaits(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantSteers int
	}{
		{"already_idle", 0},
		{"steer_rejected", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCodexProtoRig(t, "0.167.0")
			r.busyTurn(t, "turn-gone")
			finishTurn := func() {
				r.srv.endTurn("turn-gone", "completed")
				r.waitState(t, "轮末变闲", r.idlePred)
			}
			if tc.wantSteers == 0 {
				finishTurn()
			} else {
				r.srv.handle("turn/steer", func(q *codexReplayReq) { q.reply("turn/steer.error", nil) })
			}
			deliver := func(cmd wire.TermDeliver) wire.TermDelivered {
				t.Helper()
				r.dispatchDelivery(t, cmd)
				return waitCodexDeliveryReceipt(t, r.link.send, cmd.DeliveryID, 2*time.Second)
			}
			first := wire.TermDeliver{DeliveryID: "mcp-late", Text: "请补齐证据", Source: "mcp", WhenBusy: "interject", QueuePolicy: "wait", Generation: "g-borrowed", Join: true}
			if res := deliver(first); res.Outcome != "waiting" || res.Reason != "waiting_turn" || res.Generation != "g-borrowed" || res.Via != "appserver" {
				t.Fatalf("轮已结束应回 waiting_turn：%+v", res)
			}
			if tc.wantSteers != 0 {
				finishTurn()
			}
			first.Generation, first.Join = "", false
			if res := deliver(first); res.Outcome != "ready" || res.Generation != "" {
				t.Fatalf("同编号重新握手应回 ready：%+v", res)
			}
			next := wire.TermDeliver{DeliveryID: "mcp-next", Text: "还有一条退回", Source: "mcp", WhenBusy: "interject", QueuePolicy: "wait"}
			r.dispatchDelivery(t, next)
			r.srv.answerTurnStart("turn-after")
			first.Generation = "g-new"
			if res := deliver(first); res.Outcome != "delivered" || res.Generation != "g-new" {
				t.Fatalf("带新代际应送达：%+v", res)
			}
			if res := waitCodexDeliveryReceipt(t, r.link.send, next.DeliveryID, 2*time.Second); res.Outcome != "ready" || res.Generation != "" {
				t.Fatalf("第二条应拿到自己的 ready：%+v", res)
			}
			starts := r.srv.callsOf("turn/start")
			if len(starts) != 1 || starts[0].Params["clientUserMessageId"] != first.DeliveryID {
				t.Fatalf("turn/start 应恰好一次且带送达编号：%+v", starts)
			}
			if n := len(r.srv.callsOf("turn/steer")); n != tc.wantSteers {
				t.Fatalf("turn/steer 次数 = %d，期望 %d", n, tc.wantSteers)
			}
		})
	}
}

// T13：长文 6800 字节 + 图片——正文原样作为一段文字交给 codex（不拆、不改），图片以 localImage 送出。
func TestCodexLongTextWithImageIsOneMessage(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.srv.answerTurnStart("turn-long")
	var b strings.Builder
	for i := 0; b.Len() < 6800; i++ {
		b.WriteString("第")
		b.WriteString(strings.Repeat("长", i%7+1))
		b.WriteString("行 line with spaces\t and tab\n")
	}
	body := b.String()
	att := wire.DeliverAttachment{Path: filepath.Join(r.ps.workspace, ".kite-uploads", "shot.png"), Name: "shot.png", Mime: "image/png"}
	res := r.deliver(wire.TermDeliver{DeliveryID: "dlv-long", Text: body, Source: "web", Generation: "g-long", Attachments: []wire.DeliverAttachment{att}})
	if res.Outcome != wire.DeliverDelivered {
		t.Fatalf("长文应送达：%+v", res)
	}
	starts := r.srv.callsOf("turn/start")
	if len(starts) != 1 {
		t.Fatalf("长文应只发一次：%d", len(starts))
	}
	if got := codexInputText(t, starts[0]); got != body {
		t.Fatalf("正文被改动：len=%d want %d", len(got), len(body))
	}
	items, _ := starts[0].Params["input"].([]any)
	if len(items) != 2 {
		t.Fatalf("应是一段文字 + 一张图：%v", items)
	}
	img, _ := items[1].(map[string]any)
	if img["type"] != "localImage" || img["path"] != att.Path {
		t.Fatalf("图片应以 localImage 绝对路径送出：%v", img)
	}
}

// T6/T7：强制送达——打断当前一轮，等 codex 报停下，再把 codex 排队里的第一条（就是被强制的那条）
// 单独送成下一轮：先从排队里取走、再送，不重复；排在它后面的那条留在 codex 排队里，等这一轮结束按顺序发出。
func TestCodexForceDeliveryInterruptsThenStarts(t *testing.T) {
	var dir string
	tailWritten := make(chan error, 1)
	writerStarted, releaseWrite := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseWrite) })
	defer release()
	t.Run("cleanup drains writes", func(t *testing.T) {
		r := newCodexProtoRig(t, "0.167.0")
		dir = filepath.Dir(r.sup.state.path)
		r.busyTurn(t, "turn-force")
		r.srv.mu.Lock()
		r.srv.queue = []map[string]any{
			{"id": "sub-1", "input": []any{map[string]any{"type": "text", "text": "forced"}}, "clientUserMessageId": "dlv-force"},
			{"id": "sub-2", "input": []any{map[string]any{"type": "text", "text": "after"}}, "clientUserMessageId": "dlv-after"},
		}
		r.srv.mu.Unlock()
		r.srv.handle("thread/queue/delete", func(q *codexReplayReq) { q.reply("thread/queue/delete.result", nil) })
		r.srv.answerTurnStart("turn-forced")
		r.srv.handle("turn/interrupt", func(q *codexReplayReq) {
			q.reply("turn/interrupt.result", nil)
			r.srv.endTurn(q.str("turnId"), "interrupted")
		})
		r.sup.WriteTermInput(wire.TermInput{SessionID: r.ps.sessionID, Intent: wire.TermInputIntentForceQueued}, []byte{0x1b})
		starts := r.srv.waitCalls("turn/start", 1)
		interrupts := r.srv.callsOf("turn/interrupt")
		deletes := r.srv.callsOf("thread/queue/delete")
		if len(interrupts) != 1 || interrupts[0].Params["turnId"] != "turn-force" {
			t.Fatalf("应先打断当前一轮：%+v", interrupts)
		}
		if len(deletes) != 1 || deletes[0].Params["queuedSubmissionId"] != "sub-1" {
			t.Fatalf("应先从 codex 排队里取走那条：%+v", deletes)
		}
		if len(starts) != 1 || starts[0].Params["clientUserMessageId"] != "dlv-force" || codexInputText(t, starts[0]) != "forced" {
			t.Fatalf("强制送达那条应单独成一轮、只送一次：%+v", starts)
		}
		if writes := r.termWrites(); writes != "" {
			t.Fatalf("强制送达不该往终端写 ESC：%q", writes)
		}
		// C2：关闭时仍有一次账本写入在队列里。必须先等它退出再删 TempDir。
		r.cs.effect(func() {
			<-r.cs.done
			close(writerStarted)
			<-releaseWrite
			tailWritten <- saveDeliveryLedger(r.sup.deliveryDir(r.ps.sessionID), deliveryLedger{})
		})
		cleanupDone := make(chan struct{})
		go func() { r.cleanup(); close(cleanupDone) }()
		<-writerStarted
		select {
		case <-cleanupDone:
			// Cleanup 若提前返回，把写入留到子测试删完目录后再放行，稳定照出重建目录。
		case <-time.After(100 * time.Millisecond):
			// 只检查它在等待受控写入；实际写入退出由通道确认，不按磁盘快慢猜。
			release()
			<-cleanupDone
		}
	})
	if t.Failed() {
		return
	}
	release()
	if err := <-tailWritten; err != nil {
		t.Fatalf("C2: 收尾写入失败：%v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("C2: 测试结束后临时目录又被写回：%s (%v)", dir, err)
	}

}

// T5：立即发送时已经变闲，直接开一轮，只送一次。
func TestCodexSendNowWhenJustIdleStartsOnce(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.srv.answerTurnStart("turn-now")
	cmd := wire.TermDeliver{DeliveryID: "dlv-idle-now", Text: "now", Source: "web", Generation: "g-n", Join: true, NativeQueue: true, WhenBusy: "interject"}
	for range 2 {
		if res := r.deliver(cmd); res.Outcome != wire.DeliverDelivered {
			t.Fatalf("变闲后立即发送应直接送达：%+v", res)
		}
	}
	if starts := r.srv.callsOf("turn/start"); len(starts) != 1 || starts[0].Params["clientUserMessageId"] != cmd.DeliveryID {
		t.Fatalf("应只开一轮且带送达编号：%+v", starts)
	}
	if len(r.srv.callsOf("thread/queue/add")) != 0 || len(r.srv.callsOf("turn/steer")) != 0 {
		t.Fatal("已经空闲时不应排队或插话")
	}
}

// T8：强制送达时打断不停——等满 5 秒没看到 interrupted，就把排队里那条报成 force_not_stopped，
// 仍留在 codex 排队里，不往下送。
func TestCodexForceNotStoppedKeepsQueued(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.busyTurn(t, "turn-stuck")
	r.srv.handle("thread/queue/add", func(q *codexReplayReq) {
		q.reply("thread/queue/add.result", map[string]string{"CLIENT": q.str("clientUserMessageId")})
	})
	if res := r.deliver(wire.TermDeliver{DeliveryID: "dlv-stuck", Text: "stuck", Source: "web", Generation: "g-s"}); res.Reason != "native_queued" {
		t.Fatalf("先进 codex 排队：%+v", res)
	}
	r.srv.handle("turn/interrupt", func(q *codexReplayReq) { q.reply("turn/interrupt.result", nil) }) // 回包了，但这一轮一直不停
	// C1：先确认 worker 已走到「等待停下」，再触发截止事件。
	// 不让真实五秒定时器与回执的墙钟超时竞争；默认生产等待时间保持不变。
	waiting := make(chan struct{})
	stopCtx, expire := context.WithCancel(context.Background())
	defer expire()
	r.cs.forceStopContext = func(context.Context) (context.Context, context.CancelFunc) {
		close(waiting)
		return context.WithCancel(stopCtx)
	}
	r.sup.WriteTermInput(wire.TermInput{SessionID: r.ps.sessionID, Intent: wire.TermInputIntentForceQueued}, []byte{0x1b})
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("C1: 强制送达尚未进入等待停下阶段")
	}
	expire()
	if d := r.receipt(t, "dlv-stuck"); d.Outcome != wire.DeliverWritten || d.Reason != wire.DeliverReasonForceNotStopped {
		t.Fatalf("打断没停下应报 force_not_stopped 并留在排队里：%+v", d)
	}
	if n := len(r.srv.callsOf("thread/queue/delete")) + len(r.srv.callsOf("turn/start")); n != 0 {
		t.Fatalf("打断没停下时不该取走或送出排队里的那条：delete+start=%d", n)
	}
}

// T18：撤回 codex 排队里云鸢送的那条——发 thread/queue/delete，这条没有送出；终端里自己排的不替用户撤。
func TestCodexWithdrawNativeQueue(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.busyTurn(t, "turn-w")
	r.srv.handle("thread/queue/add", func(q *codexReplayReq) {
		q.reply("thread/queue/add.result", map[string]string{"CLIENT": q.str("clientUserMessageId")})
	})
	if res := r.deliver(wire.TermDeliver{DeliveryID: "dlv-w", Text: "take back", Source: "web", Generation: "g-w"}); res.Reason != "native_queued" {
		t.Fatalf("先进 codex 排队：%+v", res)
	}
	r.srv.mu.Lock()
	r.srv.queue = []map[string]any{
		{"id": "sub-mine", "input": []any{map[string]any{"type": "text", "text": "take back"}}, "clientUserMessageId": "dlv-w"},
		{"id": "sub-typed", "input": []any{map[string]any{"type": "text", "text": "typed in terminal"}}, "clientUserMessageId": "6f1c2b0e-9d7a-4e55-8f3a-1b2c3d4e5f60"},
	}
	r.srv.mu.Unlock()
	r.srv.handle("thread/queue/delete", func(q *codexReplayReq) { q.reply("thread/queue/delete.result", nil) })
	res := r.sup.handleQueueWithdraw(wire.TermQueueWithdraw{SessionID: r.ps.sessionID, RequestID: "w1"})
	if res.Outcome != wire.QueueWithdrawn || len(res.Withdrawn) != 1 || res.Withdrawn[0] != "dlv-w" {
		t.Fatalf("应只撤回云鸢送的那条：%+v", res)
	}
	deletes := r.srv.callsOf("thread/queue/delete")
	if len(deletes) != 1 || deletes[0].Params["queuedSubmissionId"] != "sub-mine" {
		t.Fatalf("只删自己那条：%+v", deletes)
	}
}

// T15：app-server 断开——同一个套接字上重起并续接同一条线程（thread/resume），之后照常送达，不丢不重。
func TestCodexAppServerRestartResumesThread(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.srv.dropConn()
	resumes := r.srv.waitCalls("thread/resume", 1)
	if resumes[0].Params["threadId"] != r.srv.thread {
		t.Fatalf("应续接原线程：%+v", resumes[0])
	}
	// 录制里续接时那条线程正忙（回包 status=active）：等 daemon 接回线程、按回包记成忙，再推 codex 报空闲。
	r.waitState(t, "接回线程", func() bool { return r.cs.phase == codexPhaseActive && r.cs.restarts == 0 })
	r.srv.push("status.idle", nil)
	r.waitState(t, "重起后空闲", r.idlePred)
	r.srv.answerTurnStart("turn-after-restart")
	if res := r.deliver(wire.TermDeliver{DeliveryID: "dlv-restart", Text: "after restart", Source: "web", Generation: "g-r"}); res.Outcome != wire.DeliverDelivered {
		t.Fatalf("重起后应照常送达：%+v", res)
	}
	if n := len(r.srv.callsOf("turn/start")); n != 1 {
		t.Fatalf("只送一次：%d", n)
	}
}

// T23：codex 拒收这次请求——回 failed + notSubmitted（网页据此保留原文、可再发一次），撤掉待认领登记。
func TestCodexRejectedSendIsNotSubmitted(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.srv.handle("turn/start", func(q *codexReplayReq) { q.replyError(-32602, "invalid input") })
	r.ps.convPairing = convproj.NewPairing()
	r.ps.pairer = convPairer{s: r.ps}
	res := r.deliver(wire.TermDeliver{DeliveryID: "dlv-rejected", Text: "keep me", Source: "web", Generation: "g-rej"})
	if res.Outcome != wire.DeliverFailed || !res.NotSubmitted {
		t.Fatalf("codex 拒收应回 failed + notSubmitted：%+v", res)
	}
	if n := r.ps.convPairing.Pending(); n != 0 {
		t.Fatalf("没送出去的那条不该留在待认领里：%d", n)
	}
	if !r.cs.idle() {
		t.Fatal("拒收后会话应保持空闲，下一条能直接发")
	}
}

// 连接断开、还没接回来时：回 waiting_start，一个字都不丢给已断的连接，接回来后照常发。
func TestCodexDisconnectedSendWaitsForStart(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.cs.mu.Lock()
	r.cs.spawn = func(ctx context.Context) (*codexAppServerProc, error) { return nil, context.Canceled }
	proc := r.cs.proc
	r.cs.mu.Unlock()
	proc.rpc.shutdown(errCodexAppServerClosed)
	r.waitState(t, "断开", func() bool { return r.cs.phase == codexPhaseDisconnected })
	res := r.deliver(wire.TermDeliver{DeliveryID: "dlv-lost", Text: "keep me", Source: "web", Generation: "g-lost"})
	if res.Outcome != wire.DeliverWaiting || res.Reason != wire.WaitStart {
		t.Fatalf("断开期间应回 waiting_start：%+v", res)
	}
}

// 等你确认：codex 停在命令授权上——普通发送回 waiting_answer；等待态带上协议给的命令原文。
func TestCodexApprovalWaitBlocksDelivery(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.busyTurn(t, "turn-appr")
	r.srv.push("request.commandApproval", map[string]string{"TURN": "turn-appr"})
	r.srv.push("status.waitingOnApproval", nil)
	r.waitState(t, "进入等你确认", func() bool { return r.cs.blockedTool == "approval" })
	res := r.deliver(wire.TermDeliver{DeliveryID: "dlv-appr", Text: "while waiting", Source: "web", Generation: "g-a"})
	if res.Outcome != wire.DeliverWaiting || res.Reason != wire.WaitAnswer {
		t.Fatalf("等你确认时应回 waiting_answer：%+v", res)
	}
	if n := len(r.srv.callsOf("turn/start")) + len(r.srv.callsOf("thread/queue/add")); n != 0 {
		t.Fatalf("等你确认时不该发输入：%d", n)
	}
}

// T16：这台电脑上的 codex 低于 0.161.0——起对话直接报 codex_upgrade_required 并带上版本，
// 不起 app-server、不起终端，也不退回读屏承载。
func TestCodexBelowMinVersionAsksForUpgrade(t *testing.T) {
	for v, ok := range map[string]bool{"0.160.1": false, "0.161.0": true, "0.167.0": true, "1.0.0": true} {
		if codexVersionSupportsAppServer(v) != ok {
			t.Fatalf("版本 %s 支持=%v，应为 %v", v, !ok, ok)
		}
	}
	dir := t.TempDir()
	argvLog := filepath.Join(dir, "argv.log")
	bin := filepath.Join(dir, "codex")
	script := "#!/bin/sh\necho \"$@\" >> '" + argvLog + "'\nif [ \"$1\" = \"--version\" ]; then echo 'codex-cli 0.160.1'; exit 0; fi\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	frames := make(chan wire.Frame, 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup := NewProcSupervisor(ctx, &Config{}, func(f wire.Frame) {
		select {
		case frames <- f:
		default:
		}
	}, nil, zap.NewNop())
	sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
	defer sup.CloseAll()
	ws := t.TempDir()
	err := sup.spawnPTYSession("s-old-codex", AgentSpec{Bin: bin}, sessionMeta{vendor: "codex", agent: "codex", workspace: ws, requestID: "req-old"}, false, "", 100, 30)
	if err == nil {
		t.Fatal("低版本 codex 不该起起来")
	}
	var got wire.SessionError
	for found := false; !found; {
		select {
		case f := <-frames:
			if f.Type == wire.TypeSessionError && f.Decode(&got) == nil {
				found = true
			}
		case <-time.After(5 * time.Second):
			t.Fatal("没有报会话错误")
		}
	}
	if got.Code != wire.SessionErrCodexUpgradeRequired || !strings.Contains(got.Message, "0.160.1") || got.RequestID != "req-old" {
		t.Fatalf("应报升级并带上版本：%+v", got)
	}
	raw, _ := os.ReadFile(argvLog)
	if lines := strings.Fields(strings.TrimSpace(string(raw))); len(lines) != 1 || lines[0] != "--version" {
		t.Fatalf("只该读一次版本，不该起别的进程：%q", raw)
	}
	t.Run("J5_UnknownCLIStartsAppServer", func(t *testing.T) {
		dir := t.TempDir()
		argvLog, bin := filepath.Join(dir, "argv.log"), filepath.Join(dir, "codex")
		script := "#!/bin/sh\necho \"$@\" >> '" + argvLog + "'\nif [ \"$1\" = \"--version\" ]; then exit 1; fi\nexit 0\n"
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		meta := sessionMeta{vendor: "codex", agent: "codex", workspace: ws, requestID: "req-unknown-version"}
		if err := sup.spawnPTYSession("s-unknown-codex", AgentSpec{Bin: bin}, meta, false, "", 100, 30); err == nil {
			t.Fatal("app-server 退出后起会话应失败")
		}
		found := false
		for len(frames) > 0 {
			f := <-frames
			var got wire.SessionError
			if f.Type == wire.TypeSessionError && f.Decode(&got) == nil {
				if got.Code != "pty_spawn_failed" || got.RequestID != meta.requestID {
					t.Fatalf("版本读不出时应报进程启动失败：%+v", got)
				}
				found = true
			}
		}
		raw, err := os.ReadFile(argvLog)
		if !found || err != nil || !strings.Contains(string(raw), "\napp-server ") {
			t.Fatalf("应尝试起 app-server 并报告启动失败：错误已发=%v argv=%q 读错=%v", found, raw, err)
		}
	})
	t.Run("J6_ReadHandshakeVersion", func(t *testing.T) {
		for _, version := range codexReplayVersions() {
			r := newCodexProtoRig(t, version)
			if got := r.cs.serverVersion(); got != version {
				t.Fatalf("握手版本=%q，应为 %q", got, version)
			}
			r.cleanup()
		}
	})
	t.Run("J7_OldHandshakeBlocksThreadStart", func(t *testing.T) {
		srv := newCodexReplayServer(t, "0.161.0")
		srv.mu.Lock()
		srv.frames["initialize.result"] = bytes.Replace(srv.frames["initialize.result"], []byte("/0.161.0 "), []byte("/0.160.1 "), 1)
		srv.mu.Unlock()
		cs := newCodexProtoSession(nil, "s-old-handshake", codexAppServerLaunch{Sock: srv.sock, VersionUnverified: true}, codexThreadParams{Cwd: ws}, false)
		t.Cleanup(cs.close)
		cs.spawn = func(ctx context.Context) (*codexAppServerProc, error) {
			proc := &codexAppServerProc{exited: make(chan struct{})}
			t.Cleanup(proc.kill)
			return proc, connectCodexAppServer(ctx, proc, srv.sock, cs.onNotify, cs.onRequest)
		}
		startCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, err := cs.start(startCtx, "", "ws")
		if !errors.Is(err, errCodexUpgradeRequired) || !strings.Contains(err.Error(), "0.160.1") {
			t.Fatalf("应按握手版本报升级：%v", err)
		}
		if n := len(srv.callsOf("thread/start")); n != 0 {
			t.Fatalf("握手版本过低时不应建线程，收到 %d 次 thread/start", n)
		}
	})
}

// 终端里打字开的一轮（turn/started 没有对应的云鸢送达）按协议开成原生一轮，turn/completed 收轮，结局归一为 completed；
// 云鸢自己发的那一轮不另开。
func TestCodexNativeTurnOpensFromProtocol(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	link := &RelayLink{sup: r.sup, log: zap.NewNop()}
	r.sup.SetTurnGenerationCapture(link.peekTUITurnGeneration)
	r.sup.SetCriticalEmitter(func(f wire.Frame) bool {
		select {
		case r.frames <- f:
		default:
		}
		return true
	})
	if err := r.sup.bindArbiterRun(r.ps.sessionID, "codex", "run-native", ""); err != nil {
		t.Fatal(err)
	}
	next := func(typ wire.Type) wire.Frame {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case f := <-r.frames:
				if f.Type == typ {
					return f
				}
			case <-deadline:
				t.Fatalf("没等到 %s", typ)
			}
		}
	}
	r.busyTurn(t, "turn-typed")
	var started wire.TurnStarted
	if err := next(wire.TypeTurnStarted).Decode(&started); err != nil || !strings.HasPrefix(started.Generation, "d:") {
		t.Fatalf("终端里开的一轮应开成原生一轮：%+v err=%v", started, err)
	}
	// 会话记录在投影里开轮；压缩的开始和结束来自 app-server。
	now := time.Now()
	line := fmt.Appendf(nil, `{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-typed"}}`, now.UTC().Format(time.RFC3339Nano))
	r.ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: line, End: int64(len(line) + 1)}}, now.UnixMilli())
	compactState := func() *wire.ConvCompacting {
		t.Helper()
		turn := r.ps.convProj.Snapshot(wire.ConvSnapshotRequest{}).Turn
		if turn == nil {
			t.Fatal("投影应已有一轮")
		}
		return turn.Compacting
	}
	feedTallPanel(t, r.ps, []byte("Compacting context"))
	r.ps.convMu.Lock()
	r.ps.syncQuestionLocked(nil)
	r.ps.convMu.Unlock()
	if compactState() != nil {
		t.Fatal("Codex 屏幕字样不应开启压缩")
	}

	r.ps.convWatched.Store(true)
	vars := map[string]string{"TURN": "turn-typed", "ITEM": "compact-1"}
	r.srv.push("item/started.contextCompaction", vars)
	if d := next(wire.TypeConvEvent); d.Type != wire.TypeConvEvent || compactState() == nil || compactState().Source != "record" {
		t.Fatal("item/started.contextCompaction 应标记 record 压缩")
	}
	r.srv.push("item/completed.contextCompaction", vars)
	if d := next(wire.TypeConvEvent); d.Type != wire.TypeConvEvent || compactState() != nil {
		t.Fatal("item/completed.contextCompaction 应撤除压缩")
	}
	r.srv.endTurn("turn-typed", "completed")
	var done wire.TurnDone
	if err := next(wire.TypeTurnDone).Decode(&done); err != nil || done.Generation != started.Generation || done.Code != "completed" {
		t.Fatalf("轮末应收在同一轮：%+v want %s err=%v", done, started.Generation, err)
	}
}

func TestCodexStopEndsTurnOnInterruptedCompletion(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.sup.SetTurnGenerationCapture(func(string) string { return "g-stop" })
	r.busyTurn(t, "turn-stop")
	if err := r.sup.Stop(wire.SessionStop{SessionID: r.ps.sessionID}); err != nil {
		t.Fatal(err)
	}
	if got := r.termWrites(); got != "\x1b" {
		t.Fatalf("停止应写一个 Esc，得到 %q", got)
	}
	r.srv.endTurn("turn-stop", "interrupted")
	deadline := time.After(5 * time.Second)
	for {
		select {
		case f := <-r.frames:
			if f.Type != wire.TypeTurnDone {
				continue
			}
			var done wire.TurnDone
			if err := f.Decode(&done); err != nil || done.SessionID != r.ps.sessionID || done.Code != "cancelled" || done.Message != "" {
				t.Fatalf("协议中断应收束为无摘要的 cancelled：%+v err=%v", done, err)
			}
			if !r.sup.awaitPendingTUIOutcomes(r.ps.sessionID) {
				t.Fatal("轮末上报未完成")
			}
			for len(r.frames) > 0 {
				if extra := <-r.frames; extra.Type == wire.TypeTurnDone {
					t.Fatal("一次协议中断只应上报一次轮末")
				}
			}
			return
		case <-deadline:
			t.Fatal("没有收到协议中断的轮末上报")
		}
	}
}
