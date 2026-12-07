package relay

import (
	"context"
	"fmt"
)

const actionProjectBindingsMigration = "0176_action_project_bindings.sql"

// Convert at startup, never on a read. Repeat for rows written during rollback;
// the refs and project set move atomically, and a failed startup can retry.
func (p *MySQLStore) migrateActionProjectBindings(ctx context.Context) error {
	body, err := migrationFS.ReadFile("migrations/" + actionProjectBindingsMigration)
	if err != nil {
		return err
	}
	// A plain consistent read must precede the transaction: INSERT SELECT
	// takes row locks even when every stored binding is already converted.
	var legacy bool
	if err := p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_tasks
		WHERE JSON_CONTAINS_PATH(governance_json,'one','$.binding.mode')=1)`).Scan(&legacy); err != nil {
		return fmt.Errorf("inspect legacy project bindings: %w", err)
	}
	if !legacy {
		_, err := p.db.ExecContext(ctx, `INSERT IGNORE INTO schema_migrations(version) VALUES(?)`, actionProjectBindingsMigration)
		return err
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range splitSQLStatements(string(body)) {
		if _, err = tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migrate project bindings: %w", err)
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT IGNORE INTO schema_migrations(version) VALUES(?)`, actionProjectBindingsMigration); err != nil {
		return err
	}
	return tx.Commit()
}
