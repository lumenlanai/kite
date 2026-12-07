package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lumenlanai/kite/daemon/daemontest/snapshot"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

func TestFrameHandlerSnapshot(t *testing.T) {
	// 核心只编进个人版：命令、提示与帧都是个人版这一份。编进私版插件后的合集快照在私侧。
	const commands = "mcp-stdio|statusline-tap|wait-events|tui-event"
	t.Setenv("KITE_DAEMON_EDITION", "solo")
	edition := daemonCommandEdition()
	if help := daemonUsage(edition.commands()); help != "用法: kite-daemon [version|status|service|logout|"+commands+"]" {
		t.Fatalf("solo help: %s", help)
	}
	if edition.unsupportedAppMCP(agenttext.ZH) != "云鸢个人版不提供 app-mcp-stdio" || edition.unsupportedAppMCP(agenttext.EN) != "The Personal edition of Kite doesn't include app-mcp-stdio." {
		t.Fatal("solo unsupported command text differs")
	}
	if plugins := daemonPlugins(&RelayLink{}); plugins == nil || len(plugins) != 0 {
		t.Fatalf("solo composition = %v, want none", plugins)
	}
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	if err := os.WriteFile(daemonConfPath(), []byte("KITE_DAEMON_EDITION='solo'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Unsetenv("KITE_DAEMON_EDITION"); err != nil {
		t.Fatal(err)
	}
	if edition := daemonCommandEdition(); edition != editionSolo {
		t.Fatalf("file-only personal install selected edition %q", edition)
	}
	rows := snapshot.FrameRows(t, ".", "daemon", "../../wire")
	snapshot.Check(t, "../../contracts/daemon-core-frame-handlers.json", "UPDATE_FRAME_HANDLERS", rows)
	keys := snapshot.ConfigKeys(t, ".", "daemon")
	for _, vendor := range wire.SupportedVendors {
		prefix := agentEnvironmentPrefix(vendor.Name)
		keys = append(keys, prefix+"_BIN", prefix+"_ARGS")
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	snapshot.Check(t, "../../contracts/daemon-core-config-keys.json", "UPDATE_CORE_CONFIG_KEYS", keys)
}
