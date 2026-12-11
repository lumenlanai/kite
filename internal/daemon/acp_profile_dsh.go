package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"

	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/wire"
)

type acpResumeMode uint8

const acpResumeNone acpResumeMode = 0

const (
	acpResumeSession acpResumeMode = 1 << iota
	acpLoadSession
)

type sendNowRule struct {
	mode       string
	minVersion string
}

func (p *acpProfile) sendNowAt(raw string) string {
	switch p.sendNow.mode {
	case wire.SendNowJoin:
		version := permissionCLIVersion(raw)
		if semver.IsValid(version) && semver.Compare(version, "v"+p.sendNow.minVersion) >= 0 {
			return wire.SendNowJoin
		}
	case wire.SendNowTurnEnd:
		return wire.SendNowTurnEnd
	}
	return wire.SendNowNone
}

type acpProfile struct {
	sendNow            sendNowRule
	argv               []string
	windowsBin         string
	minVersion         string
	keyEnv             string
	authMethod         string
	permissions        map[wire.PermissionMode]acpPermissionForm
	permissionConfigID string
	factory            []wire.PermissionMode
	resume             acpResumeMode
	recordsDir         string
	startManaged       func(context.Context, context.Context, AgentSpec) (*managedCmd, error)
	ownMCPCall         func(raw json.RawMessage) (server, tool string, ok bool)
	// Dispatch still requires the session process to connect its tool bridge.
	reportChannelVerified bool
}

type acpPermissionForm struct {
	kind        string
	native      string
	limits      []string
	setMode     string
	configValue string
	args        []string
	argsBefore  string
	env         []string
	sessionMeta map[string]any
	minVersion  string
	reach       permissionReach
}

func (f acpPermissionForm) launchArgs(base []string) []string {
	index := len(base)
	for i, arg := range base {
		if arg == f.argsBefore {
			index = i
			break
		}
	}
	args := append([]string{}, base[:index]...)
	args = append(args, f.args...)
	return append(args, base[index:]...)
}

func (p *acpProfile) applyPermission(ctx context.Context, peer dshConfigCaller, sessionID string, form acpPermissionForm) ([]dshConfigOption, error) {
	switch {
	case form.setMode != "":
		err := peer.Call(ctx, "session/set_mode", map[string]string{"sessionId": sessionID, "modeId": form.setMode}, nil)
		return nil, err
	case form.configValue != "":
		return setDSHConfigOption(ctx, peer, sessionID, p.permissionConfigID, form.configValue, false)
	default:
		return nil, nil
	}
}

var acpProfileDSH = acpProfile{
	sendNow:    sendNowRule{mode: wire.SendNowTurnEnd},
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
