package dbpolicy

import (
	"context"
	"strings"
	"sync"
)

// Historical DDL is an inventory of retired schema objects, not active table
// policies. Only the exact named migration may create/drop such an object;
// ordinary runtime reads and writes still fail as unregistered.
var historicalDDL = struct {
	sync.RWMutex
	tables map[string]map[string]bool
}{tables: make(map[string]map[string]bool)}

type historicalMigrationKey struct{}

func RegisterHistoricalDDL(table string, migrations ...string) {
	if table == "" || len(migrations) == 0 {
		panic("dbpolicy: invalid historical DDL")
	}
	historicalDDL.Lock()
	defer historicalDDL.Unlock()
	if historicalDDL.tables[table] != nil {
		panic("dbpolicy: duplicate historical DDL")
	}
	allowed := make(map[string]bool)
	for _, name := range migrations {
		if !strings.HasSuffix(name, ".sql") || strings.ContainsAny(name, "/\\") {
			panic("dbpolicy: invalid migration identity")
		}
		allowed[name] = true
	}
	historicalDDL.tables[table] = allowed
}
func WithHistoricalMigration(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, historicalMigrationKey{}, name)
}
func historicalStatement(ctx context.Context, table, query string) bool {
	name, _ := ctx.Value(historicalMigrationKey{}).(string)
	if name == "" {
		return false
	}
	historicalDDL.RLock()
	allowed := historicalDDL.tables[table][name]
	historicalDDL.RUnlock()
	if !allowed {
		return false
	}
	tok, err := sqlTokens(query)
	if err != nil || len(tok) == 0 {
		return false
	}
	return tok[0] == "create" || tok[0] == "drop" || tok[0] == "alter"
}
