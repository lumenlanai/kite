//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Use the product transaction: bracketed paste, observed echo, then a separate
// Enter and submission confirmation. A raw "/compact\r" write bypasses those
// protections and can be consumed as one native paste burst.
func (r *realDeliveryRig) submitCodexCompact() error {
	result := r.deliver("compact-command", "/compact", 60*time.Second)
	if result.Outcome != wire.DeliverWritten {
		return fmt.Errorf("compact command delivery: %+v", result)
	}
	return nil
}

func TestRealCLICodexCompactingShowsAndClears(t *testing.T) {
	requireRealCLI(t)
	realCLICompacting(t, "codex")
}

func realCLICompacting(t *testing.T, vendor string) {
	t.Helper()
	requireRealCLIPrebuiltDaemon(t)
	if vendor == "codex" {
		// Reuse the native-gate isolated profile: this test working tree must
		// be trusted before the compaction probe, without changing user settings.
		isolateAgentHome(t, vendor)
	}
	r := startRealDeliveryRig(t, vendor)
	ev := &realEvidence{}
	defer ev.flush(t, "da-b2-compact-"+vendor)
	defer logCompactDiagnostic(t, r, ev, "compact-final")
	if sent := r.deliver("compact-seed", "Reply ONLY with DA_B2_READY", 60*time.Second); sent.Outcome != wire.DeliverWritten {
		t.Fatalf("seed: %+v", sent)
	}
	if _, ok := r.waitPaired("compact-seed", 60*time.Second); !ok {
		t.Fatal("seed was not paired")
	}
	end := time.Now().Add(90 * time.Second)
	for time.Now().Before(end) {
		_, state := r.ps.convProj.CurrentTurn()
		if state != wire.ConvTurnRunning {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	logCompactDiagnostic(t, r, ev, "compact-before-command")
	started := time.Now()
	if err := r.submitCodexCompact(); err != nil {
		t.Fatal(err)
	}
	t.Log("/compact accepted by production delivery transaction; waiting for projected state and native end marker")
	seen, cleared := false, false
	checkpoints := []time.Duration{time.Second, 5 * time.Second, 15 * time.Second, 45 * time.Second, 90 * time.Second}
	checkpoint := 0
	end = time.Now().Add(120 * time.Second)
	for time.Now().Before(end) {
		active := false
		for _, item := range r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid}).Items {
			if item.Kind == wire.ConvKindTurn && item.State == wire.ConvTurnRunning && item.Compacting != nil {
				active = true
				ev.put("compacting", item.Compacting)
			}
		}
		if checkpoint < len(checkpoints) && time.Since(started) >= checkpoints[checkpoint] {
			logCompactDiagnostic(t, r, ev, fmt.Sprintf("compact-after-%s", checkpoints[checkpoint]))
			checkpoint++
		}
		if active {
			if !seen {
				logCompactDiagnostic(t, r, ev, "compact-first-active")
			}
			seen = true
		} else if seen {
			cleared = true
			logCompactDiagnostic(t, r, ev, "compact-first-cleared")
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	marker := `"type":"compacted"`
	if vendor == "claude-code" {
		marker = `"subtype":"compact_boundary"`
	}
	native := strings.ReplaceAll(r.transcriptTail(2<<20), " ", "")
	if !seen || !cleared || !strings.Contains(native, marker) {
		t.Fatalf("compaction must appear and clear with native record: seen=%v cleared=%v marker=%v", seen, cleared, strings.Contains(native, marker))
	}
	ev.put("nativeEndObserved", true)
}

// logCompactDiagnostic keeps the opt-in gate useful even when no evidence directory
// was configured. Read only this rig's screen/projection/native session record;
// never inspect CLI account configuration or credentials.
func logCompactDiagnostic(t *testing.T, r *realDeliveryRig, ev *realEvidence, phase string) {
	t.Helper()
	turnID, turnState := r.ps.convProj.CurrentTurn()
	box, boxOK := r.box()
	r.ps.convMu.Lock()
	var ask map[string]any
	if c := r.ps.ask; c != nil {
		ask = map[string]any{
			"menuId": c.menuID, "proven": c.proven, "taken": c.taken,
			"driving": c.driving, "stopped": c.stopped, "queued": c.askQueued,
			"goneSince": c.goneSince, "diagnostic": c.lastDiagnostic,
		}
	}
	r.ps.convMu.Unlock()
	raw, err := json.Marshal(map[string]any{
		"phase": phase, "at": time.Now().UTC(), "vendor": r.vendor,
		"turnId": turnID, "turnState": turnState,
		"screen":     convCanonicalScreen(r.ps.conversationScreen()),
		"bufferTail": tail(r.screen(), 60), "inputBox": box, "inputBoxOK": boxOK,
		"ask": ask, "askOpen": r.ps.askOpen.Load(),
		"blockers":   inputBlockers(r.ps),
		"projection": r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid}),
		"nativeTail": r.transcriptTail(32 << 10),
	})
	if err != nil {
		t.Logf("DAB2 diagnostic %s: %v", phase, err)
		return
	}
	// Marshal now so later redraws cannot mutate an earlier evidence snapshot.
	ev.put("diagnostic."+phase, json.RawMessage(raw))
	t.Logf("DAB2 diagnostic %s: %s", phase, raw)
}

// DAB2 runs the test and daemon executables built on the executor. Never
// compile from inside the Ubuntu real CLI gate.
func requireRealCLIPrebuiltDaemon(t *testing.T) {
	t.Helper()
	if os.Getenv("KITE_REAL_CLI_TEST") != "" && os.Getenv("KITE_PREBUILT_DAEMON") == "" {
		t.Fatal("真机门不在本机编译：把 KITE_PREBUILT_DAEMON 指向执行器编好的 kite-daemon，见 docs/conventions/verification.md 真机门一节")
	}
}

func TestRealCLIClaudeQuestionCardAnswersTwoQuestions(t *testing.T) {
	requireRealCLI(t)
	requireRealCLIPrebuiltDaemon(t)
	r := startRealDeliveryRig(t, "claude-code")
	ev := &realEvidence{}
	defer ev.flush(t, "da-b2-claude-two")
	prompt := "Call AskUserQuestion once with exactly two single-select questions: header Color, question Which color?, options Red and Blue; header Shape, question Which shape?, options Circle and Square. After answers reply ANSWER=<answers>."
	card := openRealQuestionCard(t, r, ev, "two", prompt)
	if len(card.Questions) != 2 {
		t.Fatalf("expected two questions: %+v", card)
	}
	res := r.answerCard(t, card, "two-answer", wire.ConvViaCard, []wire.ConvAnswerPick{{Picks: []int{0}}, {Picks: []int{1}}}, false)
	if res.Result != wire.ConvAnswerApplied {
		t.Fatalf("answer: %+v", res)
	}
	if done := r.settledCard(card.MenuID, 60*time.Second); done == nil || done.State != wire.ConvWaitAnswered {
		t.Fatalf("native answers missing: %+v", done)
	}
}

func TestRealCLIClaudeQuestionCardLongHeader(t *testing.T) {
	requireRealCLI(t)
	requireRealCLIPrebuiltDaemon(t)
	r := startRealDeliveryRig(t, "claude-code")
	ev := &realEvidence{}
	defer ev.flush(t, "da-b2-claude-long-header")
	prompt := "Use AskUserQuestion for one single choice, header ReleaseDecisionForTheNextPlannedVersion, question Which release?, options Now (ship now) and Later (ship later). After the answer reply ANSWER=<answer>."
	card := openRealQuestionCard(t, r, ev, "long-header", prompt)
	if len(card.Questions) != 1 {
		t.Fatalf("expected one question: %+v", card)
	}
	res := r.answerCard(t, card, "long-answer", wire.ConvViaCard, []wire.ConvAnswerPick{{Picks: []int{0}}}, false)
	if res.Result != wire.ConvAnswerApplied {
		t.Fatalf("answer: %+v", res)
	}
	if done := r.settledCard(card.MenuID, 60*time.Second); done == nil || done.State != wire.ConvWaitAnswered {
		t.Fatalf("native answer missing: %+v", done)
	}
}

// 🔴 真机门：面板比终端高时提问卡照样能在网页上答。网页窗口窄（手机、分屏）时终端随之变小，
// 题面和选项说明一折行，面板顶上的分隔线和页签行就滚出了屏幕——2026-11-06 网页卡因此一直停在
// 「正在读取题目」。这里把终端调到 80×24，问同一形态的长题，卡必须开得出来、答得进去；
// 全屏形态下这一屏必须走缺顶解析（topCut），题面没撑出屏就等于没验到这条路。
func TestRealCLIClaudeQuestionCardTallPanel(t *testing.T) {
	requireRealCLI(t)
	requireRealCLIPrebuiltDaemon(t)
	r := startRealDeliveryRig(t, "claude-code")
	ev := &realEvidence{}
	defer ev.flush(t, "da-b2-claude-tall-panel")
	r.sup.ResizeTerm(wire.TermResize{SessionID: r.sid, Cols: 80, Rows: 24})
	// 2026-11-06 录本路两份 2.1.319 录制时用的原提示词（testdata/conv_ask 的 tall-panel 两份）：
	// 题面折成多行、四个选项各三句说明，80×24 里面板比屏幕高。
	prompt := "这是一次界面读回测试，不要读写任何文件、不要运行命令。请立刻调用 AskUserQuestion 工具问我一道单选题，要求：\n" +
		"- 题面写成 6 行以上（每行一句话，内容是关于「下周例会安排在哪天」的背景说明，每句 30 字左右）；\n" +
		"- 4 个选项：周一、周二、周三、周四；每个选项的 description 写 3 句话、约 80 字；\n" +
		"- header 写「例会」。\n" +
		"我作答后，你只需回复一句「已收到：<我选的选项>」，然后结束。"
	card := openRealQuestionCard(t, r, ev, "tall-panel", prompt)
	if len(card.Questions) != 1 || len(card.Questions[0].Options) < 4 {
		t.Fatalf("expected one question with at least four options: %+v", card)
	}
	r.ps.emuMu.Lock()
	alt := r.ps.emu != nil && r.ps.emu.IsAltScreen()
	r.ps.emuMu.Unlock()
	p, parsed := parseClaudeAsk(r.ps.askScreen())
	topCut := parsed && p.topCut
	shape := map[string]any{"alt": alt, "topCut": topCut}
	if bin, ok := resolveAgentBin("claude"); ok {
		if out, err := agentExecCmd(context.Background(), bin, []string{"--version"}).CombinedOutput(); err == nil {
			shape["claudeVersion"] = strings.TrimSpace(string(out))
		}
	}
	ev.put("tall-panel.shape", shape)
	if alt && !topCut {
		t.Fatalf("全屏形态但题面没撑出屏（alt=%v topCut=%v），用例没走到缺顶这条路：\n%s", alt, topCut, r.screen())
	}
	if !alt {
		t.Logf("面板在主屏形态（alt=false topCut=%v），照常作答", topCut)
	}
	ev.put("tall-panel.screen", r.screen())
	res := r.answerCard(t, card, "tall-answer", wire.ConvViaCard, []wire.ConvAnswerPick{{Picks: []int{3}}}, false)
	if res.Result != wire.ConvAnswerApplied {
		t.Fatalf("answer: %+v\n%s", res, r.screen())
	}
	if done := r.settledCard(card.MenuID, 60*time.Second); done == nil || done.State != wire.ConvWaitAnswered {
		t.Fatalf("native answer missing: %+v", done)
	}
}

func TestRealCLIClaudeQuestionCardDismiss(t *testing.T) {
	requireRealCLI(t)
	requireRealCLIPrebuiltDaemon(t)
	r := startRealDeliveryRig(t, "claude-code")
	ev := &realEvidence{}
	defer ev.flush(t, "da-b2-claude-dismiss")
	defer logCompactDiagnostic(t, r, ev, "dismiss-final")
	card := openRealQuestionCard(t, r, ev, "dismiss", realQuestionPrompt)
	logCompactDiagnostic(t, r, ev, "dismiss-before")
	started := time.Now()
	r.ps.deliveryMu.Lock()
	err := dismissClaudeQuestion(r.ps)
	r.ps.deliveryMu.Unlock()
	t.Logf("DAB2 dismissal returned after %s: %v", time.Since(started), err)
	logCompactDiagnostic(t, r, ev, "dismiss-returned")
	if err != nil {
		// Preserve the original failure, then observe whether the native decline
		// arrives late. This diagnostic window can never turn the gate green.
		t.Errorf("original dismissal failure: %v", err)
		end := time.Now().Add(6 * time.Second)
		for time.Now().Before(end) {
			if item, ok := r.ps.convProj.QuestionItem(card.MenuID); ok && item.State != wire.ConvWaitOpen {
				t.Logf("DAB2 card settled after original failure at %s: %+v", time.Since(started), item)
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.FailNow()
	}
	done := r.settledCard(card.MenuID, 3*time.Second)
	if done == nil || done.State != wire.ConvWaitWithdrawn || (done.Answer != wire.ConvAnswerDeclined && done.Answer != wire.ConvAnswerClarify) {
		t.Fatalf("native Chat withdrawal missing: %+v", done)
	}
	if sent := r.deliver("after-dismiss", "Reply ONLY with DA_B2_AFTER_DISMISS", 60*time.Second); sent.Outcome != wire.DeliverWritten {
		t.Fatalf("message after dismissal: %+v", sent)
	}
	if _, ok := r.waitPaired("after-dismiss", 60*time.Second); !ok {
		t.Fatal("message after dismissal was not paired")
	}
}

func TestRealCLIClaudeCompactingShowsAndClears(t *testing.T) {
	requireRealCLI(t)
	realCLICompacting(t, "claude-code")
}
