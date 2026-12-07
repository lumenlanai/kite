package relaytest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
)

func Truncate(t *testing.T, db *sql.DB, tables ...string) {
	t.Helper()
	for _, table := range tables {
		if _, err := db.ExecContext(dbpolicytest.FixtureContext(context.Background()), "TRUNCATE TABLE "+table); err != nil {
			t.Fatalf("truncate %s: %v", table, err)
		}
	}
}

func CleanupSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), query, args...); err != nil {
		t.Errorf("server fixture cleanup: %v", err)
	}
}
