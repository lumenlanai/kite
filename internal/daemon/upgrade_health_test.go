package daemon

import (
	"net/http"
	"net/http/httptest"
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

	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	var auditEvents []string
	exited := false
	ex := &upgradeExecutor{
		releaseBase: server.URL,
		http:        server.Client(),
		currentVer:  "v0.1.0-rc5",
		installPath: installPath,
		log:         zap.NewNop(),
		audit:       func(level, event, detail string) { auditEvents = append(auditEvents, level+":"+event) },
		sleep:       func(time.Duration) {},
		exit:        func() { exited = true },
	}
	const target = "v0.1.0-rc6"
	for _, cmd := range []wire.DaemonUpgrade{
		{TargetVersion: target, RunID: "automatic"},
		{TargetVersion: target, Reason: wire.UpgradeReasonUserForced},
	} {
		auditEvents = nil
		if ex.run(cmd) != outcomeSkipped || exited || len(auditEvents) != 1 || auditEvents[0] != "alert:known-bad-version-skip" {
			t.Fatalf("known bad target accepted without confirmation: %+v; audit %v", cmd, auditEvents)
		}
	}
	if got := ex.run(wire.DaemonUpgrade{TargetVersion: target, RunID: "confirmed", Reason: wire.UpgradeReasonUserForced}); got != outcomeDownloadRetry ||
		exited || selfupdate.IsFailedVersion(dir, target) {
		t.Fatalf("confirmed retry should reach the unavailable manifest: outcome=%v audit=%v", got, auditEvents)
	}
}
