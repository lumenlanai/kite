package daemon

import (
	"github.com/lumenlanai/kite/wire"
)

// Delivery gates do not test read-only policy. Use the ordinary production
// auto path, including its process-scoped trust profile, without a CLI shim.
func realCodexDeliveryLaunch(bin string) (AgentSpec, wire.PermissionMode) {
	return AgentSpec{Bin: bin}, wire.PermissionMode("auto")
}
