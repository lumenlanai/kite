package daemon

import (
	"os"
	"testing"
)

func requireRealCLI(t *testing.T) {
	t.Helper()
	if os.Getenv("KITE_REAL_CLI_TEST") != "1" {
		t.Skip("真机门：设 KITE_REAL_CLI_TEST=1 才跑（要花真实订阅额度）")
	}
}
