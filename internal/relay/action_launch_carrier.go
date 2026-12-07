package relay

import (
	"errors"
	"path"
	"strings"
)

// appLaunchCarrier validates the caller's explicit host before default filling.
// TierResolved is server-owned: a concrete tuple must not be filled from defaults.
func appLaunchCarrier(p actionStartParams) (actionStartParams, []string, error) {
	tier := strings.TrimSpace(p.Tier)
	agent, model, effort := strings.TrimSpace(p.Agent), strings.TrimSpace(p.Model), strings.TrimSpace(p.Effort)
	if tier != "" && (agent != "" || model != "" || effort != "") {
		return p, nil, errors.New("host_carrier_conflict")
	}
	missing := []string{}
	if strings.TrimSpace(p.MachineID) == "" {
		missing = append(missing, "machineId")
	}
	if strings.TrimSpace(p.Workspace) == "" || !path.IsAbs(p.Workspace) {
		missing = append(missing, "workspace")
	}
	if tier == "" {
		if agent == "" {
			missing = append(missing, "agent")
		}
		if model == "" {
			missing = append(missing, "model")
		}
		if effort == "" {
			missing = append(missing, "effort")
		}
	}
	if len(missing) > 0 {
		return p, missing, errors.New("host_carrier_required")
	}
	p.Tier, p.Agent, p.Model, p.Effort = tier, agent, model, effort
	if tier == "" {
		p.TierResolved = true
	}
	return p, nil, nil
}
