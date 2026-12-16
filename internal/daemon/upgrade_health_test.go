package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

	// Restart during an imminent run with a current defer marker: the run is re-armed, keeps its
	// cap timer, and later connections do not rewrite the ledger. A received run is lost.
	exe := filepath.Join(dir, "kite-daemon")
	link := &RelayLink{cfg: &Config{UpgradeMaxDefer: time.Hour}, log: zap.NewNop(), upgradeExe: func() (string, error) { return exe, nil }}
	ledger, _ := json.Marshal(upgradeRunLedger{LastRunID: "imminent-run", Results: map[string]wire.DaemonUpgradeStatus{
		"imminent-run": {RunID: "imminent-run", TargetVersion: target, Event: wire.UpgradeEventImminent},
		"received-run": {RunID: "received-run", TargetVersion: target, Event: "received"},
	}})
	if err := os.WriteFile(filepath.Join(dir, "kite-update-runs.json"), ledger, 0o600); err != nil {
		t.Fatal(err)
	}
	firstDeferred := time.Now().Add(-10 * time.Minute).Unix()
	if err := selfupdate.WriteDeferMarker(dir, selfupdate.DeferMarker{RunID: "imminent-run", Target: target, Family: "v0.1.0", FirstDeferredAtUnix: firstDeferred, WrittenAtUnix: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	link.ArmDeferredUpgradeFromMarker()
	for range 2 { // two connections
		_ = link.runtimeHello(wire.Hello{})
	}
	marker, present, _ := selfupdate.ReadDeferMarker(dir)
	link.upgradeMu.Lock()
	imminent, received, pending := link.upgradeRuns["imminent-run"], link.upgradeRuns["received-run"], link.pendingUpgrade
	link.upgradeMu.Unlock()
	if !present || marker.FirstDeferredAtUnix != firstDeferred || imminent.Event != wire.UpgradeEventImminent ||
		received.Event != "lost" || pending == nil || pending.RunID != "imminent-run" {
		t.Fatalf("restart dropped the imminent run: marker=%+v present=%v imminent=%+v received=%+v pending=%+v", marker, present, imminent, received, pending)
	}
	// Waiting for the next download attempt: the heartbeat snapshot says not installing.
	retryAt := time.Now().Add(3 * time.Hour).UTC()
	link.holdForDownloadRetry(*pending, dir, retryAt)
	if progress := link.upgradeProgressSnap.Load(); progress == nil || progress.InProgress || !progress.DownloadRetryAt.Equal(retryAt) {
		t.Fatalf("download wait reported as installing: %+v", progress)
	}
}
