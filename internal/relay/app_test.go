package relay

import (
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func newTestApp() *App {
	app := NewApp(&Config{}, zap.NewNop())
	app.updateRunRepo = newMemoryMachineUpdateRunRepo()
	return app
}

func mustFrame(t *testing.T, typ wire.Type, payload any) wire.Frame {
	t.Helper()
	return relaytestFrame(t, typ, payload)
}
