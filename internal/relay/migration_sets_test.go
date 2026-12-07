package relay

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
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
	merged, err := relayMigrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	rows := make([]migrationSnapshotRow, 0, len(merged))
	for _, file := range merged {
		raw, err := fs.ReadFile(file.fsys, file.name)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		rows = append(rows, migrationSnapshotRow{Set: file.set, Name: file.name, SHA256: hex.EncodeToString(sum[:])})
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
