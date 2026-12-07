package ext

// MachineToken is the machine identity projected from a verified credential.
type MachineToken struct {
	MachineID string
}

// Authn provides the checked machine-credential operations used by plugins.
type Authn interface {
	Verify(token string) (MachineToken, error)
	LookupMachineOwner(machineID string) (owner string, owned bool, err error)
	LookupMachineTokens() ([]MachineToken, error)
	RemoveMachineTokens(machineID string) (bool, error)
	RevokeMachineTokens(machineID string) (bool, error)
}
