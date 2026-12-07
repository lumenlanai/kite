package relay

import (
	"context"
	"fmt"
	"strings"
)

const notifyForwardingMigrationName = "0138_notify_forwarding.sql"

func notifyForwardingSchemaError(object string) error {
	return fmt.Errorf("migration %s physical schema mismatch at %s; repair after backup by comparing migrations/%s and applying only the missing additive DDL, then rerun --migrate-only; do not delete the recorded ledger", notifyForwardingMigrationName, object, notifyForwardingMigrationName)
}

func (p *MySQLStore) requireNotifyForwardingTables(ctx context.Context) error {
	for _, table := range []string{"notify_forward_outbox", "notify_legacy_state", "notify_proxy_cursors", "notify_proxy_receipts", "notify_legacy_cursors", "notify_announcement_deliveries", "notify_import_payloads", "notify_business_notifications"} {
		var present bool
		if err := p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name=?)`, table).Scan(&present); err != nil {
			return err
		}
		if !present {
			return notifyForwardingSchemaError(table)
		}
	}
	return nil
}
func (p *MySQLStore) requireExactNotifyForwardingBusiness(ctx context.Context) error {
	if err := p.requireNotifyForwardingTables(ctx); err != nil {
		return err
	}
	present, def, err := p.inspectColumn(ctx, "notify_business_notifications", "notification_read_at")
	if err != nil {
		return err
	}
	if !present || !exactColumn(def, "datetime(6)", true) || def.defaultVal.Valid {
		return notifyForwardingSchemaError("notify_business_notifications.notification_read_at")
	}
	for name, column := range map[string]string{"notify_business_created": "created_at", "notify_business_read": "notification_read_at"} {
		present, exact, _, err := p.inspectIndex(ctx, "notify_business_notifications", name, []string{column}, false)
		if err != nil {
			return err
		}
		if !present || !exact {
			return notifyForwardingSchemaError("notify_business_notifications." + name)
		}
	}
	return nil
}

// MySQL commits DDL before its ledger receipt. Reconstruct missing additive
// objects only for an unrecorded migration; recorded drift always fails closed.
func (p *MySQLStore) migrateNotifyForwarding(ctx context.Context, name, body string, recorded bool) error {
	if recorded {
		return p.requireExactNotifyForwardingBusiness(ctx)
	}
	statements := splitSQLStatements(body)
	if len(statements) == 0 || !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(statements[len(statements)-1])), "ALTER TABLE NOTIFY_BUSINESS_NOTIFICATIONS ") {
		return fmt.Errorf("migration %s unexpected DDL", name)
	}
	for _, statement := range statements[:len(statements)-1] {
		if _, err := p.db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("exec migration %s: %w", name, err)
		}
	}
	present, def, err := p.inspectColumn(ctx, "notify_business_notifications", "notification_read_at")
	if err != nil {
		return err
	}
	if present {
		if !exactColumn(def, "datetime(6)", true) || def.defaultVal.Valid {
			return notifyForwardingSchemaError("notify_business_notifications.notification_read_at")
		}
	} else if _, err = p.db.ExecContext(ctx, `ALTER TABLE notify_business_notifications ADD COLUMN notification_read_at DATETIME(6) NULL`); err != nil {
		present, def, inspectErr := p.inspectColumn(ctx, "notify_business_notifications", "notification_read_at")
		if inspectErr != nil || !present || !exactColumn(def, "datetime(6)", true) || def.defaultVal.Valid {
			return fmt.Errorf("exec migration %s: %w", name, err)
		}
	}
	for index, column := range map[string]string{"notify_business_created": "created_at", "notify_business_read": "notification_read_at"} {
		present, exact, _, err := p.inspectIndex(ctx, "notify_business_notifications", index, []string{column}, false)
		if err != nil {
			return err
		}
		if present {
			if !exact {
				return notifyForwardingSchemaError("notify_business_notifications." + index)
			}
			continue
		}
		if _, err = p.db.ExecContext(ctx, "ALTER TABLE notify_business_notifications ADD INDEX "+index+" ("+column+")"); err != nil {
			present, exact, _, inspectErr := p.inspectIndex(ctx, "notify_business_notifications", index, []string{column}, false)
			if inspectErr != nil || !present || !exact {
				return fmt.Errorf("exec migration %s: %w", name, err)
			}
		}
	}
	if err := p.requireExactNotifyForwardingBusiness(ctx); err != nil {
		return err
	}
	if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
		return err
	}
	return p.requireExactNotifyForwardingBusiness(ctx)
}
