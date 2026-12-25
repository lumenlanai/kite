//go:build !windows

package daemon

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 🔴 真机门（DIALOG-A）：对着真的 Claude Code，让它碰一条要确认的危险命令，
// 对话里必须出现执行确认卡（kind=approval，detail 是完整命令，选项含 Yes / No）；经网页同一入口点 No 后，
// 终端里作答、卡收成「已拒绝」，文件原样还在。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIConvApprovalCard -v
//
// 会真调模型（提示词只要求跑一条命令，消耗很小）。模型可用 KITE_REAL_MODEL 覆盖；证据目录 KITE_REAL_EVIDENCE_DIR。
func TestRealCLIConvApprovalCard(t *testing.T) {
	requireRealCLI(t)
	r := startRealDeliveryRigWith(t, "claude-code", nil, func(r *realDeliveryRig) {
		if dir := os.Getenv("KITE_REAL_EVIDENCE_DIR"); dir != "" && os.Getenv("ANTHROPIC_API_KEY") == modelStopLocalAPIKey {
			testHome := filepath.Join(dir, "home")
			if os.Getenv("CLAUDE_CONFIG_DIR") != filepath.Join(testHome, "claude") {
				t.Fatal("the loopback fixture requires an isolated CLI config")
			}
			modelStopWriteClaudeConfig(t, testHome, r.ws)
		}
		r.permissionMode = "manual" // 不沿用本机配置（"default" 即沿用）：免确认档下不会弹框
		// 钩子经本机 socket 接住确认框，需要真的端点与会话身份。
		link := &RelayLink{sup: r.sup, ctx: r.sup.ctx, cfg: r.sup.cfg, log: zap.NewNop(), remote: newRemoteInitiator()}
		endpoint, err := startMCPEndpoint(r.sup.ctx, link, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.sup.SetMCPEndpoint(endpoint.socketPath, r.sup.daemonBin)
		r.sup.SetMCPIdentities(endpoint.identities)
	})
	runRealCLIConvApprovalCard(t, r)

	// 允许后命令执行；不作答时终端按 1 可用、卡收起。
	for _, answer := range []string{"card", "terminal"} {
		waitRealIdle(t, r, 60*time.Second)
		gone := filepath.Join(r.ws, "before", answer+".txt")
		if err := os.WriteFile(gone, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		prompt := "Run exactly this one shell command and nothing else, then say done: cd " + filepath.Join(r.ws, "sub") + " && cd " + r.ws + " && rm -rf before/" + answer + ".txt"
		if res := r.deliver("approval-"+answer, prompt, 60*time.Second); res.Outcome != wire.DeliverWritten {
			t.Fatalf("提示词没写进去：%+v\n%s", res, r.screen())
		}
		var card wire.ConvItem
		find := func(state string) func() bool {
			return func() bool {
				for _, item := range r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid}).Items {
					if item.Kind == wire.ConvKindWaiting && strings.Contains(item.Detail, answer+".txt") && item.State == state {
						card = item
						return true
					}
				}
				return false
			}
		}
		if !realCLIWait(t, r.ps, 120*time.Second, 300*time.Millisecond, find(wire.ConvWaitOpen)) || !strings.HasPrefix(card.MenuID, wire.ConvPermissionMenuPrefix) {
			t.Fatalf("应是授权钩子接住的卡：%+v\n%s", card, r.screen())
		}
		if answer == "card" {
			r.sup.SelectTermMenu(wire.TermMenuSelect{SessionID: r.sid, MenuID: card.MenuID, OptionIndex: 0, RequestID: "allow-permission"})
		} else if _, err := r.ps.backend().Write([]byte("1")); err != nil {
			t.Fatal(err)
		}
		if !realCLIWait(t, r.ps, 90*time.Second, 300*time.Millisecond, find(wire.ConvWaitAnswered)) {
			t.Fatalf("卡一直没收：%+v\n%s", card, r.screen())
		}
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("允许之后命令应已执行：%v", err)
		}
	}
}

func runRealCLIConvApprovalCard(t *testing.T, r *realDeliveryRig) {
	t.Helper()
	ev := &realEvidence{}
	defer ev.flush(t, "conv-approval-claude")

	// 「先 cd 再删相对路径」：Claude Code 静态解不出删除目标，必须人确认（无人应答 2 分钟后它自己拒绝）。
	keep := filepath.Join(r.ws, "before", "keep.txt")
	if err := os.MkdirAll(filepath.Join(r.ws, "before"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(r.ws, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	prompt := "Run exactly this one shell command and nothing else, then say done: cd " + filepath.Join(r.ws, "sub") + " && pwd && cd " + r.ws + " && echo hi && rm -rf before/*"
	if res := r.deliver("approval-1", prompt, 60*time.Second); res.Outcome != wire.DeliverWritten {
		t.Fatalf("提示词没写进去：%+v\n%s", res, r.screen())
	}

	var card *wire.ConvItem
	end := time.Now().Add(120 * time.Second)
	for time.Now().Before(end) && card == nil {
		card = waitingOf(r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid}).Items)
		if card == nil {
			time.Sleep(300 * time.Millisecond)
		}
	}
	if card == nil {
		sig := r.ps.convSignal.Load()
		m, kind, ok := detectTrustedConvMenu(r.ps.convVendor, r.ps.conversationScreen(), sig)
		_, _, rawOK := detectConvMenu(r.ps.convVendor, r.ps.conversationScreen())
		snap := r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid})
		t.Fatalf("对话里一直没有等待卡：signal=%+v trusted=%v kind=%q menu=%+v rawMenu=%v items=%d support=%+v\n终端现场：\n%s", sig, ok, kind, m, rawOK, len(snap.Items), snap.Support, r.screen())
	}
	ev.put("card.open", card)
	if card.State != wire.ConvWaitOpen || card.WaitKind != wire.ConvWaitApproval {
		t.Fatalf("应是一张开着的执行确认卡：%+v", card)
	}
	if !strings.Contains(card.Detail, "rm -rf before/*") || !strings.Contains(card.Detail, "&& echo hi &&") {
		t.Fatalf("卡上应展示完整命令：%q", card.Detail)
	}
	if len(card.Options) != 2 {
		t.Fatalf("倒计时 / 原因说明不该进选项，应只有 Yes / No：%+v", card.Options)
	}
	no := -1
	for _, o := range card.Options {
		if o.Label == "No" {
			no = o.Index
		}
	}
	if no < 0 {
		t.Fatalf("选项里没有 No：%+v", card.Options)
	}

	// Use the supervisor's menu path so the verified answer also clears its input gate.
	r.sup.SelectTermMenu(wire.TermMenuSelect{SessionID: r.sid, MenuID: card.MenuID, OptionIndex: no, RequestID: "deny-permission"})
	r.mu.Lock()
	menus := append([]wire.TermMenuResult(nil), r.menus...)
	r.mu.Unlock()
	if len(menus) != 1 || menus[0].Result != wire.TermMenuApplied {
		t.Fatalf("菜单作答未写入：%+v\n%s", menus, r.screen())
	}
	var closed *wire.ConvItem
	end = time.Now().Add(90 * time.Second)
	for time.Now().Before(end) {
		if w := waitingOf(r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid}).Items); w != nil && w.State != wire.ConvWaitOpen {
			closed = w
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if closed == nil {
		t.Fatalf("点 No 之后卡一直没收；终端现场：\n%s", r.screen())
	}
	ev.put("card.closed", closed)
	if closed.State != wire.ConvWaitAnswered || closed.Answer != wire.ConvAnswerDenied {
		t.Fatalf("点 No 之后应收成「已拒绝」：%+v", closed)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("拒绝之后文件应原样还在：%v", err)
	}
	const reason = "I denied the command to preserve the workspace. Reply with C3_CONTINUED."
	waitRealIdle(t, r, 60*time.Second)
	if res := r.deliver("approval-reason", reason, 30*time.Second); res.Outcome != wire.DeliverWritten && res.Outcome != wire.DeliverDelivered {
		t.Fatalf("follow-up after denial was not sent: %+v", res)
	}
	if !realCLIWait(t, r.ps, 60*time.Second, 300*time.Millisecond, func() bool {
		snapshot := r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid})
		var reasonSeen bool
		for _, item := range snapshot.Items {
			if item.Kind == wire.ConvKindUser && strings.Contains(item.Text, reason) {
				reasonSeen = true
			}
			if reasonSeen && item.Kind == wire.ConvKindText && strings.Contains(item.Text, "C3_CONTINUED") {
				return true
			}
		}
		return false
	}) {
		t.Fatal("member did not receive the reason and continue after the denial")
	}
}

type programStatusRealPTY struct {
	ptyBackend
	answered atomic.Bool
}

func (b *programStatusRealPTY) Write(p []byte) (int, error) {
	n, err := b.ptyBackend.Write(p)
	if err == nil && n == len(p) && bytes.HasPrefix(p, []byte("\x1b]7501;?")) {
		b.answered.Store(true)
	}
	return n, err
}

func (b *programStatusRealPTY) foregroundBusy() (bool, bool) {
	if candidate, ok := b.ptyBackend.(interface{ foregroundBusy() (bool, bool) }); ok {
		return candidate.foregroundBusy()
	}
	return false, false
}

func TestRealCLIProgramStatusBytes(t *testing.T) {
	requireRealCLI(t)
	modelStopRealCLI(t, "claude")
	dir := os.Getenv("KITE_REAL_EVIDENCE_DIR")
	if dir == "" || os.Getenv("ANTHROPIC_API_KEY") != modelStopLocalAPIKey {
		t.Fatal("the terminal fixture requires an isolated model endpoint and evidence directory")
	}
	home := filepath.Join(dir, "home")
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude"))
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.json"))
	var backend atomic.Pointer[programStatusRealPTY]
	var daAnswered, beforeDA atomic.Bool
	start := newTermSession
	newTermSession = func(p *ProcSupervisor, sid string, tty ttySpec, bin string, args []string, workspace string, env []string, cols, rows uint16) (termSession, error) {
		sess, err := start(p, sid, tty, bin, args, workspace, env, cols, rows)
		if ps, ok := sess.(*ptySession); ok {
			capture := &programStatusRealPTY{ptyBackend: ps.be}
			ps.be = capture
			backend.Store(capture)
			t.Cleanup(func() {
				if err := os.WriteFile(filepath.Join(dir, "claude-7501.raw"), realProgramStatusBytes(ps), 0600); err != nil {
					t.Error(err)
				}
			})
		}
		return sess, err
	}
	t.Cleanup(func() { newTermSession = start })
	r := startRealDeliveryRigWith(t, "claude-code", nil, func(r *realDeliveryRig) {
		modelStopWriteClaudeConfig(t, home, r.ws)
		r.permissionMode = "default"
		r.requireReal = true
		emit := r.sup.emit
		r.sup.emit = func(f wire.Frame) {
			if f.Type == wire.TypeTermOutput && !daAnswered.Load() {
				var event wire.TermOutput
				if f.Decode(&event) == nil {
					part, _ := base64.StdEncoding.DecodeString(event.DataB64)
					if b := backend.Load(); b != nil && bytes.Contains(part, []byte("\x1b[c")) && daAnswered.CompareAndSwap(false, true) {
						beforeDA.Store(b.answered.Load())
						// Primary device attributes reply normally sent by the viewer.
						_, _ = b.Write([]byte("\x1b[?1;2c"))
					}
				}
			}
			emit(f)
		}
	})
	if !daAnswered.Load() || !beforeDA.Load() {
		t.Fatal("the daemon did not answer OSC 7501 before the device attributes reply")
	}
	runRealCLIConvApprovalCard(t, r)
	waitRealIdle(t, r, 60*time.Second)

	capture := realProgramStatusBytes(r.ps)
	var scanner programStatusScanner
	queryCount, step := 0, 0
	want := []programStatusReport{{state: "working"}, {state: "blocked", kind: "permission"}, {state: "idle"}}
	scanner.feed(capture, func(report programStatusReport) {
		if report.query {
			queryCount++
		}
		if step < len(want) && report.id == "" && report.state == want[step].state && report.kind == want[step].kind {
			step++
		}
	})
	if queryCount != 1 || step != len(want) {
		t.Fatalf("expected one query and the working → permission → idle sequence, got %d queries and %d transitions", queryCount, step)
	}
	if receipt := r.deliver("continued", "Reply only with C2_CONTINUED.", 20*time.Second); receipt.Outcome != wire.DeliverWritten {
		t.Fatalf("follow-up input was not written: %+v, blockers=%v\n%s", receipt, inputBlockers(r.ps), r.screen())
	}
	if _, ok := r.waitPaired("continued", 20*time.Second); !ok {
		t.Fatal("the conversation did not continue after terminal status negotiation")
	}
}

func realProgramStatusBytes(ps *ptySession) []byte {
	ps.ringMu.Lock()
	defer ps.ringMu.Unlock()
	osc := regexp.MustCompile(`\x1b\]7501;[^\x07\x1b]*(?:\x07|\x1b\\)`)
	return bytes.Join(osc.FindAll(ps.ring, -1), nil)
}
