package daemon

import (
	"os/exec"
	"strings"
	"testing"
)

// gitT 在 dir 里跑一条 git，失败即终止用例。用例自己建仓用它，产品代码走 actionWorkdirRun。
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...) //nolint:forbidigo // allow-raw-exec: 测试夹具
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
