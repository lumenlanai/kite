package relay

import (
	"testing"

	"github.com/lumenlanai/kite/relay/relaytest"
)

const mysqlDSNEnv = relaytest.MySQLDSNEnv

func mysqlDSN(t testing.TB) string        { return relaytest.MySQLDSN(t) }
func requireMySQLDSN(t testing.TB) string { return relaytest.RequireMySQLDSN(t) }
func testMySQLConfigured() bool           { return relaytest.MySQLConfigured() }
