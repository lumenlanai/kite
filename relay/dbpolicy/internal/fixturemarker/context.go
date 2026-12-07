// Package fixturemarker shares the private context key between the enforcer and
// dbpolicytest. The import guard confines marker creation to test fixtures.
package fixturemarker

type contextKey struct{}

var Key contextKey
