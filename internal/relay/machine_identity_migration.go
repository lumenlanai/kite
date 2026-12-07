package relay

import (
	"context"
	"fmt"
)

// migrateMachineIdentityContract resumes each auto-committing DDL separately
// and verifies its physical shape before recording the migration.
func (p *MySQLStore) migrateMachineIdentityContract(ctx context.Context, name string, recorded bool) error {
	body, err := migrationFS.ReadFile("migrations/" + name)
	if err != nil {
		return err
	}
	stmts := splitSQLStatements(string(body))
	if len(stmts) != 3 {
		return fmt.Errorf("migration %s: expected three statements", name)
	}
	p.ddlLockWaitSeconds.Store(migrateDDLLockWaitSeconds())
	defer p.ddlLockWaitSeconds.Store(0)
	var tableCount int
	if err := p.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='machine_id_aliases'`).Scan(&tableCount); err != nil {
		return err
	}
	if tableCount == 0 && recorded {
		return fmt.Errorf("migration %s: alias table is missing", name)
	}
	if tableCount == 0 {
		if _, err = p.ddlExec(ctx, stmts[0]); err != nil {
			return fmt.Errorf("migration %s alias table: %w", name, err)
		}
	}
	for _, col := range []struct {
		table, name, typ string
		nullable         bool
		defaultValue     *string
		stmt             int
	}{
		{"machine_id_aliases", "old_id", "varchar(191)", false, nil, 0},
		{"machine_id_aliases", "new_id", "varchar(191)", false, nil, 0},
		{"machine_id_aliases", "owner", "varchar(191)", false, nil, 0},
		{"machine_id_aliases", "decision_id", "varchar(64)", false, nil, 0},
		{"machine_id_aliases", "created_at", "datetime(6)", false, nil, 0},
		{"machines", "retired_at", "datetime(6)", true, nil, 1},
		{"sessions", "archive_machine_id", "varchar(191)", false, new(string), 2},
	} {
		present, def, err := p.inspectColumn(ctx, col.table, col.name)
		if err != nil {
			return fmt.Errorf("migration %s inspect %s.%s: %w", name, col.table, col.name, err)
		}
		if !present && !recorded && col.stmt != 0 {
			if _, err = p.ddlExec(ctx, stmts[col.stmt]); err != nil {
				return fmt.Errorf("migration %s add %s.%s: %w", name, col.table, col.name, err)
			}
			present, def, err = p.inspectColumn(ctx, col.table, col.name)
			if err != nil {
				return err
			}
		}
		if !present || !exactColumn(def, col.typ, col.nullable) || (col.defaultValue != nil && (!def.defaultVal.Valid || def.defaultVal.String != *col.defaultValue)) {
			return fmt.Errorf("migration %s schema mismatch at %s.%s", name, col.table, col.name)
		}
	}
	for _, index := range []struct {
		name   string
		cols   []string
		unique bool
	}{
		{"PRIMARY", []string{"old_id"}, true}, {"idx_alias_new", []string{"new_id"}, false},
	} {
		present, exact, _, err := p.inspectIndex(ctx, "machine_id_aliases", index.name, index.cols, index.unique)
		if err != nil {
			return err
		}
		if !present || !exact {
			return fmt.Errorf("migration %s index mismatch: %s", name, index.name)
		}
	}
	var engine, collation string
	if err := p.db.QueryRowContext(ctx, `SELECT ENGINE,TABLE_COLLATION FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='machine_id_aliases'`).Scan(&engine, &collation); err != nil {
		return err
	}
	if engine != "InnoDB" || collation != "utf8mb4_bin" {
		return fmt.Errorf("migration %s alias table engine or collation mismatch", name)
	}
	if recorded {
		return nil
	}
	if _, err := p.db.ExecContext(ctx, `INSERT INTO schema_migrations(version) VALUES(?)`, name); err != nil {
		return fmt.Errorf("record migration %s: %w", name, err)
	}
	return nil
}
