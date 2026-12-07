//go:build !windows

package daemon

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/wire"
)

func TestRealCLI_StagedTurnEnd_Codex(t *testing.T) {
	requireRealCLI(t)
	runRealStagedTurnEnd(t, "codex")
}

// 一轮一条：忙时存两条，第一轮结束只送队首，下一轮结束才送第二条；同一个结束信号再来不再送。
func runRealStagedTurnEnd(t *testing.T, vendor string) {
	r, sim := startStagedBusy(t, vendor)
	ev := &realEvidence{}
	defer ev.flush(t, "staged-turn-end-"+vendor)

	sim.stageBusy("q1", "只回复一个词：ONE-OK")
	sim.stageBusy("q2", "只回复一个词：TWO-OK")
	if n := len(r.results("q1")) + len(r.results("q2")); n != 0 {
		t.Fatalf("忙时存着的不得送出：%d 条结果", n)
	}

	// 第一轮（长任务）结束：只送队首。
	sim.waitTurns(wire.ConvTurnDone, 1, 120*time.Second)
	items, _, sent := sim.snapshot()
	ev.put("afterFirstDone", map[string]any{"items": items, "sent": sent})
	if strings.Join(sent, ",") != "q1" || strings.Join(items, ",") != "q2" {
		t.Fatalf("第一个结束信号只该送队首 q1：sent=%v items=%v", sent, items)
	}
	if sim.doneAtSend["q1"] < 1 {
		t.Fatalf("q1 不得在一轮结束之前送出：%v", sim.doneAtSend)
	}
	assertPairedOnce(t, r, "q1", 180*time.Second)
	if n := len(r.results("q2")); n != 0 {
		t.Fatalf("q1 这一轮还没结束，q2 不得送出：%+v", r.results("q2"))
	}

	// q1 那一轮结束：送 q2。
	sim.waitTurns(wire.ConvTurnDone, 2, 180*time.Second)
	items, _, sent = sim.snapshot()
	if strings.Join(sent, ",") != "q1,q2" || len(items) != 0 {
		t.Fatalf("第二个结束信号送 q2：sent=%v items=%v", sent, items)
	}
	assertPairedOnce(t, r, "q2", 180*time.Second)

	// 同一个结束信号重放：不再送任何东西。
	r.mu.Lock()
	var lastDone wire.ConvTurn
	for _, e := range r.turns {
		if e.State == wire.ConvTurnDone {
			lastDone = e
		}
	}
	r.mu.Unlock()
	if out := sim.apply(stagedq.Op{Kind: stagedq.OpTurnEnded, TurnKey: lastDone.TurnKey}); len(out.Sends) != 0 {
		t.Fatalf("同一个 turnKey 重放不得再送：%+v", out.Sends)
	}
	ev.put("sent", sent)
	waitRealIdle(t, r, 180*time.Second)
}

func startStagedBusy(t *testing.T, vendor string) (*realDeliveryRig, *simRelay) {
	if vendor == "codex" && os.Getenv("KITE_REAL_CLI_TEST") != "" {
		isolateAgentHome(t, vendor)
	}
	r := startRealDeliveryRig(t, vendor)
	sim := newSimRelay(t, r)
	// Codex 的输入框先于它自己的启动就绪，且 “Waiting for startup” 要晚一拍才出现：
	// 界面上持续 4 秒看不到它才算启动完，否则这时提交的消息会被吞掉。
	quietSince := time.Now()
	for end := time.Now().Add(90 * time.Second); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		if strings.Contains(r.screen(), "Waiting for startup") {
			quietSince = time.Now()
		}
		if time.Since(quietSince) >= 4*time.Second {
			break
		}
	}
	first := r.deliver("long-0", stagedLongTask, 60*time.Second)
	if first.Outcome != wire.DeliverWritten {
		t.Fatalf("起一轮长任务失败：%+v\n%s", first, r.screen())
	}
	sim.waitTurns(wire.ConvTurnRunning, 1, 90*time.Second)
	if _, mode, _ := sim.snapshot(); mode != wire.StagedModeAuto {
		t.Fatalf("真 daemon 报了一轮开始，列表应仍是自动逐条送出：%+v", sim.list)
	}
	return r, sim
}

type simRelay struct {
	t *testing.T
	r *realDeliveryRig

	mu   sync.Mutex
	list stagedq.List
	seen int
	// sent 是按先后送出的消息编号；doneAtSend 记它送出那一刻已收到几个「一轮结束」。
	sent       []string
	doneAtSend map[string]int
}

// stageBusy 在智能体忙时存一条（忙不忙由 relay 按会话阶段判，这里调用时它正在跑一轮），断言它真的被存下。
func (s *simRelay) stageBusy(id, text string) {
	s.t.Helper()
	out := s.apply(stagedq.Op{Kind: stagedq.OpStage, Message: stagedMsgOf(id, text)})
	if !out.OK {
		s.t.Fatalf("忙时应暂存 %s：ok=%v reason=%s", id, out.OK, out.Reason)
	}
}

func (s *simRelay) snapshot() (items []string, mode string, sent []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.list.Items {
		items = append(items, m.ID)
	}
	return items, s.list.Mode, append([]string(nil), s.sent...)
}

// waitTurns 一边喂边等：某种轮边界累计到 n 个。
func (s *simRelay) waitTurns(state string, n int, within time.Duration) {
	s.t.Helper()
	if realCLIWait(s.t, s.r.ps, within, 200*time.Millisecond, func() bool {
		s.pump()
		if s.countTurns(state) >= n {
			s.pump()
			return true
		}
		return false
	}) {
		return
	}
	s.r.mu.Lock()
	seen := append([]wire.ConvTurn(nil), s.r.turns...)
	s.r.mu.Unlock()
	s.t.Fatalf("等不到第 %d 个 %s（已有 %d）；收到的轮边界 %+v\n记录尾部：%s\n%s", n, state, s.countTurns(state), seen, s.r.transcriptTail(2500), s.r.screen())
}

// pump 把 daemon 新上报的轮边界逐个喂给列表，返回喂了几个。
func (s *simRelay) pump() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.r.mu.Lock()
	fresh := append([]wire.ConvTurn(nil), s.r.turns[s.seen:]...)
	s.seen = len(s.r.turns)
	s.r.mu.Unlock()
	for _, ev := range fresh {
		switch ev.State {
		case wire.ConvTurnDone:
			s.applyLocked(stagedq.Op{Kind: stagedq.OpTurnEnded, TurnKey: ev.TurnKey})
		case wire.ConvTurnInterrupted:
			s.applyLocked(stagedq.Op{Kind: stagedq.OpTurnInterrupt, TurnKey: ev.TurnKey})
		}
	}
	return len(fresh)
}

func (s *simRelay) applyLocked(op stagedq.Op) stagedq.Outcome {
	s.t.Helper()
	op.Now = time.Now().UnixMilli()
	out := stagedq.Apply(s.list, op)
	s.list = out.List
	for _, m := range out.Sends {
		res := s.r.deliver(m.ID, m.Text, 60*time.Second)
		if res.Outcome != wire.DeliverWritten && res.Outcome != wire.DeliverDelivered {
			s.t.Fatalf("送出 %s 失败：%+v\n%s", m.ID, res, s.r.screen())
		}
		s.sent = append(s.sent, m.ID)
		s.doneAtSend[m.ID] = s.countTurns(wire.ConvTurnDone)
	}
	return out
}

// apply 做一件事，并把该送的送出去（像 relay 的 stagedDo：送出的唯一入口是 daemon 的送达）。
func (s *simRelay) apply(op stagedq.Op) stagedq.Outcome {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyLocked(op)
}

func (s *simRelay) countTurns(state string) int {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	n := 0
	for _, ev := range s.r.turns {
		if ev.State == state {
			n++
		}
	}
	return n
}

func stagedMsgOf(id, text string) stagedq.Message {
	return stagedq.Message{ID: id, Text: text, At: time.Now().UnixMilli(), Owner: "userA", Source: "web"}
}

const stagedLongTask = "请用命令行执行 python3 -c \"import time; time.sleep(25)\"，执行完回复 SLEPT"

func newSimRelay(t *testing.T, r *realDeliveryRig) *simRelay {
	return &simRelay{t: t, r: r, list: stagedq.Empty(), doneAtSend: map[string]int{}}
}

func assertPairedOnce(t *testing.T, r *realDeliveryRig, id string, within time.Duration) {
	t.Helper()
	if _, ok := r.waitPaired(id, within); !ok {
		t.Fatalf("%s 没有被智能体处理：%+v\n%s", id, r.results(id), r.screen())
	}
	if n := countDeliveredPairs(r, id); n != 1 {
		t.Fatalf("%s 应恰好配对一次，实际 %d 次", id, n)
	}
}

// 验证忙时暂存消息出队。Claude Code 与 Codex 各覆盖三种情形。
//
//	TurnEnd   智能体正在做事时存两条，一轮结束只送队首一条，下一轮结束再送第二条，同一个结束信号不重复；
//	Insert    立即插话：点中的这一条马上送，其余原序留着，轮结束送的是剩下的队首；
//	AfterStop 停止之后留着的不自动送：中断→停住，之后哪怕有别的一轮自然结束也不送，恢复后才送。
//
// relay 一侧的角色由 simRelay 扮演——它调的是生产用的 internal/stagedq.Apply（不是手写副本），
// 轮边界取自真 daemon 从原生记录里读出来的 conv.turn，送出走真 daemon 的 deliverOnce。
// 会真调模型（提示词都只要一个词的回答，消耗很小）。运行：
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLI_Staged -v
//
// 模型可用 KITE_REAL_MODEL / KITE_REAL_CODEX_MODEL 覆盖；在 Linux 上用 flock 限 3G 跑。
func TestRealCLI_StagedTurnEnd_Claude(t *testing.T) {
	requireRealCLI(t)
	runRealStagedTurnEnd(t, "claude-code")
}

func TestRealCLI_StagedInsert_Codex(t *testing.T) { requireRealCLI(t); runRealStagedInsert(t, "codex") }

// 立即插话：只把点中的 q2 现在送，q1 原地等着；轮结束送的是剩下的队首 q1，且各一次。
func runRealStagedInsert(t *testing.T, vendor string) {
	r, sim := startStagedBusy(t, vendor)
	ev := &realEvidence{}
	defer ev.flush(t, "staged-insert-"+vendor)

	sim.stageBusy("q1", "只回复一个词：ONE-OK")
	sim.stageBusy("q2", "只回复一个词：TWO-OK")
	rev := sim.list.Rev
	out := sim.apply(stagedq.Op{Kind: stagedq.OpInsertNow, Rev: &rev, ID: "q2"})
	if !out.OK || len(out.Sends) != 1 || out.Sends[0].ID != "q2" {
		t.Fatalf("立即插话应只送 q2：%+v", out)
	}
	items, _, sent := sim.snapshot()
	if strings.Join(sent, ",") != "q2" || strings.Join(items, ",") != "q1" {
		t.Fatalf("插话后 q1 应原地等着：sent=%v items=%v", sent, items)
	}
	if doneAt := sim.doneAtSend["q2"]; doneAt != 0 {
		t.Fatalf("插话发生在第一轮结束之前：%d", doneAt)
	}
	assertPairedOnce(t, r, "q2", 180*time.Second)
	ev.put("insert.paired", r.results("q2"))

	// 第一个「一轮结束」到来时送的是 q1，不是 q2 第二遍。
	sim.waitTurns(wire.ConvTurnDone, 1, 180*time.Second)
	_, _, sent = sim.snapshot()
	if strings.Join(sent, ",") != "q2,q1" {
		t.Fatalf("轮结束应送剩下的队首 q1：sent=%v", sent)
	}
	assertPairedOnce(t, r, "q1", 180*time.Second)
	if n := countDeliveredPairs(r, "q2"); n != 1 {
		t.Fatalf("q2 不得被处理第二遍：%d", n)
	}
	ev.put("sent", sent)
	waitRealIdle(t, r, 240*time.Second)
}

func TestRealCLI_StagedInsert_Claude(t *testing.T) {
	requireRealCLI(t)
	runRealStagedInsert(t, "claude-code")
}

func TestRealCLI_StagedAfterStop_Codex(t *testing.T) {
	requireRealCLI(t)
	runRealStagedAfterStop(t, "codex")
}

// 停止之后不自动送：中断→停住并保留；之后别的一轮自然结束也不送；恢复后才送。
func runRealStagedAfterStop(t *testing.T, vendor string) {
	r, sim := startStagedBusy(t, vendor)
	ev := &realEvidence{}
	defer ev.flush(t, "staged-after-stop-"+vendor)

	sim.stageBusy("q1", "只回复一个词：ONE-OK")
	// 等智能体真的在执行那条命令再停：刚开始就按停，Claude 会把还没动的提示退回输入框，那一轮不留任何记录。
	time.Sleep(stopAfter())
	if err := r.ps.Stop(); err != nil {
		t.Fatalf("中断失败：%v", err)
	}
	sim.waitTurns(wire.ConvTurnInterrupted, 1, 90*time.Second)
	items, mode, sent := sim.snapshot()
	if mode != wire.StagedModeHeld || strings.Join(items, ",") != "q1" || len(sent) != 0 {
		t.Fatalf("中断后应停住并保留 q1：mode=%s items=%v sent=%v", mode, items, sent)
	}
	waitRealIdle(t, r, 120*time.Second)

	// 停住期间，用户在终端里自己又问了一句，那一轮自然结束——留着的 q1 仍然不能被送出。
	man := r.deliver("manual-1", "只回复一个词：MANUAL-OK", 60*time.Second)
	if man.Outcome != wire.DeliverWritten {
		t.Fatalf("手动发一句失败：%+v\n%s", man, r.screen())
	}
	sim.waitTurns(wire.ConvTurnDone, 1, 180*time.Second)
	items, mode, sent = sim.snapshot()
	if mode != wire.StagedModeHeld || strings.Join(items, ",") != "q1" || len(sent) != 0 || len(r.results("q1")) != 0 {
		t.Fatalf("停止后自然结束一轮也不能送：mode=%s items=%v sent=%v q1结果=%+v", mode, items, sent, r.results("q1"))
	}
	waitRealIdle(t, r, 120*time.Second)

	// 用户点恢复：此刻空着，当场送队首。
	out := sim.apply(stagedq.Op{Kind: stagedq.OpResumeAuto})
	if !out.OK || len(out.Sends) != 1 || out.Sends[0].ID != "q1" {
		t.Fatalf("恢复后空着应当场送 q1：%+v", out)
	}
	assertPairedOnce(t, r, "q1", 180*time.Second)
	ev.put("sent", sim.sent)
	waitRealIdle(t, r, 180*time.Second)
}

// stopAfter 是长任务开始后多久按停止。默认 8 秒（命令已在跑）；KITE_REAL_STOP_AFTER 可改，用来量“刚开始就停”。
func stopAfter() time.Duration {
	if v := os.Getenv("KITE_REAL_STOP_AFTER"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return 8 * time.Second
}

func TestRealCLI_StagedAfterStop_Claude(t *testing.T) {
	requireRealCLI(t)
	runRealStagedAfterStop(t, "claude-code")
}
