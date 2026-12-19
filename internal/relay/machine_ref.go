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

func (a *App) machineMergedAway(ctx context.Context, id string) (bool, error) {
	if a.agentAuth == nil || a.agentAuth.db == nil {
		return false, nil
	}
	var found int
	err := a.agentAuth.db.QueryRowContext(ctx, `SELECT 1 FROM machine_id_aliases WHERE old_id=? LIMIT 1`, id).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func machineLineageTx(ctx context.Context, tx *sql.Tx, id string) ([]string, error) {
	aliases, err := readIDList(ctx, tx, `SELECT old_id FROM machine_id_aliases WHERE new_id=? ORDER BY old_id`, id)
	return append(aliases, id), err
}

// machineTerminalTx resolves a machine to the end of its merge lineage. Merges
// flatten aliases (A→C, B→C), so one hop reaches the end for any owner.
func machineTerminalTx(ctx context.Context, q queryRower, id string) (string, error) {
	var target string
	err := q.QueryRowContext(ctx, `SELECT new_id FROM machine_id_aliases WHERE old_id=?`, id).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	return target, err
}

func readIDList(ctx context.Context, q queryer, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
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
