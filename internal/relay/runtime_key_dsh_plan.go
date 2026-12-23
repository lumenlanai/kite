package relay

import (
	"context"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/lib/runtimekeycontract"
	"github.com/lumenlanai/kite/wire"
)

const runtimeAccountTTL = time.Minute

func cloneKeyVersion(v *wire.AgentKeyVersion) *wire.AgentKeyVersion { return ext.CloneKeyVersion(v) }
func (s *agentKeyService) answer(owner string) ext.AgentKeyAnswer {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.answers[owner]
	out.KeyVersion = cloneKeyVersion(out.KeyVersion)
	return out
}
func keyAccount(a ext.AgentKeyAnswer) wire.AgentKeyAccount {
	out := wire.AgentKeyAccount{State: "A3", Code: a.Check, CheckedAt: a.CheckedAt, KeyVersion: cloneKeyVersion(a.KeyVersion)}
	switch a.Check {
	case "not_found", "binding_revoked":
		out.State = "A0"
	case "vault_storage_unconfigured":
		out.State = "A0"
		if a.KeyVersion != nil {
			out.State = "A2"
		}
	case "ok":
		out.State = "A1"
	case "vault_key_unavailable", "credential_missing", "ai_access_none", "not_permitted":
		out.State = "A2"
	}
	if view := keyReplyFor(a.Check); view.State != "" {
		out.State = view.State
	}
	if out.Code == "" {
		out.Code = "key_unreachable"
	}
	return out
}
func (s *agentKeyService) cacheAnswer(owner string, next ext.AgentKeyAnswer) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.answers[owner]
	changed := old.Check != next.Check || (old.KeyVersion == nil) != (next.KeyVersion == nil)
	if old.KeyVersion != nil && next.KeyVersion != nil && *old.KeyVersion != *next.KeyVersion {
		changed = true
	}
	next.KeyVersion = cloneKeyVersion(next.KeyVersion)
	s.answers[owner] = next
	return changed
}

// runtimeAnswerVersion carries identity from P1 without deriving permission.
// The legacy binding remains useful during G5, when Check is absent.
func runtimeAnswerVersion(state ext.AgentKeyVaultState) *wire.AgentKeyVersion {
	version := state.KeyVersion
	if version == nil && state.Binding != nil && state.Binding.State == "active" {
		version = &wire.AgentKeyVersion{BindingID: state.Binding.ID, VaultVersion: state.Binding.VaultVersion}
	}
	if version == nil || !ext.ValidRuntimeBindingID(version.BindingID) || version.VaultVersion == 0 {
		return nil
	}
	return cloneKeyVersion(version)
}

func decodeKeyAnswer(state ext.AgentKeyVaultState) (runtimekeycontract.Answer, error) {
	return runtimekeycontract.Decode(jsonx.Must(map[string]any{"check": state.Check, "keyVersion": state.KeyVersion}))
}

// dshKeyPlan is the sole authority for every DSH process, including discovery.
// An unknown answer can never authorize the local source.
func (s *agentKeyService) dshKeyPlan(ctx context.Context, owner string, machine wire.AgentKeyMachine, purpose string) (ext.DSHPlan, string) {
	if owner == "" || purpose == "" {
		return ext.DSHPlan{}, "invalid_request"
	}
	if machine.State == "M0" {
		return ext.DSHPlan{}, "machine_offline"
	}
	_ = s.Recheck(ctx, owner, false)
	account := keyAccount(s.answer(owner))
	// 先于 M1 / 账号态判断；没存密钥（A0）的电脑照旧用本机设置。
	if machine.Code == wire.DSRErrorKeyPlatformUnsupported && account.State != "A0" {
		return ext.DSHPlan{}, wire.DSRErrorKeyPlatformUnsupported
	}
	if machine.State == "M1" && account.State != "A0" {
		return ext.DSHPlan{}, "injection_update_required"
	}
	switch account.State {
	case "A0":
		if machine.Local == wire.AgentRuntimeKeyLocalMissing {
			return ext.DSHPlan{}, "local_key_missing"
		}
		return ext.DSHPlan{Source: wire.AgentKeySourceLocal}, ""
	case "A1":
		if machine.State != "M3" {
			return ext.DSHPlan{}, "machine_unavailable"
		}
		return ext.DSHPlan{Source: wire.AgentKeySourceSaved, Version: cloneKeyVersion(account.KeyVersion)}, ""
	default:
		return ext.DSHPlan{}, account.Code
	}
}

func (a *App) resolveDSHPlan(ctx context.Context, owner, machine, purpose string) (ext.DSHPlan, string) {
	if a.agentKeys == nil {
		return ext.DSHPlan{}, "key_unreachable"
	}
	actual, ok, err := lookupMachineOwner(a.authn, machine)
	if err != nil || !ok || actual != owner {
		return ext.DSHPlan{}, "machine_not_owned"
	}
	a.hub.mu.RLock()
	conn := a.hub.daemons[machine]
	connectionOwner := ""
	if conn != nil {
		connectionOwner = conn.daemonOwner
	}
	a.hub.mu.RUnlock()
	if connectionOwner != "" && connectionOwner != owner {
		return ext.DSHPlan{}, "machine_not_owned"
	}
	m, ok := a.registry.Get(machine)
	if !ok {
		return ext.DSHPlan{}, "machine_offline"
	}
	return a.agentKeys.dshKeyPlan(ctx, owner, a.agentKeyMachine(m), purpose)
}

// prepareDSHFrame overwrites client-supplied plans at the last relay dispatch
// boundary. All DSH launch shapes share this function, including future callers.
func (a *App) prepareDSHFrame(ctx context.Context, owner, machine string, f wire.Frame) (wire.Frame, error) {
	var vendor string
	var body any
	var start wire.SessionStart
	var remote wire.RemoteAgentRequest
	var options wire.AgentRunOptionsRequest
	var sw wire.SessionSwitchModel
	var resume wire.SessionResume
	switch f.Type {
	case wire.TypeSessionStart:
		if f.Decode(&start) != nil {
			return f, errAgentKeyInvalid
		}
		if start.Kind == wire.SessionKindShell {
			return f, nil
		}
		vendor = start.Agent
		body = &start
	case wire.TypeRemoteAgentRequest:
		if f.Decode(&remote) != nil {
			return f, errAgentKeyInvalid
		}
		vendor = remote.Agent
		body = &remote
	case wire.TypeAgentRunOptionsRequest:
		if f.Decode(&options) != nil {
			return f, errAgentKeyInvalid
		}
		vendor = options.Agent
		body = &options
	case wire.TypeSessionResume:
		if f.Decode(&resume) != nil {
			return f, errAgentKeyInvalid
		}
		sess, ok := a.sessions.Get(resume.SessionID)
		if !ok {
			return f, errAgentKeyNotFound
		}
		vendor = sess.Agent
		body = &resume
	case wire.TypeSessionSwitchModel:
		if f.Decode(&sw) != nil {
			return f, errAgentKeyInvalid
		}
		sess, ok := a.sessions.Get(sw.SessionID)
		if !ok {
			return f, errAgentKeyNotFound
		}
		vendor = sess.Agent
		body = &sw
	default:
		return f, nil
	}
	var containerPlan func() (ext.DSHPlan, error)
	var managed bool
	var containerErr error
	if a.containerSessions != nil {
		containerPlan, managed, containerErr = a.containerSessions.ContainerKeyPlan(ctx, owner, machine, vendor, &start, f.Type)
	}
	if containerErr != nil {
		return f, containerErr
	}
	if !isDSHVendor(vendor) && !managed {
		return f, nil
	}
	if owner == "" {
		var ok bool
		var err error
		owner, ok, err = lookupMachineOwner(a.authn, machine)
		if err != nil || !ok {
			return f, errors.New("machine_not_owned")
		}
	}
	var plan ext.DSHPlan
	var code string
	if managed {
		var err error
		if plan, err = containerPlan(); err != nil {
			return f, err
		}
	} else {
		plan, code = a.dshKeyPlan(ctx, owner, machine, string(f.Type))
	}
	if code != "" {
		return f, errors.New(code)
	}
	switch v := body.(type) {
	case *wire.SessionStart:
		v.KeySource, v.KeyVersion = plan.Source, plan.Version
	case *wire.RemoteAgentRequest:
		v.KeySource, v.KeyVersion = plan.Source, plan.Version
	case *wire.AgentRunOptionsRequest:
		v.KeySource, v.KeyVersion = plan.Source, plan.Version
	case *wire.SessionResume:
		v.KeySource, v.KeyVersion = plan.Source, plan.Version
	case *wire.SessionSwitchModel:
		v.KeySource, v.KeyVersion = plan.Source, plan.Version
	}
	out, err := wire.NewFrame(f.Type, body)
	out.MachineID = f.MachineID
	if err == nil {
		out, err = retainPhaseStartRunID(f, out)
	}
	return out, err
}
