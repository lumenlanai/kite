package daemon

import (
	"context"
	"path/filepath"

	"github.com/lumenlanai/kite/wire"
)

type acpResumeMode uint8

const acpResumeNone acpResumeMode = 0

const (
	acpResumeSession acpResumeMode = 1 << iota
	acpLoadSession
)

type acpProfile struct {
	argv         []string
	windowsBin   string
	minVersion   string
	keyEnv       string
	authMethod   string
	modes        map[wire.PermissionMode]string
	modeArgs     map[wire.PermissionMode][]string
	resume       acpResumeMode
	recordsDir   string
	filesDir     func(home, nativeID string) string
	startManaged func(context.Context, context.Context, AgentSpec) (*managedCmd, error)
	// Dispatch still requires the session process to connect its tool bridge.
	reportChannelVerified bool
}

var acpProfileDSH = acpProfile{
	resume:     acpResumeSession,
	recordsDir: "dsh-records",
}

func startDSHManaged(ctx, budget context.Context, spec AgentSpec) (*managedCmd, error) {
	dshUpgradeOnUse()
	return managedRuntimeCommandWithBudget(ctx, budget, "deepseek-harness",
		append(append([]string{}, spec.ExtraArgs...), "--profile", "acp")...)
}

func (p *ProcSupervisor) acpRecordsDir(profile *acpProfile) string {
	if p.state == nil || p.state.path == "" || profile == nil {
		return ""
	}
	dir := profile.recordsDir
	if dir == "" {
		dir = "acp-records"
	}
	return filepath.Join(filepath.Dir(p.state.path), dir)
}

func dshOptionDefaults(o *dshOptions) {
	if o.Vendor == "" {
		o.Vendor = "deepseek-harness"
	}
	if o.Profile == nil {
		o.Profile = &acpProfileDSH
	}
}

func (s *acpSession) isDSH() bool {
	return wire.VendorOf(s.vendor) == "deepseek-harness"
}
