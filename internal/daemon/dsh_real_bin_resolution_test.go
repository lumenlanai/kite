package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Unit coverage of the gate's prerequisite resolver; these files are never
// executed and this test is not a substitute for any enabled real CLI gate.
// The locked path installs through the product runtime and is covered by the real gate itself.
func TestDSHRealBinResolvesOverrideBeforeLockedPrefix(t *testing.T) {
	t.Setenv(dshAgentsDirEnv, t.TempDir())
	override := filepath.Join(t.TempDir(), "dsh-override")
	if err := os.WriteFile(override, []byte("unit prerequisite only\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(dshBinEnv, override)
	if bin, _ := dshRealBin(t); bin != override {
		t.Fatal("override did not take precedence")
	}
}
func TestDSHRealBinRequiresTaskRoot(t *testing.T) {
	if os.Getenv("KITE_DSH_TEST_RESOLUTION_CHILD") == "1" {
		t.Setenv(dshAgentsDirEnv, "")
		t.Setenv(dshBinEnv, "")
		dshRealBin(t)
		t.Fatal("missing prerequisites accepted")
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestDSHRealBinRequiresTaskRoot$", "-test.count=1")
	cmd.Env = append(os.Environ(), "KITE_DSH_TEST_RESOLUTION_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "设置 KITE_DAEMON_AGENTS_DIR（任务目录）以安装锁定版本；或用 KITE_DSH_BIN 指定") {
		t.Fatalf("missing prerequisite must fail with setup guidance: %s", out)
	}
}
