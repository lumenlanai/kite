package daemon

import (
	"path/filepath"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func newResumeTestLink(t *testing.T) *RelayLink {
	t.Helper()
	l := newDMTestLink(t)
	l.ctx = t.Context()
	l.eventAckMode.Store(eventAckModeReliable)
	l.cfg.Workspace = t.TempDir()
	l.cfg.TUIResume = true
	l.cfg.AgentBins = map[string]AgentSpec{"codex": {Bin: "codex"}}
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	t.Setenv("OPENAI_API_KEY", "kite-test-fixture")
	l.sup = NewProcSupervisor(l.ctx, l.cfg, l.emit, nil, l.log)
	l.sup.SetCriticalEmitter(l.emitCritical)
	l.sup.SetSessionStartedBarrier(l.reserveAndAwaitSessionStartedWithTimeout)
	l.sup.SetSessionStartedResolvers(l.commitSessionStarted, l.cancelSessionStarted)
	return l
}

func dispatchResumeTestFrame(t *testing.T, l *RelayLink, typ wire.Type, payload any) {
	t.Helper()
	f, err := wire.NewFrame(typ, payload)
	if err != nil {
		t.Fatal(err)
	}
	l.dispatch(f)
}

// ============================================================================
// 验证 daemon 重启后恢复的会话状态，以及传给智能体的续接参数。
// ============================================================================

// ttySpec resume argv plumbing：三家 vendor 的 resume / dictatedID argv 形状正确。
func TestTTYSpecResumeArgv(t *testing.T) {
	claude := ttySpecFor("claude-code")
	if !claude.canResume() || !claude.canDictateID() {
		t.Fatal("claude 应支持 resume + dictateID")
	}
	if got := claude.dictatedIDArgv("UUID", nil); !equalArgs(got, []string{"--session-id", "UUID"}) {
		t.Errorf("claude dictatedIDArgv got %v", got)
	}
	if got := claude.resumeArgv("UUID", nil); !equalArgs(got, []string{"--resume", "UUID"}) {
		t.Errorf("claude resumeArgv got %v", got)
	}

	codex := ttySpecFor("codex")
	if codex.canDictateID() {
		t.Error("codex 不该支持 dictateID（id 由 codex 落盘文件名分配）")
	}
	if !codex.canResume() {
		t.Fatal("codex 应支持 resume")
	}
	if got := codex.resumeArgv("CID", nil); !equalArgs(got, []string{"resume", "CID"}) {
		t.Errorf("codex resumeArgv got %v", got)
	}

	oc := ttySpecFor("opencode")
	if got := oc.resumeArgv("OID", []string{"--extra"}); !equalArgs(got, []string{"--session", "OID", "--extra"}) {
		t.Errorf("opencode resumeArgv（含 extraArgs）got %v", got)
	}

	// key 空 → 回落普通 argv（起新会话、不带 resume）。
	if got := codex.resumeArgv("", nil); len(got) != 0 {
		t.Errorf("空 key 应回落普通 argv（这里 baseArgs 空 → 空），got %v", got)
	}
}

func equalArgs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
