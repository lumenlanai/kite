package relay

import (
	"context"
	"sort"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

func (s *agentKeyService) Support(_ context.Context, owner string) (wire.KeySupport, error) {
	return agentKeySupportOfAnswer(s.answer(owner)), nil
}
func agentKeySupportOfAnswer(answer ext.AgentKeyAnswer) wire.KeySupport {
	account := keyAccount(answer)
	view := keyReplyFor(account.Code)
	actions := wire.AgentKeyActions{}
	hasBinding := account.KeyVersion != nil
	switch account.State {
	case "A0":
		actions.CanSetup = account.Code != "vault_storage_unconfigured"
	case "A1":
		actions.CanReplace = true
		actions.CanStop = true
	case "A2":
		actions.CanReplace = account.Code == "vault_key_unavailable" || account.Code == "credential_missing" || view.Replace
		actions.CanManage = !actions.CanReplace && account.Code != "vault_storage_unconfigured"
		actions.CanStop = hasBinding
	case "A3":
		actions.CanRetry = true
		actions.CanManage = account.Code == "version_conflict"
		actions.CanStop = hasBinding
	}
	out := wire.KeySupport{AgentKey: &wire.AgentKeySupport{Account: account, Actions: actions, Machines: []wire.AgentKeyMachine{}}, Machines: []wire.KeySupportMachine{}, Actions: wire.KeySupportActions{CanSetup: actions.CanSetup, CanReplace: actions.CanReplace, CanStop: actions.CanStop}}
	out.Account.State = wire.KeySupportAccountStateReady
	switch account.State {
	case "A2":
		if view.Reason != "" {
			out.Account.State = wire.KeySupportAccountStateUnavailable
			out.Account.Reason = view.Reason
		}
	case "A3":
		out.Account.State = wire.KeySupportAccountStateUnavailable
		out.Account.Reason = wire.KeySupportAccountReasonKeytailUnreachable
		if account.Code == "keytail_contract_missing" {
			out.Account.Reason = wire.KeySupportAccountReasonKeytailContractMissing
		}
		if answer.CheckedAt.IsZero() {
			out.Account.State = wire.KeySupportAccountStateUnknown
			out.Account.Reason = ""
		}
	}

	if hasBinding && account.State != "A0" {
		seq := account.KeyVersion.VaultVersion
		stopped := false
		out.Binding = wire.KeySupportBinding{Active: true, BindingID: account.KeyVersion.BindingID, AuthSeq: &seq, StoppedLocally: &stopped}
	}
	return out
}
func (a *App) agentKeyMachine(m Machine) wire.AgentKeyMachine {
	out := wire.AgentKeyMachine{MachineID: m.ID, State: "M0", Code: "machine_offline", Local: wire.AgentRuntimeKeyLocalUnverified}
	if !m.Online || a.hub == nil || !a.hub.DaemonOnline(m.ID) {
		return out
	}
	a.hub.mu.RLock()
	c := a.hub.daemons[m.ID]
	v2 := c != nil && c.agentKeyV2 && (a.personalVault() == nil || c.agentKeySealed)
	a.hub.mu.RUnlock()
	out.State = "M1"
	out.Code = "injection_update_required"
	// Windows 上密钥送达有意关着，更新也不会有这项能力：如实说用不了。状态仍用 M2，旧网页按「这台电脑不能用」显示。
	// 以后 Windows 报了这项能力，下面照常改写。
	if m.OS == "windows" && !v2 {
		out.State, out.Code = "M2", wire.DSRErrorKeyPlatformUnsupported
	}
	for _, info := range m.ReportedAgents {
		if !isDSHVendor(info.Vendor) && !isDSHVendor(info.Name) {
			continue
		}
		if info.RuntimeKey == nil {
			break
		}
		if info.RuntimeKey.Local == wire.AgentRuntimeKeyLocalMissing || info.RuntimeKey.Local == wire.AgentRuntimeKeyLocalVerified {
			out.Local = info.RuntimeKey.Local
		}
		if v2 {
			out.State = "M3"
			out.Code = ""
			if !info.RuntimeKey.Inject || info.RuntimeKey.MachineReason != "" {
				out.State = "M2"
				out.Code = string(info.RuntimeKey.MachineReason)
				if out.Code == "" {
					out.Code = "guard_unavailable"
				}
			}
		}
		return out
	}
	if v2 {
		out.State = "M3"
		out.Code = ""
	}
	return out
}
func (a *App) agentKeySupport(ctx context.Context, owner string) (wire.KeySupport, error) {
	out, err := a.agentKeys.Support(ctx, owner)
	if err != nil {
		return out, err
	}
	for _, m := range a.registry.List() {
		actual, ok, e := lookupMachineOwner(a.authn, m.ID)
		if e != nil || !ok || actual != owner {
			continue
		}
		entry := a.agentKeyMachine(m)
		out.AgentKey.Machines = append(out.AgentKey.Machines, entry)
		old := wire.KeySupportMachine{MachineID: m.ID, Inject: wire.KeySupportInjectStateUnavailable, Reason: wire.KeySupportMachineReasonOffline}
		switch entry.State {
		case "M1":
			old.Reason = wire.KeySupportMachineReasonDaemonUpdateRequired
		case "M2":
			old.Reason = wire.KeySupportMachineReasonGuardUnavailable
			switch entry.Code {
			case "clock_unavailable":
				old.Reason = wire.KeySupportMachineReasonClockUnavailable
			case wire.DSRErrorKeyPlatformUnsupported:
				old.Reason = wire.KeySupportMachineReasonPlatformUnsupported
			}
		}
		if entry.State == "M3" {
			old.Inject = wire.KeySupportInjectStateReady
			old.Reason = ""
		}
		out.Machines = append(out.Machines, old)
	}
	sort.Slice(out.Machines, func(i, j int) bool { return out.Machines[i].MachineID < out.Machines[j].MachineID })
	sort.Slice(out.AgentKey.Machines, func(i, j int) bool { return out.AgentKey.Machines[i].MachineID < out.AgentKey.Machines[j].MachineID })
	return out, nil
}

// The same wire replies may come from an explicitly injected vault. The catalog
// supplies only their presentation, independently of which vault owns the data.
var providerKeyReply func(string) ext.KeyReplyView

func keyReplyFor(code string) ext.KeyReplyView {
	if providerKeyReply == nil {
		return ext.KeyReplyView{}
	}
	return providerKeyReply(code)
}
