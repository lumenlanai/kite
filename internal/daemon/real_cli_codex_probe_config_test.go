//go:build !windows

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 真机门：codex 读模型清单的探针前后，用户的 config.toml 一个字节都不能变（变了要被还原并报告）。
func TestRealCLICodexProbeLeavesUserConfigAlone(t *testing.T) {
	requireRealCLI(t)
	resolved, ok := resolveAgentBin("codex")
	if !ok {
		t.Skip("codex not installed")
	}
	config := filepath.Join(codexHomeDir(homeDir()), "config.toml")
	before, readErr := os.ReadFile(config)
	existedBefore := readErr == nil
	models, status, code := probeAgentRunOptionsTTY(context.Background(), "codex", resolved, nil, nil)
	t.Logf("probe: status=%s code=%q models=%v", status, code, models)
	after, afterErr := os.ReadFile(config)
	if existedBefore != (afterErr == nil) || string(before) != string(after) {
		t.Fatalf("🔴 codex 探针改了用户的 config.toml（守卫没还原）：\n--- before ---\n%s\n--- after ---\n%s", before, after)
	}
	writeRealCLIEvidence(t, "codex-probe-config.txt", "status="+status+" code="+code+" models="+strings.Join(models, ",")+"\nconfig.toml 探针前后逐字节相同（"+strconv.Itoa(len(before))+" 字节）\n")
}
