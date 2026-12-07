package relay

import (
	"regexp"
	"strings"

	"github.com/lumenlanai/kite/relay/dbpolicy"
)

// Historical schema names stay in migration SQL. They are authorized only in
// the exact historical DDL that created/altered them and the retirement DDL;
// ordinary runtime SQL remains unregistered and fails closed.
func init() {
	const retirement = "0286_retired_delegation_tables.sql"
	raw, err := migrationFS.ReadFile("migrations/" + retirement)
	if err != nil {
		panic(err)
	}
	drop := regexp.MustCompile(`DROP TABLE IF EXISTS ([a-z_]+)`)
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		panic(err)
	}
	for _, match := range drop.FindAllStringSubmatch(string(raw), -1) {
		table := match[1]
		names := []string{retirement}
		token := regexp.MustCompile(`\b` + regexp.QuoteMeta(table) + `\b`)
		for _, entry := range entries {
			if entry.Name() >= retirement {
				continue
			}
			body, err := migrationFS.ReadFile("migrations/" + entry.Name())
			if err != nil {
				panic(err)
			}
			if token.Match(body) && strings.Contains(string(body), "TABLE") {
				names = append(names, entry.Name())
			}
		}
		dbpolicy.RegisterHistoricalDDL(table, names...)
	}
}
