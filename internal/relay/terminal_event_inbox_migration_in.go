package relay

import (
	"context"
	"fmt"
)

// Keep 0236 restartable across its two auto-committing ALTERs. Shape recognition
// remains in terminal_event_inbox_schema_in.go; the generic executor stays strict.
func (p *MySQLStore) migrateTerminalInboxEpochIN(ctx context.Context, recorded bool) error {
	p.ddlLockWaitSeconds.Store(migrateDDLLockWaitSeconds())
	defer p.ddlLockWaitSeconds.Store(0)
	for _, table := range []string{"terminal_event_inbox", "terminal_event_tombstones"} {
		present, def, err := p.inspectColumn(ctx, table, "outbox_epoch")
		if err != nil {
			return err
		}
		if present && !terminalInboxEpochColumnIN(def) {
			return fmt.Errorf("migration %s found incompatible %s.outbox_epoch", terminalInboxEpochMigrationIN, table)
		}
	}
	body, err := migrationFS.ReadFile("migrations/" + terminalInboxEpochMigrationIN)
	if err != nil {
		return err
	}
	return p.migrateAddingColumns(ctx, terminalInboxEpochMigrationIN, string(body), recorded)
}
