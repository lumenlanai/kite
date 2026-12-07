package relay

import (
	"context"
	"fmt"
)

const actionLaneContractMigration = "0170_action_lane_contract.sql"

// MySQL commits each ALTER separately. Inspect both columns before recording the
// migration so a restart can finish a partial apply without duplicate-column DDL.
func (p *MySQLStore) migrateActionLaneContract(ctx context.Context, recorded bool) error {
	for _, item := range [][2]string{{"agent_task_lanes", "contract_json"}, {"agent_tasks", "governance_json"}} {
		present, column, err := p.inspectColumn(ctx, item[0], item[1])
		if err != nil {
			return err
		}
		if present {
			if !exactColumn(column, "json", true) {
				return fmt.Errorf("migration %s: unexpected %s.%s schema", actionLaneContractMigration, item[0], item[1])
			}
			continue
		}
		if recorded {
			return fmt.Errorf("migration %s: missing %s.%s", actionLaneContractMigration, item[0], item[1])
		}
		// Identifiers come solely from the fixed two-entry schema above.
		if _, err = p.db.ExecContext(ctx, "ALTER TABLE "+item[0]+" ADD COLUMN "+item[1]+" JSON NULL"); err != nil {
			return err
		}
	}
	// An older writer can add flat-only lanes during rollback. Repeat at startup,
	// preserving every existing contract; never repair state in a read function.
	if _, err := p.db.ExecContext(ctx, `UPDATE agent_task_lanes
 SET contract_json=JSON_OBJECT('planned', JSON_OBJECT('agent', agent, 'model', model, 'effort', effort))
 WHERE contract_json IS NULL AND (agent<>'' OR model<>'' OR effort<>'')`); err != nil {
		return err
	}
	if !recorded {
		_, err := p.db.ExecContext(ctx, `INSERT IGNORE INTO schema_migrations(version) VALUES (?)`, actionLaneContractMigration)
		return err
	}
	return nil
}
