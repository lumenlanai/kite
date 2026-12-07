package relay

import (
	"context"
	"fmt"
)

const terminalInboxEpochMigrationIN = "0236_terminal_outbox_epoch.sql"
const terminalInboxEpochKeyMigrationIN = "0237_terminal_inbox_epoch_unique.sql"

// Accept only the explicitly planned 0236 column; all other extensions stay closed.
func terminalInboxEpochColumnIN(def mysqlColumnDefinition) bool {
	return def.name == "outbox_epoch" && exactColumn(def, "varchar(32)", false) && def.defaultVal.Valid && def.defaultVal.String == ""
}

// Each binary enforces its known migrations. The rollback mirror does not embed
// 0236/0237, and retains its original legacy-schema startup contract.
func (p *MySQLStore) terminalInboxSchemaRequirementsIN(ctx context.Context) (bool, bool, error) {
	names, err := embeddedMigrationNames()
	if err != nil {
		return false, false, err
	}
	knownEpoch, knownKey := false, false
	for _, name := range names {
		knownEpoch = knownEpoch || name == terminalInboxEpochMigrationIN
		knownKey = knownKey || name == terminalInboxEpochKeyMigrationIN
	}
	if !knownEpoch && !knownKey {
		return false, false, nil
	}
	applied, err := p.appliedMigrationNames(ctx)
	if err != nil {
		return false, false, err
	}
	epoch, key := false, false
	for _, name := range applied {
		epoch = epoch || knownEpoch && name == terminalInboxEpochMigrationIN
		key = key || knownKey && name == terminalInboxEpochKeyMigrationIN
	}
	if key && !epoch {
		return false, false, fmt.Errorf("%s recorded without %s", terminalInboxEpochKeyMigrationIN, terminalInboxEpochMigrationIN)
	}
	return epoch, key, nil
}

// Before 0237 is recorded both key shapes are valid; afterwards only its exact
// four-column key is valid. Recorded 0236 never permits a missing epoch column.
func (p *MySQLStore) inspectTerminalInboxIndexIN(ctx context.Context, table, name string, columns []string, unique bool) (bool, bool, string, error) {
	present, exact, got, err := p.inspectIndex(ctx, table, name, columns, unique)
	if err != nil || !present || name != "uniq_terminal_inbox_session_seq" {
		return present, exact, got, err
	}
	requireEpoch, requireKey, err := p.terminalInboxSchemaRequirementsIN(ctx)
	if err != nil {
		return present, false, "", err
	}
	hasEpoch, def, err := p.inspectColumn(ctx, table, "outbox_epoch")
	if err != nil {
		return present, false, "", err
	}
	validEpoch := hasEpoch && terminalInboxEpochColumnIN(def)
	if requireEpoch && !validEpoch {
		return present, false, "0236 recorded but epoch column is not exact", nil
	}
	if !requireKey && exact {
		return present, true, got, nil
	}
	if !validEpoch {
		return present, false, got, nil
	}
	return p.inspectIndex(ctx, table, name, []string{"machine_id", "session_id", "outbox_epoch", "session_seq"}, true)
}
