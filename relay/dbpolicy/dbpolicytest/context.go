// Package dbpolicytest provides contexts for test setup and cleanup only.
// Production imports are rejected by G-Q8.
package dbpolicytest

import (
	"context"

	"github.com/lumenlanai/kite/relay/dbpolicy/internal/fixturemarker"
)

// FixtureContext authorizes setup/cleanup writes to registered Cached/Resident
// tables. Pass it only to fixture SQL, never to the store or App under test.
func FixtureContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, fixturemarker.Key, true)
}
