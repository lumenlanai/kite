//go:build !windows

package daemon

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 真机门：真起 Claude Code 说一句 → 关闭 → 现查「还能不能接上」→ 续接 → 再说一句，
// 两句话落在同一份原生记录、同一个续接键下。只在排查问题时手动跑。
func TestRealCLIContinueFromHistoryClaude(t *testing.T) {
	requireRealCLI(t)
	r := realClaudeDeliveryRig(t)
	markA := "XKH_HISTORY_A_" + firstEight(r.sid)
	if got := r.deliver("xkh-hist-a", "Reply exactly "+markA+". Do not use tools.", 120*time.Second); got.Outcome != wire.DeliverWritten {
		t.Fatalf("第一句没写下去：%+v", got)
	}
	if _, ok := r.waitPaired("xkh-hist-a", 180*time.Second); !ok {
		t.Fatal("第一句没配对到原生记录")
	}

	// End the conversation through the product close path. Stop only interrupts
	// a turn and deliberately leaves the native conversation alive.
	waitHistoryAssistantMarker(t, r.sup, r.sid, markA, 180*time.Second)
	if err := r.sup.Kill(wire.SessionKill{SessionID: r.sid}); err != nil {
		t.Fatalf("关闭会话: %v", err)
	}
	waitHistorySessionGone(t, r.sup, r.sid, 120*time.Second)

	available, reason := r.sup.CheckResumable(r.sid)
	if !available {
		t.Fatalf("关闭后现查应为可接，实际 reason=%s", reason)
	}

	if err := r.sup.resumeSessionAt(wire.SessionResume{SessionID: r.sid, RequestID: "xkh-hist-resume"}, time.Now()); err != nil {
		t.Fatalf("续接失败: %v", err)
	}
	ps := waitHistoryResumedPty(t, r.sup, r.sid, 120*time.Second)
	r.ps = ps
	waitHistoryAssistantMarker(t, r.sup, r.sid, markA, 120*time.Second)
	if _, ready := r.waitBox(func(box string) bool { return box == "" }, 60*time.Second); !ready {
		t.Fatal("resumed native input is not ready")
	}
	t.Cleanup(func() { _ = ps.ForceKill(); waitHistorySessionGone(t, r.sup, r.sid, 30*time.Second) })
	markB := "XKH_HISTORY_B_" + firstEight(r.sid)
	if got := r.deliverTo(r.sid, "xkh-hist-b", "Reply exactly "+markB+". Do not use tools.", 120*time.Second); got.Outcome != wire.DeliverWritten {
		t.Fatalf("第二句没写下去：%+v", got)
	}
	if _, ok := r.waitPaired("xkh-hist-b", 180*time.Second); !ok {
		t.Fatal("第二句没配对到原生记录")
	}
	waitHistoryAssistantMarker(t, r.sup, r.sid, markB, 180*time.Second)

	// 同一份原生记录、同一个续接键，两句话都在，且 A 在 B 之前。
	path, _ := ps.convSrcPath.Load().(string)
	if path == "" {
		t.Fatal("续接后没有绑定原生记录文件")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读原生记录: %v", err)
	}
	text := string(raw)
	ia, ib := strings.Index(text, markA), strings.Index(text, markB)
	if ia < 0 || ib < 0 || ia >= ib {
		t.Fatalf("两句话没有按顺序落在同一份记录里：A=%d B=%d", ia, ib)
	}
	if rec, ok := r.sup.state.get(r.sid); !ok || rec.ResumeKey == "" {
		t.Fatalf("续接键丢失：%+v", rec)
	}
}

func TestRealCLIContinueFromHistoryCodex(t *testing.T) {
	requireRealCLI(t)
	historyRealGate(t, "codex")
	t.Setenv("KITE_REAL_CODEX_MODEL", "gpt-6.1-sol")
	r := startRealDeliveryRig(t, "codex")
	markA := "XKG_CODEX_HISTORY_A_" + firstEight(r.sid)
	if got := r.deliver("xkg-codex-hist-a", "Reply exactly "+markA+". Do not use tools.", 120*time.Second); got.Outcome != wire.DeliverWritten {
		t.Fatalf("第一句没写下去：%+v", got)
	}
	if _, ok := r.waitPaired("xkg-codex-hist-a", 180*time.Second); !ok {
		t.Fatal("第一句没配对到原生记录")
	}

	// End the conversation through the product close path. Stop only interrupts
	// a turn and deliberately leaves the native conversation alive.
	waitHistoryAssistantMarker(t, r.sup, r.sid, markA, 180*time.Second)
	if err := r.sup.Kill(wire.SessionKill{SessionID: r.sid}); err != nil {
		t.Fatalf("关闭会话: %v", err)
	}
	waitHistorySessionGone(t, r.sup, r.sid, 120*time.Second)

	available, reason := r.sup.CheckResumable(r.sid)
	if !available {
		t.Fatalf("关闭后现查应为可接，实际 reason=%s", reason)
	}

	if err := r.sup.resumeSessionAt(wire.SessionResume{SessionID: r.sid, RequestID: "xkg-codex-hist-resume"}, time.Now()); err != nil {
		t.Fatalf("续接失败: %v", err)
	}
	ps := waitHistoryResumedPty(t, r.sup, r.sid, 120*time.Second)
	r.ps = ps
	waitHistoryAssistantMarker(t, r.sup, r.sid, markA, 120*time.Second)
	if _, ready := r.waitBox(func(box string) bool { return box == "" }, 60*time.Second); !ready {
		t.Fatal("resumed native input is not ready")
	}
	t.Cleanup(func() { _ = ps.ForceKill(); waitHistorySessionGone(t, r.sup, r.sid, 30*time.Second) })
	markB := "XKG_CODEX_HISTORY_B_" + firstEight(r.sid)
	if got := r.deliverTo(r.sid, "xkg-codex-hist-b", "Reply exactly "+markB+". Do not use tools.", 120*time.Second); got.Outcome != wire.DeliverWritten {
		t.Fatalf("第二句没写下去：%+v", got)
	}
	if _, ok := r.waitPaired("xkg-codex-hist-b", 180*time.Second); !ok {
		t.Fatal("第二句没配对到原生记录")
	}
	waitHistoryAssistantMarker(t, r.sup, r.sid, markB, 180*time.Second)

	// 同一份原生记录、同一个续接键，两句话都在，且 A 在 B 之前。
	path, _ := ps.convSrcPath.Load().(string)
	if path == "" {
		t.Fatal("续接后没有绑定原生记录文件")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读原生记录: %v", err)
	}
	text := string(raw)
	ia, ib := strings.Index(text, markA), strings.Index(text, markB)
	if ia < 0 || ib < 0 || ia >= ib {
		t.Fatalf("两句话没有按顺序落在同一份记录里：A=%d B=%d", ia, ib)
	}
	if rec, ok := r.sup.state.get(r.sid); !ok || rec.ResumeKey == "" {
		t.Fatalf("续接键丢失：%+v", rec)
	}
}

func waitHistoryAssistantMarker(t *testing.T, sup *ProcSupervisor, sid, marker string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		snapshot, _ := sup.ConversationSnapshot(sid)
		for _, item := range snapshot.Items {
			if item.Kind == wire.ConvKindText && strings.TrimSpace(item.Text) == marker {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("native assistant marker did not appear before ending conversation")
}

func firstEight(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[:8]
}

func waitHistorySessionGone(t *testing.T, sup *ProcSupervisor, sid string, within time.Duration) {
	t.Helper()
	end := time.Now().Add(within)
	for time.Now().Before(end) {
		sup.mu.Lock()
		_, alive := sup.sessions[sid]
		sup.mu.Unlock()
		if !alive {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("会话 %s 在 %v 内没有退出", sid, within)
}

func waitHistoryResumedPty(t *testing.T, sup *ProcSupervisor, sid string, within time.Duration) *ptySession {
	t.Helper()
	end := time.Now().Add(within)
	for time.Now().Before(end) {
		sup.mu.Lock()
		sess := sup.sessions[sid]
		sup.mu.Unlock()
		if ps, ok := sess.(*ptySession); ok {
			return ps
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("会话 %s 在 %v 内没有重新挂上", sid, within)
	return nil
}
