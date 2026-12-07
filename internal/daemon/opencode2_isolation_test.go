//go:build !windows

package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenCodeRealGateIsolation(t *testing.T) {
	hostHome := t.TempDir()
	hostConf := filepath.Join(hostHome, "kite", "daemon.env")
	t.Setenv("HOME", hostHome)
	t.Setenv("KITE_REAL_CLI_HOST_CONF_FILE", hostConf)
	t.Setenv("XDG_STATE_HOME", filepath.Join(hostHome, "state"))
	t.Setenv("KITE_REAL_CLI_XDG", "")
	isolateOpencodeXDG(t)
	root := os.Getenv("KITE_REAL_CLI_ISOLATED_ROOT")
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "KITE_DAEMON_CONF_FILE"} {
		if path := os.Getenv(key); !filepath.IsAbs(path) || !underDir(path, root) || underDir(path, hostHome) {
			t.Errorf("%s is not isolated under candidate root", key)
		}
	}
	if os.Getenv("KITE_DAEMON_CONF_FILE") == hostConf {
		t.Fatal("candidate child uses host daemon configuration")
	}
}

func TestBridgeRejectsHostConfiguration(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	hostConf := filepath.Join(t.TempDir(), "host-daemon.env")
	cmd := exec.Command(self, "mcp-stdio")
	cmd.Env = envWith(os.Environ(), map[string]string{
		"KITE_REAL_CLI_TEST": "1", "KITE_REAL_CLI_ISOLATED_ROOT": root,
		"KITE_REAL_CLI_HOST_CONF_FILE": hostConf, "KITE_DAEMON_CONF_FILE": hostConf,
	})
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "real CLI bridge configuration is not isolated") {
		t.Fatalf("bridge must reject host configuration before starting: err=%v", err)
	}
}

func TestOpenCodeLogHealthUsesProductServerName(t *testing.T) {
	for _, tc := range []struct {
		name, server, message string
		connected, issue      bool
	}{
		{"product server", mcpServerName, `message="mcp connected"`, true, false},
		{"quoted product server", `"` + mcpServerName + `"`, `message="mcp connected"`, true, false},
		{"retired name", "kite", `message="mcp connected"`, false, false},
		{"foreign suffix", mcpServerName + "-foreign", `message="mcp connected"`, false, false},
		{"product transport failure", mcpServerName, `message="mcp transport error"`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connected, issues := opencodeLogHealth("level=INFO " + tc.message + " server=" + tc.server)
			if connected != tc.connected || (len(issues) != 0) != tc.issue {
				t.Fatalf("connected=%v issues=%d", connected, len(issues))
			}
		})
	}
}
