package relay

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
)

const ntOfflineCleanupIndexMigration = "0166_nt_offline_cleanup_indexes.sql"

// Idempotent across normal starts, interrupted DDL and concurrent migrators.
// Physical drift is never recorded as success; this optional index can be
// deferred without disabling the relay's business operations.
func (p *MySQLStore) migrateNTOfflineCleanupIndexes(ctx context.Context, recorded bool) error {
	for _, table := range []string{"notifications", "notify_business_notifications"} {
		present, exact, _, err := p.inspectIndex(ctx, table, "nt_offline_cleanup", []string{"type", "category", "id"}, false)
		if err != nil {
			return err
		}
		if present && exact {
			continue
		}
		if recorded || present {
			return fmt.Errorf("migration %s physical index mismatch at %s.nt_offline_cleanup", ntOfflineCleanupIndexMigration, table)
		}
		if err = p.ntOfflineIndexDDL(ctx, `ALTER TABLE `+table+` ADD INDEX nt_offline_cleanup (type,category,id), ALGORITHM=INPLACE, LOCK=NONE`); err != nil {
			// Only duplicate-index races need inspection. In particular, do not
			// follow a metadata-lock timeout with another potentially blocked read.
			var me *mysqldriver.MySQLError
			if !errors.As(err, &me) || me.Number != 1061 {
				return err
			}
			present, exact, _, inspectErr := p.inspectIndex(ctx, table, "nt_offline_cleanup", []string{"type", "category", "id"}, false)
			if inspectErr != nil || !present || !exact {
				return err
			}
		}
	}
	if !recorded {
		if err := p.recordMigrationConcurrentSafe(ctx, ntOfflineCleanupIndexMigration); err != nil {
			return err
		}
	}
	return nil
}

// One attempt on one dedicated connection: never use the migration framework's
// multi-attempt DDL window for this optional startup optimization.
func (p *MySQLStore) ntOfflineIndexDDL(ctx context.Context, stmt string) error {
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var previous int
	if err = conn.QueryRowContext(ctx, "SELECT @@session.lock_wait_timeout").Scan(&previous); err != nil {
		return err
	}
	if _, err = conn.ExecContext(ctx, "SET SESSION lock_wait_timeout=5"); err != nil {
		return err
	}
	defer func() {
		reset, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := conn.ExecContext(reset, fmt.Sprintf("SET SESSION lock_wait_timeout=%d", previous)); err != nil {
			// Never return a contaminated session to the ordinary query pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	_, err = conn.ExecContext(ctx, stmt)
	return err
}
