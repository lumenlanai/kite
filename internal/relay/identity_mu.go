package relay

import "errors"

var errIdentityMachineOnline = errors.New(MachineIdentityMachineOnline)

// withIdentityChange serializes an identity change with daemon admission.
// The replay check runs before offline checks, because a completed merge has
// already removed its source. Lock and offline sets intentionally differ: an
// online merge destination is allowed but its lifecycle stripe must be held.
// Callers must enter without an ingress gate or machine/session stripe held.
func (a *App) withIdentityChange(lockIDs, offlineIDs []string, replay func() (bool, error), change func() error) error {
	a.identityMu.Lock()
	defer a.identityMu.Unlock()
	if replay != nil {
		done, err := replay()
		if err != nil || done {
			return err
		}
	}
	for _, id := range offlineIDs {
		if !a.machineAuthoritativelyOffline(id) {
			return errIdentityMachineOnline
		}
	}
	unlock := a.lockMachineLifecycles(lockIDs)
	defer unlock()
	return change()
}
