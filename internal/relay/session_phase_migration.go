package relay

import (
	"context"
	"database/sql"
	"fmt"
)

const sessionPhaseMigration = "0246_session_phase.sql"

// The empty sentinel makes the data backfill resumable after MySQL's implicit
// DDL commit, without overwriting a phase already written by a newer relay.
func (p *MySQLStore) migrateSessionPhase(ctx context.Context, recorded bool) error {
	steps := []closureDDLStep{
		{table: "sessions", name: "phase", columnType: "varchar(16)", defaultVal: sql.NullString{String: "", Valid: true}, clause: "ADD COLUMN phase VARCHAR(16) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
		{table: "sessions", name: "phase_run_id", columnType: "varchar(64)", defaultVal: sql.NullString{String: "", Valid: true}, clause: "ADD COLUMN phase_run_id VARCHAR(64) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
		{table: "sessions", name: "phase_legacy", columnType: "tinyint(1)", defaultVal: sql.NullString{String: "1", Valid: true}, clause: "ADD COLUMN phase_legacy BOOLEAN NOT NULL DEFAULT 1, ALGORITHM=INSTANT"},
		{table: "sessions", name: "phase_generation", columnType: "varchar(191)", defaultVal: sql.NullString{String: "", Valid: true}, clause: "ADD COLUMN phase_generation VARCHAR(191) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
		{table: "sessions", name: "phase_failure_json", columnType: "json", nullable: true, clause: "ADD COLUMN phase_failure_json JSON NULL, ALGORITHM=INSTANT"},
		{table: "sessions", name: "phase_wait_started_at", columnType: "datetime(6)", nullable: true, clause: "ADD COLUMN phase_wait_started_at DATETIME(6) NULL, ALGORITHM=INSTANT"},
		{table: "sessions", name: "phase_wait_notified_at", columnType: "datetime(6)", nullable: true, clause: "ADD COLUMN phase_wait_notified_at DATETIME(6) NULL, ALGORITHM=INSTANT"},
	}
	if err := p.migrateClosureDDL(ctx, sessionPhaseMigration, steps, recorded); err != nil {
		return err
	}
	if recorded {
		return nil
	}
	body, err := migrationFS.ReadFile("migrations/" + sessionPhaseMigration)
	if err != nil {
		return err
	}
	statements := splitSQLStatements(string(body))
	if len(statements) != len(steps)+1 {
		return fmt.Errorf("migration %s: expected DDL and backfill", sessionPhaseMigration)
	}
	if _, err := p.db.ExecContext(ctx, statements[len(steps)]); err != nil {
		return fmt.Errorf("backfill migration %s: %w", sessionPhaseMigration, err)
	}
	if _, err := p.db.ExecContext(ctx, `INSERT INTO schema_migrations(version) VALUES(?)`, sessionPhaseMigration); err != nil {
		return fmt.Errorf("record migration %s: %w", sessionPhaseMigration, err)
	}
	return nil
}
