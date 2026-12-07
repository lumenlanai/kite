package dbpolicy

import "context"

type schemaMigrationKey struct{}

// WithSchemaMigration marks startup schema work, including DDL and backfill DML,
// on registered tables. It does not authorize unknown or retired tables; those
// retain the exact-name WithHistoricalMigration rules.
//
// The relay must finish migrate before constructing/loading any Entity,
// Resident or Runtime and before serving requests. OpenMySQLWithPool returns
// only after migrate; main constructs App afterwards, and its cache constructor
// rejects an unfinished MySQL startup. Never retain this context for runtime use.
func WithSchemaMigration(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, schemaMigrationKey{}, name)
}
