package relay

import (
	"context"
)

type agentKeyResult struct {
	UIRow   int      `json:"uiRow"`
	Code    string   `json:"code"`
	Actions []string `json:"actions"`
}

func (a *App) enrichAgentKeyMachine(owner string, m *Machine) {
	managed := a.containerSessions != nil && a.containerSessions.UsesManagedContainerChannel(context.Background(), owner, m.ID, m.ContainerID)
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
			if a.agentKeys == nil || owner == "" {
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
		for _, info := range m.ReportedAgents {
			if isDSHVendor(info.Vendor) || isDSHVendor(info.Name) {
				view.ModelsReadState, view.ModelsReadReason = modelsReadState(info, len(info.Models) > 0)
				break
			}
		}
		a.applyReadinessAgentView(m.ID, view)
	}
}
