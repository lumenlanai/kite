package relay

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"github.com/lumenlanai/kite/relay/schedule"

	"go.uber.org/zap"

	mysqldriver "github.com/go-sql-driver/mysql"
)

const auditOwnerIndexesMigration = "0167_audit_owner_indexes.sql"

func (p *MySQLStore) migrateAuditOwnerIndexes(ctx context.Context, recorded bool) error {
	for _, index := range []struct {
		table   string
		name    string
		columns []string
	}{
		{"audit_log", "idx_audit_actor_at", []string{"actor", "at", "id"}},
		{"audit_log", "idx_audit_machine_at", []string{"machine_id", "at", "id"}},
		{"delegated_task", "idx_deltask_owner_updated", []string{"owner", "updated_at", "id"}},
	} {
		present, exact, _, err := p.inspectIndex(ctx, index.table, index.name, index.columns, false)
		if err != nil {
			return err
		}
		if present && exact {
			continue
		}
		if present || recorded {
			return fmt.Errorf("migration %s physical index mismatch: %s", auditOwnerIndexesMigration, index.name)
		}
		err = p.auditIndexDDL(ctx, "ALTER TABLE "+index.table+" ADD INDEX "+index.name+" ("+strings.Join(index.columns, ",")+"), ALGORITHM=INPLACE, LOCK=NONE")
		if err != nil {
			var mysqlErr *mysqldriver.MySQLError
			if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1061 {
				return err
			}
			present, exact, _, inspectErr := p.inspectIndex(ctx, index.table, index.name, index.columns, false)
			if inspectErr != nil || !present || !exact {
				return err
			}
		}
	}
	if !recorded {
		return p.recordMigrationConcurrentSafe(ctx, auditOwnerIndexesMigration)
	}
	return nil
}

// Online ADD INDEX still needs metadata locks at its boundaries. Bound the MDL
// wait on a dedicated session and discard it so the setting cannot leak to callers.
func (p *MySQLStore) auditIndexDDL(ctx context.Context, statement string) error {
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }()
	if _, err := conn.ExecContext(ctx, "SET SESSION lock_wait_timeout=5"); err != nil {
		return err
	}

	attempt := 0
	return schedule.Retry(ctx, "sb.audit.index", schedule.RetryPolicy{MaxAttempts: migrateDDLRetryAttempts(), InitialInterval: ddlRetryDelay(0), Multiplier: 2, MaxInterval: ddlRetryDelay(migrateDDLRetryAttempts() - 1)}, func(ctx context.Context) (bool, error) {
		_, err := conn.ExecContext(ctx, statement)
		var me *mysqldriver.MySQLError
		retry := errors.As(err, &me) && (me.Number == 1205 || me.Number == 1213)
		attempt++
		if retry && p.log != nil {
			p.log.Warn("audit DDL metadata lock unavailable; retrying", zap.Int("attempt", attempt), zap.Error(err))
		}
		return retry, err
	})
}

const restartAuditIndexMigration = "0197_restart_audit_index.sql"

func (p *MySQLStore) migrateRestartAuditIndex(ctx context.Context, recorded bool) error {
	const name = "idx_audit_machine_kind_at"
	columns := []string{"machine_id", "kind", "at"}
	present, exact, _, err := p.inspectIndex(ctx, "audit_log", name, columns, false)
	if err != nil {
		return err
	}
	if !present && !recorded {
		err = p.auditIndexDDL(ctx, "ALTER TABLE audit_log ADD INDEX "+name+" (machine_id,kind,at), ALGORITHM=INPLACE, LOCK=NONE")
		if err != nil {
			var mysqlErr *mysqldriver.MySQLError
			if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1061 {
				return err
			}
		}
		present, exact, _, err = p.inspectIndex(ctx, "audit_log", name, columns, false)
		if err != nil {
			return err
		}
	}
	if !present || !exact {
		return fmt.Errorf("migration %s physical index mismatch: %s", restartAuditIndexMigration, name)
	}
	if !recorded {
		return p.recordMigrationConcurrentSafe(ctx, restartAuditIndexMigration)
	}
	return nil
}
