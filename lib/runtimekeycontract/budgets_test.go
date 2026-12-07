package runtimekeycontract

import (
	"testing"
	"time"
)

func TestRuntimeKeyTimeoutInvariant(t *testing.T) {
	if KeytailWrapBudget != 12*time.Second || RelayP2Timeout != 15*time.Second || DaemonAcquireBudget != 50*time.Second {
		t.Fatalf("runtime key budget contract changed: wrap=%s P2=%s acquire=%s", KeytailWrapBudget, RelayP2Timeout, DaemonAcquireBudget)
	}
	if !(KeytailWrapBudget < RelayP2Timeout && RelayP2Timeout < DaemonAcquireBudget) {
		t.Fatalf("require wrap < P2 < daemon acquire: %s < %s < %s", KeytailWrapBudget, RelayP2Timeout, DaemonAcquireBudget)
	}
}
