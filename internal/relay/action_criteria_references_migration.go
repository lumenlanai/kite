package relay

import (
	"context"
	"encoding/json"
	"fmt"
)

const actionCriteriaRefsMigration = "0177_action_criteria_references.sql"

// Existing project bindings projected the whole milestone, including criteria
// added later. A persisted wildcard retains precisely that historical scope;
// new imports enumerate codes. This backfill runs only at startup, not on reads.
func (p *MySQLStore) migrateActionCriteriaRefs(ctx context.Context) error {
	body, err := migrationFS.ReadFile("migrations/" + actionCriteriaRefsMigration)
	if err != nil {
		return err
	}
	stmts := splitSQLStatements(string(body))
	if len(stmts) != 2 {
		return fmt.Errorf("invalid criteria migration")
	}
	present, column, err := p.inspectColumn(ctx, "agent_task_criteria", "handoff_json")
	if err != nil {
		return err
	}
	var recorded bool
	if err = p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=?)`, actionCriteriaRefsMigration).Scan(&recorded); err != nil {
		return err
	}
	if recorded && !present {
		return fmt.Errorf("recorded criteria migration is missing handoff_json")
	}
	if present && !exactColumn(column, "json", true) {
		return fmt.Errorf("unexpected criterion handoff schema")
	}
	if !present {
		if _, err = p.db.ExecContext(ctx, stmts[0]); err != nil {
			return err
		}
	}
	after := ""
	for {
		rows, err := p.db.QueryContext(ctx, stmts[1], after)
		if err != nil {
			return err
		}
		type row struct{ id, raw string }
		page := []row{}
		for rows.Next() {
			var r row
			if err = rows.Scan(&r.id, &r.raw); err != nil {
				_ = rows.Close()
				return err
			}
			page = append(page, r)
		}
		err = rows.Err()
		closeErr := rows.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if len(page) == 0 {
			break
		}
		for _, r := range page {
			var g struct {
				Binding ActionBinding `json:"binding"`
			}
			if err = json.Unmarshal([]byte(r.raw), &g); err != nil {
				return err
			}
			refs := []ActionCriterionRef{}
			for _, project := range g.Binding.Projects {
				for _, id := range project.MilestoneIDs {
					refs = append(refs, ActionCriterionRef{ProjectID: project.RobinProjectID, MilestoneID: id, Code: "*"})
				}
			}
			encoded, err := json.Marshal(refs)
			if err != nil {
				return err
			}
			if _, err = p.db.ExecContext(ctx, `UPDATE agent_tasks SET governance_json=JSON_SET(governance_json,'$.criterionRefs',CAST(? AS JSON)) WHERE id=? AND governance_json=CAST(? AS JSON)`, string(encoded), r.id, r.raw); err != nil {
				return err
			}
		}
		after = page[len(page)-1].id
	}
	_, err = p.db.ExecContext(ctx, `INSERT IGNORE INTO schema_migrations(version) VALUES(?)`, actionCriteriaRefsMigration)
	return err
}
