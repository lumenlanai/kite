package relay

import (
	"github.com/lumenlanai/kite/wire"
)

func machineHasInstalledAgent(machine Machine, agent string) bool {
	agents := machine.ReportedAgents
	if len(agents) == 0 {
		agents = machine.Agents
	}
	for _, info := range agents {
		vendor := info.Vendor
		if vendor == "" {
			vendor = info.Name
		}
		if agentRuntimeUsable(info) && (info.Name == agent || wire.VendorOf(vendor) == wire.VendorOf(agent)) {
			return true
		}
	}
	return false
}
