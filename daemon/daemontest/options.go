// Package daemontest provides fixtures for exercising daemon editions.
package daemontest

import (
	"context"
	"testing"

	"go.uber.org/zap"

	daemon "github.com/lumenlanai/kite/internal/daemon"
)

const DaemonEditionEnv = "KITE_DAEMON_EDITION"

func UseOptions(t testing.TB, opts daemon.Options) {
	t.Helper()
	if err := daemon.ApplyOptions(opts); err != nil {
		t.Fatalf("daemontest: %v", err)
	}
	t.Cleanup(func() { _ = daemon.ApplyOptions(daemon.Options{}) })
}

type EnrollConfig struct {
	RelayURL, MachineID, Fingerprint, Hostname string
}

func RunDeviceEnrollment(t testing.TB, ctx context.Context, config EnrollConfig, log *zap.Logger) (token, machineID, refreshToken string, err error) {
	t.Helper()
	cfg := &daemon.Config{
		RelayURL: config.RelayURL, MachineID: config.MachineID,
		Fingerprint: config.Fingerprint, Hostname: config.Hostname,
	}
	daemon.ConfigureAccountEnrollment(cfg)
	return daemon.RunDeviceEnrollment(ctx, cfg, log)
}
