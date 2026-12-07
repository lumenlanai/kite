package relay

import (
	"testing"

	"github.com/lumenlanai/kite/notify"
)

// testLocalNotificationCenter keeps local-fixture queries out of the production
// business-store contract. It must never silently substitute a MySQL center.
func testLocalNotificationCenter(t *testing.T, store notify.Store) notify.LocalCenterStore {
	t.Helper()
	center, ok := store.(notify.LocalCenterStore)
	if !ok {
		t.Fatalf("fixture has no local notification center: %T", store)
	}
	return center
}
