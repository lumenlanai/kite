package relay

import (
	"context"
	"errors"
	"fmt"
)

const restartPendingMigration = "0199_restart_audit_pending.sql"

func restartPendingIndexes() []mysqlExpectedIndex {
	return []mysqlExpectedIndex{
		{name: "idx_restart_audit_pending", columns: []string{"audit_pending", "created_at", "receipt_key"}},
		{name: "idx_restart_machine_audit_pending", columns: []string{"machine_id", "audit_pending", "created_at", "receipt_key"}},
	}
}

// The existing migration-wide named lock protects add/backfill/index/ledger.
// Partial unrecorded DDL resumes; recorded physical drift fails closed.
func (p *MySQLStore) migrateRestartPending(ctx context.Context, recorded bool) error {
	body, err := migrationFS.ReadFile("migrations/" + restartPendingMigration)
	if err != nil {
		return err
	}
	statements := splitSQLStatements(string(body))
	if len(statements) != 4 {
		return errors.New("restart pending migration must have four statements")
	}
	present, def, err := p.inspectColumn(ctx, "restart_receipts", "audit_pending")
	if err != nil {
		return err
	}
	if present && (!exactColumn(def, "tinyint", false) || !def.defaultVal.Valid || def.defaultVal.String != "0") {
		return fmt.Errorf("migration %s audit_pending schema mismatch", restartPendingMigration)
	}
	if !present {
		if recorded {
			return fmt.Errorf("migration %s missing audit_pending", restartPendingMigration)
		}
		if err = p.auditIndexDDL(ctx, statements[0]); err != nil {
			return err
		}
	}
	// Never repair data silently on a recorded migration. Unrecorded backfill is
	// repeatable after a DDL/commit interruption, before any new process is ready.
	if !recorded {
		if err = p.auditIndexDDL(ctx, statements[1]); err != nil {
			return err
		}
	}
	for i, index := range restartPendingIndexes() {
		present, exact, _, err := p.inspectIndex(ctx, "restart_receipts", index.name, index.columns, index.unique)
		if err != nil {
			return err
		}
		if present && !exact || recorded && !present {
			return fmt.Errorf("migration %s index %s schema mismatch", restartPendingMigration, index.name)
		}
		if !present {
			if err = p.auditIndexDDL(ctx, statements[i+2]); err != nil {
				return err
			}
		}
	}
	if _, exact, _, err := p.restartReceiptTableSchema(ctx); err != nil {
		return err
	} else if !exact {
		return errors.New("restart pending migration physical schema mismatch")
	}
	if !recorded {
		return p.recordMigrationConcurrentSafe(ctx, restartPendingMigration)
	}
	return nil
}
