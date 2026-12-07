package daemon

import (
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/selfupdate"
	"github.com/lumenlanai/kite/wire"

	"go.uber.org/zap"
)

// TestUpgradeRun_RefusesKnownBadVersion：目标在 failed-versions 名单 → 拒装、记 alert 审计、不退出
// （防回滚后被反复推同一坏版本变砖循环）。
func TestUpgradeRun_RefusesKnownBadVersion(t *testing.T) {
	dir := t.TempDir()
	installPath := selfupdate.DaemonPath(dir)
	if err := selfupdate.AddFailedVersion(dir, "v0.1.0-rc6"); err != nil {
		t.Fatal(err)
	}

	var auditEvents []string
	exited := false
	ex := &upgradeExecutor{
		releaseBase: "https://example.invalid/dl", // 非空，绕过「无下载源跳过」分支
		currentVer:  "v0.1.0-rc5",
		installPath: installPath,
		log:         zap.NewNop(),
		audit:       func(level, event, detail string) { auditEvents = append(auditEvents, level+":"+event) },
		sleep:       func(time.Duration) {},
		exit:        func() { exited = true },
	}
	ex.run(wire.DaemonUpgrade{TargetVersion: "v0.1.0-rc6"})

	if exited {
		t.Fatal("已知坏版本不应替换 / 退出")
	}
	found := false
	for _, e := range auditEvents {
		if e == "alert:known-bad-version-skip" {
			found = true
		}
	}
	if !found {
		t.Fatalf("应记 alert:known-bad-version-skip，实得 %v", auditEvents)
	}
}
