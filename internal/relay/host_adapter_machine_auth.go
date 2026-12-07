package relay

import "github.com/lumenlanai/kite/ext"

type hostMachineAuth struct{ authn Authn }

func (h hostIdentity) Authn() ext.Authn { return hostMachineAuth{h.a.authn} }

func (h hostMachineAuth) Verify(token string) (ext.MachineToken, error) {
	verified, err := h.authn.Verify(token)
	return ext.MachineToken{MachineID: verified.MachineID}, err
}

func (h hostMachineAuth) LookupMachineOwner(machineID string) (string, bool, error) {
	return lookupMachineOwner(h.authn, machineID)
}

func (h hostMachineAuth) LookupMachineTokens() ([]ext.MachineToken, error) {
	rows, err := lookupMachineTokens(h.authn)
	if err != nil || rows == nil {
		return nil, err
	}
	machines := make([]ext.MachineToken, 0, len(rows))
	for _, row := range rows {
		machines = append(machines, ext.MachineToken{MachineID: row.MachineID})
	}
	return machines, nil
}

func (h hostMachineAuth) RemoveMachineTokens(machineID string) (bool, error) {
	return removeMachineTokens(h.authn, machineID)
}

func (h hostMachineAuth) RevokeMachineTokens(machineID string) (bool, error) {
	return revokeMachineTokens(h.authn, machineID)
}

func (hostIdentity) LookupMachineOwner(authn ext.Authn, machineID string) (string, bool, error) {
	return authn.LookupMachineOwner(machineID)
}

func (hostIdentity) LookupMachineTokens(authn ext.Authn) ([]ext.MachineToken, error) {
	return authn.LookupMachineTokens()
}

func (hostIdentity) RemoveMachineTokens(authn ext.Authn, machineID string) (bool, error) {
	return authn.RemoveMachineTokens(machineID)
}

func (hostIdentity) RevokeMachineTokens(authn ext.Authn, machineID string) (bool, error) {
	return authn.RevokeMachineTokens(machineID)
}
