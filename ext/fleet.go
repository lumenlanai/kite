package ext

import (
	"time"

	"github.com/lumenlanai/kite/wire"
)

// AgentInfo is the capability information edition services read from a registered machine.
type AgentInfo struct {
	Name                    string
	Vendor                  string
	Version                 string
	Installed               bool
	InstallState            string `json:"-"`
	InstallSource           string `json:"-"`
	AccountStatus           wire.AgentAccountStatus
	Features                map[string]string
	Caps                    *wire.AgentCaps `json:"caps,omitempty"`
	RuntimeGuardUnavailable bool
}

// Machine is a read-only projection of the registered machine for edition services.
type Machine struct {
	ID             string
	DisplayName    string
	Hostname       string
	OS             string
	DeviceKind     string
	ContainerID    string
	DaemonBuildRef string
	Online         bool
	Retired        bool
	LastSeen       time.Time
	Agents         []AgentInfo
	ReportedAgents []AgentInfo
}

type FleetReader interface {
	GetMachine(id string) (Machine, bool)
	ListMachines() []Machine
	OfflineSinceOf(id string) time.Time
}
