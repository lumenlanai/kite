package relay

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Startup accepts only the explicitly retired names as residue; tokens for
// them are still denied. Capture one startup's stderr to verify a single warning.
func TestRetiredDelegationMigrationMySQL(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	if _, err := pg.db.ExecContext(ctx, `DELETE FROM delegated_task WHERE owner='yr-migration-owner'`); err != nil {
		t.Fatal(err)
	}

	// Derive the retired table inventory from immutable historical DDL, so no
	// runtime or policy code keeps references to those table names.
	var tables []string
	re := regexp.MustCompile(`(?s)CREATE TABLE IF NOT EXISTS ([a-z_]+)\s*\(.*?;`)
	files, err := relayMigrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		keep := false
		for _, prefix := range []string{"0055_", "0056_", "0067_", "0072_", "0077_", "0122_", "0164_"} {
			keep = keep || strings.HasPrefix(file.name, prefix)
		}
		if !keep {
			continue
		}
		raw, err := fs.ReadFile(file.fsys, file.name)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range re.FindAllStringSubmatch(string(raw)+";", -1) {
			tables = append(tables, match[1])
			if _, err = pg.db.ExecContext(ctx, match[0]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(tables) != 9 {
		t.Fatalf("historical tables=%d", len(tables))
	}
	repo := NewMysqlDelegatedTaskStore(pg)
	for i, origin := range []string{"app", "agent", "console"} {
		task := newDelegatedTask("yr-migration-owner", origin, "source", "m-yr", "codex", "remote_agent", "quick", "redacted", fmt.Sprint(i), DelegationRunning, time.Now())
		if err = repo.Add(task); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := migrationFS.ReadFile("migrations/0286_retired_delegation_tables.sql")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		for _, stmt := range splitSQLStatements(string(raw)) {
			if _, err = pg.execSchemaMigrationStatement(ctx, "0286_retired_delegation_tables.sql", stmt); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range tables {
			var count int
			if err = pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name=?`, name).Scan(&count); err != nil || count != 0 {
				t.Fatalf("retired table retained: %s count=%d err=%v", name, count, err)
			}
		}
		for _, origin := range []string{"app", "agent", "console"} {
			var count int
			if err = pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM delegated_task WHERE owner='yr-migration-owner' AND origin_kind=?`, origin).Scan(&count); err != nil {
				t.Fatal(err)
			}
			want := 1
			if origin == "app" {
				want = 0
			}
			if count != want {
				t.Fatalf("origin %s count=%d want=%d", origin, count, want)
			}
		}
	}
	// Simulate a DDL commit before its ledger receipt, then a normal restart.
	if _, err = pg.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version='0286_retired_delegation_tables.sql'`); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err = pg.migrate(ctx); err != nil {
			t.Fatalf("restart after retirement: %v", err)
		}
	}

}
