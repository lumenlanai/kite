package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func newDMTestLink(t *testing.T) *RelayLink {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "event-outbox.json")
	box, err := newEventOutbox(path, "m")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { box.Retire(nil) })
	return &RelayLink{cfg: &Config{MachineID: "m"}, log: zap.NewNop(), ctx: context.Background(), eventOutbox: box, eventOutboxPath: path, eventWake: make(chan struct{}, 1), send: make(chan wire.Frame, 128), dmUsage: newUsageLedger(filepath.Join(dir, "usage-ledger.json"), "m", time.Now().UTC())}
}
