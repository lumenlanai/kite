package relay

import (
	"context"
	"os"
	"testing"
	"time"
)

func requireRealCLI(t *testing.T) {
	t.Helper()
	if os.Getenv("KITE_REAL_CLI_TEST") != "1" {
		t.Skip("真机门：设 KITE_REAL_CLI_TEST=1 才跑（要花真实订阅额度）")
	}
}

// Live fixtures use the production registration/start/wake path. The old
// standalone ticker entry no longer belongs in the production call graph.
func runTerminalInboxTestSchedule(ctx context.Context, a *App) {
	s := newRelaySchedule(a, nil)
	s.Start(ctx)
	a.startTerminalInboxSchedule(ctx)
	<-ctx.Done()
	s.Wait()
}

func realCLIOwner(prefix string) string {
	return prefix + "-" + time.Now().UTC().Format("150405.000000")
}
