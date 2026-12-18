package relay

import (
	"context"
	"time"
)

type agentKeyResult struct {
	UIRow   int      `json:"uiRow"`
	Code    string   `json:"code"`
	Actions []string `json:"actions"`
}

func (a *App) enrichAgentKeyMachine(owner string, m *Machine) {
	var managed bool
	if a.containerSessions != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		managed = a.containerSessions.UsesManagedContainerChannel(ctx, owner, m.ID, m.ContainerID)
		cancel()
	}
	for i := range m.SupportedAgents {
		view := &m.SupportedAgents[i]
		oneShot := a.vendorOneShotOn(m.ID, view.Vendor)
		view.OneShot = &oneShot
		if !isDSHVendor(view.Vendor) {
			continue
		}
		if managed {
			view.KeySupport = nil
			view.KeyResult = &agentKeyResult{Code: "none_needed", Actions: []string{}}
		} else {
			if a.agentKeys == nil || owner == "" || view.Detection == AgentDetectionNotProbed {
				continue
			}
			support, err := a.agentKeySupport(context.Background(), owner)
			if err != nil {
				continue
			}
			result := projectAgentKey(support.AgentKey.Account, a.agentKeyMachine(*m), support.AgentKey.Actions)
			view.KeySupport = &support
			view.KeyResult = &result
		}
		if !view.modelCatalogProjected {
			a.applyReadinessAgentView(m.ID, view)
		}
	}
}
