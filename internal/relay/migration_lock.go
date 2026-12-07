package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
)

const defaultMigrationLockWaitSeconds = 30

var errMigrationLockBusy = errors.New("migration lock is occupied")

func migrationLockName(database string) string {
	digest := sha256.Sum256([]byte(database))
	// MySQL lock names are server-wide and limited to 64 characters.
	return fmt.Sprintf("kite:migrate:%x", digest[:24])
}

// The lock is connection-owned (DDL commits do not release it). Its connection
// is independent of the application pool, so a waiting startup cannot consume
// the connection needed by the current startup to finish its migrations.
func (p *MySQLStore) acquireMigrationLock(ctx context.Context) (func(), error) {
	if p.migrationLockDB == nil {
		return nil, errors.New("migration lock connection pool is unavailable")
	}
	wait := p.migrationLockWaitSeconds
	if wait <= 0 {
		wait = defaultMigrationLockWaitSeconds
	}
	// Also bound acquiring a connection and transport failure. The server-side
	// wait has its own limit and returns a distinct occupied-lock error.
	acquireCtx, cancel := context.WithTimeout(ctx, time.Duration(wait+5)*time.Second)
	defer cancel()
	conn, err := p.migrationLockDB.Conn(acquireCtx)
	if err != nil {
		return nil, fmt.Errorf("acquire migration lock connection: %w", err)
	}
	var database string
	if err := conn.QueryRowContext(acquireCtx, `SELECT DATABASE()`).Scan(&database); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read migration lock database: %w", err)
	}
	name := migrationLockName(database)
	var acquired sql.NullInt64
	if err := conn.QueryRowContext(acquireCtx, `SELECT GET_LOCK(?, ?)`, name, wait).Scan(&acquired); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("acquire migration lock %s (wait=%ds): %w", name, wait, err)
	}
	if !acquired.Valid || acquired.Int64 != 1 {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: %s (wait=%ds)", errMigrationLockBusy, name, wait)
	}
	p.log.Info("migration lock acquired", zap.String("lock", name))
	return func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		var released sql.NullInt64
		err := conn.QueryRowContext(cleanup, `SELECT RELEASE_LOCK(?)`, name).Scan(&released)
		if err != nil || !released.Valid || released.Int64 != 1 {
			// In particular, make a dropped/replaced lock connection visible. The
			// decision explicitly leaves recovery to ledger/idempotency checks.
			p.log.Warn("migration lock release failed; lock connection may have been lost",
				zap.String("lock", name), zap.Error(err), zap.Any("released", released))
		}
		if err := conn.Close(); err != nil {
			p.log.Warn("close migration lock connection", zap.Error(err))
		}
	}, nil
}
