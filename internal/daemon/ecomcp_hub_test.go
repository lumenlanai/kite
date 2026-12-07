package daemon

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/wire"
)

type stubBridgePlugin struct{ fixtureDaemonPlugin }

func (stubBridgePlugin) Name() string { return "bridge-fixture" }
func (stubBridgePlugin) Commands() map[string]daemonext.Command {
	return map[string]daemonext.Command{
		"app-mcp-stdio": func(args []string, _, stderr io.Writer) int {
			fmt.Fprintln(stderr, daemonCommandEdition(), os.Getenv(daemonEditionEnv), strings.Join(args, " "))
			return 2
		},
	}
}

func bridgeFixtureOptions() Options {
	return Options{Compositions: []Composition{{
		Name: "bridge",
		Plugins: func(daemonext.DaemonHost) []daemonext.DaemonPlugin {
			return []daemonext.DaemonPlugin{stubBridgePlugin{}}
		},
	}}}
}

func init() {
	if os.Getenv("KITE_APP_MCP_BRIDGE_CHILD") == "1" {
		Run(bridgeFixtureOptions())
	}
}

func checkAppMCPBridgeEntersEditionHandler(t *testing.T) {
	t.Helper()
	// Codex 子进程只收到 server 配置里的环境。安装文件与父 daemon 冲突时，
	// 两条非 Hub 路径都必须进入父进程所在版的 handler，收到原有桥参数。
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(t.TempDir(), "daemon.env")
	if err := os.WriteFile(conf, []byte("KITE_DAEMON_EDITION=team\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KITE_DAEMON_CONF_FILE", conf)
	t.Setenv(daemonEditionEnv, "bridge")
	if err := ApplyOptions(bridgeFixtureOptions()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ApplyOptions(Options{}) })
	access := &wire.AppMCPAccess{Servers: []wire.AppMCPServer{{Name: "robin", Endpoint: "invalid", TokenEnv: "ROBIN_ACCESS_TOKEN"}}}
	headless, ok := headlessToolArgsKeyed("codex", wire.ToolProfileLead, "/unused", bin, "call", "key", access)
	if !ok {
		t.Fatal("missing headless bridge")
	}
	servers, err := appMCPCommands(access, bin)
	if err != nil {
		t.Fatal(err)
	}
	pty, err := ttySpecFor("codex").mcpInjectServers(servers)
	if err != nil {
		t.Fatal(err)
	}
	for route, args := range map[string][]string{"headless": headless.args, "pty": pty.args} {
		var config struct {
			Command string
			Args    []string
			Env     map[string]string
		}
		var settings []string
		for _, arg := range args {
			if setting, ok := strings.CutPrefix(arg, "mcp_servers.robin."); ok {
				settings = append(settings, setting)
			}
		}
		if err := toml.Unmarshal([]byte(strings.Join(settings, "\n")), &config); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), config.Command, config.Args...)
		cmd.Env = []string{"KITE_APP_MCP_BRIDGE_CHILD=1", "KITE_DAEMON_CONF_FILE=" + conf}
		for key, value := range config.Env {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
		output, err := cmd.CombinedOutput()
		want := "bridge bridge --endpoint invalid --token-env ROBIN_ACCESS_TOKEN"
		if route == "headless" {
			want = "bridge bridge --endpoint invalid --socket /unused --call call --server robin"
		}
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 2 || strings.TrimSpace(string(output)) != want {
			t.Errorf("%s bridge did not enter the parent edition's handler: %v, %s", route, err, output)
		}
	}
}
