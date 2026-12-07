package relay

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type unavailableTurnRepo struct{ SessionRepo }

func (r unavailableTurnRepo) SaveEvent(e StoredEvent) (bool, error) {
	if e.Type == wire.TypeTurnStarted {
		return false, errors.New("turn mark store unavailable")
	}
	return r.SessionRepo.SaveEvent(e)
}

// 忙时送达的闸口：每一格都要给出明确去向，不再静默返回。
// 回归验证：把 deliveryGateDecision 的 running 分支改回「返回零值」→ 前三行红。
func TestDeliveryGateDecisionTable(t *testing.T) {
	running := Session{ID: "s1", Running: true, Phase: wire.PhaseTurnRunning, PhaseGeneration: "gen-1"}
	ready := Session{ID: "s2", Running: true, Phase: wire.PhaseReady}
	turnFailed := Session{ID: "s3", Running: true, Phase: wire.PhaseTurnFailed}
	ended := Session{ID: "s4", Running: true, Phase: wire.PhaseEnded}
	gone := Session{ID: "s5", Running: false}
	noGeneration := Session{ID: "s6", Running: true, Phase: wire.PhaseTurnRunning}

	for _, tc := range []struct {
		name          string
		sess          Session
		whenBusy      string
		joinSupported bool
		wantKind      string
		wantReason    string
		wantGen       string
	}{
		// 忙时的普通发送受理时已进排队条；还能走到闸口的只剩竞态窗口，写进终端排队、看得见，不在服务端扣着。
		{"忙 + 排队", running, "queue", true, deliveryGateJoin, "", "gen-1"},
		{"忙 + 排队 + daemon 不支持并入", running, "queue", false, deliveryGateHold, wire.WaitTurnNoInterject, ""},
		{"忙 + 立即发送 + daemon 支持并入", running, "interject", true, deliveryGateJoin, "", "gen-1"},
		{"忙 + 立即发送 + daemon 不支持并入", running, "interject", false, deliveryGateHold, wire.WaitTurnNoInterject, ""},
		{"忙 + 立即发送 + 没有当前代际", noGeneration, "interject", true, deliveryGateHold, wire.WaitTurnNoInterject, ""},
		{"就绪", ready, "queue", false, deliveryGateNewTurn, "", ""},
		{"上一轮失败后的就绪", turnFailed, "queue", false, deliveryGateNewTurn, "", ""},
		{"已结束", ended, "queue", false, deliveryGateFail, wire.DeliverReasonSessionEnded, ""},
		{"不在跑", gone, "queue", false, deliveryGateFail, wire.DeliverReasonSessionEnded, ""},
	} {
		got := deliveryGateDecision(tc.sess, tc.whenBusy, tc.joinSupported)
		if got.Kind != tc.wantKind || got.Reason != tc.wantReason || got.Generation != tc.wantGen {
			t.Errorf("%s：得 %+v，期望 kind=%s reason=%s generation=%s", tc.name, got, tc.wantKind, tc.wantReason, tc.wantGen)
		}
	}
}

// 轮次标记落不了库时的有界重试：30 秒内先等待（原因可见），超时如实失败。
func TestMarkUnavailableExhaustedAfterWindow(t *testing.T) {
	a := newTestApp()
	s := Session{ID: "s1"}
	now := a.deliveries.timeNow()
	d := sessionDelivery{}
	d.WaitingSince = &now
	if a.markUnavailableExhausted(d, s) {
		t.Fatal("刚进入等待不应判超时")
	}
	old := now.Add(-markUnavailableRetryWindow)
	d.WaitingSince = &old
	if !a.markUnavailableExhausted(d, s) {
		t.Fatal("超过窗口应判为用尽重试")
	}
	// DK2 §C: exercise the public delivery handshake with a failing durable
	// turn mark, then advance the existing clock through its bounded retry.
	dc := seedOwnedMachine(a, "userA", "m-mark", "")
	seedTUISession(t, a, "m-mark", "s-mark", "codex")
	s, _ = a.sessions.Get("s-mark")
	a.sessions.repo = unavailableTurnRepo{a.sessions.repo}
	ctx := context.Background()
	a.deliveries.now = func() time.Time { return now }
	d, err := a.queueSessionDelivery(ctx, "userA", s.ID, "mark-retry", "keep the original message", "mcp", nil, deliveryOpts{})
	if err != nil {
		t.Fatal(err)
	}
	a.applyDeliveryResult(ctx, s, d, wire.TermDelivered{Outcome: wire.DeliverReady})
	d, err = a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
	if err != nil || d.Outcome != wire.DeliverWaiting || d.Reason != wire.DeliverReasonTurnMarkUnavailable {
		t.Fatalf("unavailable turn mark did not report bounded waiting: %+v %v", d, err)
	}
	now = now.Add(markUnavailableRetryWindow)
	a.applyDeliveryResult(ctx, s, d, wire.TermDelivered{Outcome: wire.DeliverReady})
	d, err = a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
	if err != nil || d.State != "failed" || d.Outcome != wire.DeliverFailed || d.Reason != wire.DeliverReasonTurnMarkUnavailable || d.Text != "keep the original message" {
		t.Fatalf("exhausted turn mark lost failure/body: %+v %v", d, err)
	}
	for _, f := range collectDaemonFrames(dc) {
		if f.Type == wire.TypeTermDeliver {
			var cmd wire.TermDeliver
			_ = f.Decode(&cmd)
			if cmd.Generation != "" {
				t.Fatal("unpersisted turn received message bytes")
			}
		}
	}
}

// 前一条已 written 但没配对成 delivered（A5）：等的是这一轮结束，不是笼统的等待前一条。
// 回归验证：把 deliveryWaitBehind 改回恒返回 waiting_previous → 断言红。
func TestDeliveryWaitBehindAdvancesToTurn(t *testing.T) {
	running := Session{ID: "s1", Running: true, Phase: wire.PhaseTurnRunning, PhaseGeneration: "gen-1"}
	prev := sessionDelivery{DeliveryID: "d1", Generation: "gen-1"}
	if reason, blocked := deliveryWaitBehind(running, true, sessionDelivery{DeliveryID: "d2"}, prev); reason != wire.WaitTurn || blocked != "" {
		t.Fatalf("应推进为 waiting_turn，得 %s/%s", reason, blocked)
	}
	if reason, _ := deliveryWaitBehind(running, true, sessionDelivery{DeliveryID: "d2", WhenBusy: "interject"}, prev); reason != wire.WaitTurnNoInterject {
		t.Fatalf("立即发送应报 waiting_turn_no_interject，得 %s", reason)
	}
	other := sessionDelivery{DeliveryID: "d1", Generation: "gen-0"}
	if reason, blocked := deliveryWaitBehind(running, true, sessionDelivery{DeliveryID: "d2"}, other); reason != wire.WaitPrevious || blocked != "d1" {
		t.Fatalf("不是开启本轮的那条时应等前一条，得 %s/%s", reason, blocked)
	}
}

// 斜杠命令只认已核实表里的单行首词。
// 回归验证：把 /plan 从 wire 表里删掉 → 第一条断言红。
func TestVerifiedSlashCommandOnlyKnownSingleLine(t *testing.T) {
	raw, err := os.ReadFile("../../wire/testdata/slash_command_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Text, Name, Args string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		name, args, ok := wire.ParseSlashCommand(c.Text)
		if name != c.Name || args != c.Args || ok != (c.Name != "") {
			t.Errorf("ParseSlashCommand(%q) = (%q, %q, %t), want (%q, %q)", c.Text, name, args, ok, c.Name, c.Args)
		}
	}
	if !wire.VerifiedSlashCommand("codex", "/plan") {
		t.Fatal("codex 的 /plan 是已核实命令")
	}
	if !wire.VerifiedSlashCommand("codex", "/plan now") {
		t.Fatal("带参数、首词仍是已核实命令")
	}
	if wire.VerifiedSlashCommand("codex", "/plan\nnext") {
		t.Fatal("多行不是命令")
	}
	if wire.VerifiedSlashCommand("claude-code", "/plan") {
		t.Fatal("没核实过的家不认命令")
	}
	if wire.VerifiedSlashCommand("codex", "/planning") {
		t.Fatal("首词必须完全一致")
	}
	if wire.VerifiedSlashCommand("codex", "plan") {
		t.Fatal("不以 / 开头不是命令")
	}
}
