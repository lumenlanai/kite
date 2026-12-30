package relay

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/dbpolicy"
)

type migrationSnapshotRow struct {
	Set    string `json:"set"`
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

func TestCoreMigrationsAdditiveSince0340(t *testing.T) {
	files, err := relayMigrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]bool{
		"0340_groups.sql":            false,
		"0341_group_topics.sql":      false,
		"0342_group_messages.sql":    false,
		"0343_group_files_plans.sql": false,
		"0344_group_asks.sql":        false,
		"0345_bots.sql":              false,
		"0346_bot_runs.sql":          false,
		"0347_bot_ledger.sql":        false,
		"0348_account_timezones.sql": false,
	}
	literal := regexp.MustCompile(`'(?:''|[^'\\]|\\.)*'|"(?:""|[^"\\]|\\.)*"|` + "`(?:``|[^`])*`")
	create := regexp.MustCompile(`(?i)^CREATE\s+TABLE\s+IF\s+NOT\s+EXISTS\b`)
	forbidden := regexp.MustCompile(`(?i)\b(FOREIGN\s+KEY|REFERENCES)\b`)
	check := func(sql string) bool {
		statements := splitSQLStatements(sql)
		if len(statements) == 0 {
			return false
		}
		for _, statement := range statements {
			if !create.MatchString(statement) || forbidden.MatchString(literal.ReplaceAllString(statement, " ")) {
				return false
			}
		}
		return true
	}
	if !check(`CREATE TABLE IF NOT EXISTS example (
		updated_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
		note VARCHAR(32) COMMENT 'FOREIGN KEY and REFERENCES are words'
	);`) {
		t.Fatal("additive guard rejected a CREATE TABLE with an updated timestamp and a column comment")
	}
	for _, file := range files {
		if _, covered := expected[file.name]; !covered {
			continue
		}
		if file.set != "core" {
			t.Errorf("%s belongs to %q, want core", file.name, file.set)
		}
		expected[file.name] = true
		sql, err := fs.ReadFile(file.fsys, file.name)
		if err != nil {
			t.Fatal(err)
		}
		if !check(string(sql)) {
			t.Errorf("%s must contain only CREATE TABLE IF NOT EXISTS statements without foreign keys", file.name)
		}
	}
	for name, found := range expected {
		if !found {
			t.Errorf("missing core migration %s", name)
		}
	}
}

func TestCoreMigrationSets(t *testing.T) {
	t.Run("strict historical permissions", func(t *testing.T) {
		t.Setenv("KITE_RELAY_DB_POLICY", "strict")
		pg, _ := historyTestMySQL(t)
		versions, err := embeddedMigrationNames()
		if err != nil {
			t.Fatal(err)
		}
		var applied int
		if err := pg.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM schema_migrations").Scan(&applied); err != nil || applied != len(versions) {
			t.Fatalf("strict migrations applied=%d, want %d, err=%v", applied, len(versions), err)
		}
		var value int
		err = pg.db.QueryRowContext(t.Context(), "SELECT 1 FROM dsh_billing_blocks LIMIT 1").Scan(&value)
		if !errors.Is(err, dbpolicy.ErrPolicy) || !strings.Contains(err.Error(), "unregistered") {
			t.Fatalf("historical permission unexpectedly applied to runtime read: %v", err)
		}
	})
	t.Run("0369 resumed after partial apply with existing column", func(t *testing.T) {
		pg, ctx := historyTestMySQL(t)
		// Simulate a process exit after ALTER TABLE sessions ADD COLUMN holds_rev
		// committed but before the schema_migrations receipt: the ledger row is gone
		// while the column exists. Re-running restart must record the migration.
		if _, err := pg.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version=?`, sessionWatchesMigrationName); err != nil {
			t.Fatal(err)
		}
		present, _, err := pg.inspectColumn(ctx, "sessions", "holds_rev")
		if err != nil {
			t.Fatal(err)
		}
		if !present {
			t.Fatalf("test precondition: sessions.holds_rev must already exist")
		}
		if err := pg.migrate(ctx); err != nil {
			t.Fatalf("0369 resume with existing column failed: %v", err)
		}
		var recorded bool
		if err := pg.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=?)`, sessionWatchesMigrationName).Scan(&recorded); err != nil || !recorded {
			t.Fatalf("0369 ledger receipt not restored: recorded=%v err=%v", recorded, err)
		}
	})
	merged, err := relayMigrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	rows := make([]migrationSnapshotRow, 0, len(merged))
	botMigrations := 0
	for _, file := range merged {
		raw, err := fs.ReadFile(file.fsys, file.name)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		rows = append(rows, migrationSnapshotRow{Set: file.set, Name: file.name, SHA256: hex.EncodeToString(sum[:])})
		switch file.name {
		case "0345_bots.sql", "0346_bot_runs.sql", "0347_bot_ledger.sql", "0348_account_timezones.sql":
			botMigrations++
			if file.set != "core" {
				t.Errorf("automation migration %s belongs to %q", file.name, file.set)
			}
		}
	}
	if botMigrations != 4 {
		t.Fatalf("automation migrations = %d, want 4", botMigrations)
	}
	writeSnapshot(t, "../../contracts/relay-core-migrations.json", "UPDATE_RELAY_MIGRATIONS", rows)
	for _, plugin := range composeSolo() {
		if provider, ok := plugin.(ext.TablePolicyProvider); ok {
			for _, entry := range provider.TablePolicies() {
				if entry.Name == "server_codes" {
					t.Fatalf("%s also declares core table server_codes", plugin.Name())
				}
			}
		}
	}

	type policySnapshotRow struct {
		Owner string `json:"owner"`
		dbpolicy.Table
	}
	policies := dbpolicy.All()
	seen := make(map[string]bool, len(policies))
	for _, policy := range policies {
		seen[policy.Name] = true
	}
	solo := make(map[string]bool)
	for _, plugin := range composeSolo() {
		if provider, ok := plugin.(ext.TablePolicyProvider); ok {
			for _, policy := range provider.TablePolicies() {
				solo[policy.Name] = true
				if !seen[policy.Name] {
					policies = append(policies, dbpolicyTable(policy))
					seen[policy.Name] = true
				}
			}
		}
	}
	slices.SortFunc(policies, func(a, b dbpolicy.Table) int { return cmp.Compare(a.Name, b.Name) })
	policyRows := make([]policySnapshotRow, 0, len(policies))
	for _, policy := range policies {
		owner := "core"
		if solo[policy.Name] || policy.Home == "solo" {
			owner = "solo"
		}
		policyRows = append(policyRows, policySnapshotRow{Owner: owner, Table: policy})
	}
	writeSnapshot(t, "../../contracts/relay-core-dbpolicy.json", "UPDATE_RELAY_DBPOLICY", policyRows)
}
