package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// machineRefResult separates a direct machine from a same-owner alias. An
// absent or other-owner machine is deliberately indistinguishable.
type machineRefResult struct {
	Status string
	ID     string
	Via    string
}

// resolveMachineRef reads at most one alias. Aliases never authenticate a
// daemon or change the origin of an in-flight request.
func (a *App) resolveMachineRef(ctx context.Context, owner, ref string) (machineRefResult, error) {
	if strings.TrimSpace(owner) == "" || strings.TrimSpace(ref) == "" {
		return machineRefResult{Status: "not_found"}, nil
	}
	if a.agentAuth == nil || a.agentAuth.db == nil {
		return machineRefResult{}, errors.New(MachineIdentityRequestUnavailable)
	}
	db := a.agentAuth.db
	var target string
	err := db.QueryRowContext(ctx, `SELECT new_id FROM machine_id_aliases WHERE old_id=? AND owner=?`, ref, owner).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		target = ref
	} else if err != nil {
		return machineRefResult{}, err
	}
	visible, err := a.machineRefVisibleCA1(ctx, owner, target)
	if err != nil {
		return machineRefResult{}, err
	}
	if !visible {
		return machineRefResult{Status: "not_found"}, nil
	}
	if target != ref {
		return machineRefResult{Status: "routed", ID: target, Via: ref}, nil
	}
	return machineRefResult{Status: "active", ID: target}, nil
}
