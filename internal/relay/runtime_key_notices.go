package relay

import (
	"context"
	"fmt"

	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

func (s *agentKeyService) notifyUsed(ctx context.Context, owner, machine string) error {
	if s.notify == nil {
		return nil
	}
	m, found, err := s.repo.Machine(ctx, machine)
	if err != nil {
		return err
	}
	if !found || m.Owner != owner || m.Notified {
		return nil
	}
	account := keyAccount(s.answer(owner))
	if account.State != "A1" || account.KeyVersion == nil {
		return nil
	}
	identity := wire.AgentRuntimeKeyIdentity{OwnerSub: owner, MachineID: machine, MachineEpoch: m.Epoch, BootID: m.BootID, BindingID: account.KeyVersion.BindingID, AuthSeq: account.KeyVersion.VaultVersion}
	key := fmt.Sprintf("agent-key.used:%s:%s:%d", owner, machine, m.Epoch)
	if err = s.notify(ctx, owner, identity, key); err != nil {
		return err
	}
	_, err = s.repo.MarkNotified(ctx, machine, owner, m.Epoch)
	return err
}
func (a *App) observeAgentKeyFacts(machine string, agents []wire.AgentInfo) {
	if a.agentKeys == nil {
		return
	}
	owner, ok, err := lookupMachineOwner(a.authn, machine)
	if err != nil || !ok {
		return
	}
	for _, info := range agents {
		if isDSHVendor(info.Vendor) || isDSHVendor(info.Name) {
			if a.agentKeys.stateChanged != nil {
				a.agentKeys.stateChanged(owner)
			}
			return
		}
	}
}
func (a *App) emitAgentKeyUsed(ctx context.Context, owner string, identity wire.AgentRuntimeKeyIdentity, key string) error {
	machine := identity.MachineID
	name := machine
	if m, ok := a.registry.Get(machine); ok {
		name = m.DisplayName
		if name == "" {
			name = m.Hostname
		}
		if name == "" {
			name = machine
		}
	}
	if !a.notifyEnabled() {
		return errAgentKeyNotFound
	}
	n, inserted, err := a.notify.Emit(ctx, notify.EmitInput{AccountID: owner, Type: notify.TypeAgentKeyMachineUsed, Category: notify.CategorySession, DedupeKey: key,
		Payload: jsonx.Must(map[string]any{"machineId": machine, "machineName": name, "machineEpoch": identity.MachineEpoch, "bindingId": identity.BindingID, "authSeq": identity.AuthSeq}),
	})
	if err != nil {
		return err
	}
	if inserted && n != nil {
		a.PushNew(owner, n)
		a.RefreshUnread(ctx, owner)
	}
	return nil
}
