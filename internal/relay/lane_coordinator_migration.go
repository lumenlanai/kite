package relay

import (
	"context"
	"fmt"
)

const laneCoordinatorMigration = "0233_lane_coordinator.sql"

func (p *MySQLStore) migrateLaneCoordinator(ctx context.Context, recorded bool) error {
	body, err := migrationFS.ReadFile("migrations/" + laneCoordinatorMigration)
	if err != nil {
		return err
	}
	statements := splitSQLStatements(string(body))
	if len(statements) != 2 {
		return fmt.Errorf("invalid %s", laneCoordinatorMigration)
	}
	for i, column := range []string{"lane_role", "coordinator_lane"} {
		present, def, err := p.inspectColumn(ctx, "agent_task_lanes", column)
		if err != nil {
			return err
		}
		if present && (!exactColumn(def, []string{"varchar(32)", "varchar(64)"}[i], false) || !def.defaultVal.Valid || def.defaultVal.String != "") {
			return fmt.Errorf("migration %s column %s mismatch", laneCoordinatorMigration, column)
		}
		if !present {
			if recorded {
				return fmt.Errorf("migration %s missing %s", laneCoordinatorMigration, column)
			}
			if err := p.auditIndexDDL(ctx, statements[i]); err != nil {
				return err
			}
		}
	}
	if !recorded {
		return p.recordMigrationConcurrentSafe(ctx, laneCoordinatorMigration)
	}
	return nil
}
