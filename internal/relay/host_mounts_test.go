package relay

import (
	"context"
	"io/fs"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

const testPluginFrame wire.Type = "plugin.test"

type frameTestPlugin struct {
	name string
	got  chan string
}

func (p frameTestPlugin) Name() string                        { return p.name }
func (frameTestPlugin) Configure(func(string) string) error   { return nil }
func (frameTestPlugin) Migrations() (string, fs.FS)           { return "", nil }
func (frameTestPlugin) Start(context.Context, ext.Host) error { return nil }

func (p frameTestPlugin) Frames() map[wire.Type]ext.FrameHandler {
	return map[wire.Type]ext.FrameHandler{
		testPluginFrame: func(_ context.Context, machineID string, _ wire.Frame) { p.got <- machineID },
	}
}

// 插件登记的帧经 daemon 上行入口送到它手里；第二个插件登记同一种帧，装配当场失败。
func TestRelayPluginFrameConflict(t *testing.T) {
	testJobStatusReceivers(t)
	app := newTestApp()
	first := frameTestPlugin{name: "first", got: make(chan string, 1)}
	app.startRelayPlugin(first)

	app.handleDaemonFrame("m-1", wire.Frame{Type: testPluginFrame})
	select {
	case got := <-first.got:
		if got != "m-1" {
			t.Fatalf("plugin frame handler got machine %q, want m-1", got)
		}
	default:
		t.Fatal("daemon frame registered by a plugin did not reach it")
	}

	defer func() {
		message, _ := recover().(string)
		if !strings.Contains(message, "frame plugin.test is already handled by plugin first") {
			t.Fatalf("duplicate plugin frame panic = %q", message)
		}
	}()
	app.startRelayPlugin(frameTestPlugin{name: "second", got: make(chan string, 1)})
	t.Fatal("a second plugin registering the same frame type started")
}
