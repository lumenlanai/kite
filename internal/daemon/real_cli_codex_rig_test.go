//go:build !windows

package daemon

import (
	"os"
	"os/exec"
	"testing"

	"go.uber.org/zap"
)

// realCodexDeliveryRig 起一个真 codex 对话（官方接口承载），供各真机送达用例共用。
func realCodexDeliveryRig(t *testing.T) *realDeliveryRig {
	t.Helper()
	requireRealCLI(t)
	bin, ok := resolveAgentBin("codex")
	if !ok {
		t.Fatal("Codex not installed; real CLI gate did not run")
	}
	ws := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", ws).CombinedOutput(); err != nil {
		t.Fatalf("scratch git init: %v %s", err, out)
	}
	if os.Getenv("KITE_REAL_CODEX_MODEL") == "" {
		t.Setenv("KITE_REAL_CODEX_MODEL", "gpt-6.1-terra")
	}
	return startRealDeliveryRigWith(t, "codex", zap.NewNop(), func(r *realDeliveryRig) {
		r.ws = ws
		r.requireReal = true
		spec, mode := realCodexDeliveryLaunch(bin)
		r.permissionMode = mode
		r.sup.cfg.AgentBins = map[string]AgentSpec{"codex": spec}
	})
}
