package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func historyResumeCheck(t *testing.T, vendor, workspace string) (bool, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "claude"))
	state := &sessionStateStore{path: filepath.Join(root, "tui-sessions.json")}
	if err := state.upsertChecked(persistedSession{SessionID: "s-check", Agent: vendor, Vendor: vendor, Workspace: workspace, ResumeKey: "01234567-89ab-4cde-8012-3456789abcde", Ended: true, CleanExit: true}); err != nil {
		t.Fatal(err)
	}
	return (&ProcSupervisor{state: state}).CheckResumable("s-check")
}

func TestCheckResumableWorkspaceGone(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "gone")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(workspace); err != nil {
		t.Fatal(err)
	}
	if ok, reason := historyResumeCheck(t, "codex", workspace); ok || reason != wire.ContinueReasonWorkspaceMissing {
		t.Fatalf("available=%v reason=%q", ok, reason)
	}
}
func TestCheckResumableCodexRolloutGone(t *testing.T) {
	if ok, reason := historyResumeCheck(t, "codex", t.TempDir()); ok || reason != wire.ContinueReasonNativeMissing {
		t.Fatalf("available=%v reason=%q", ok, reason)
	}
}
func TestCheckResumableClaudeTranscriptGone(t *testing.T) {
	if ok, reason := historyResumeCheck(t, "claude-code", t.TempDir()); ok || reason != wire.ContinueReasonNativeMissing {
		t.Fatalf("available=%v reason=%q", ok, reason)
	}
}
