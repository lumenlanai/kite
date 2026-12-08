package daemon

import (
	"testing"

	"github.com/lumenlanai/kite/lib/deployprofile"
	"github.com/lumenlanai/kite/wire"
)

func TestAppMCPTrustFollowsProfile(t *testing.T) {
	t.Setenv("KITE_MCP_BRIDGE_PROXY", "")
	t.Cleanup(func() { _ = ApplyOptions(Options{}) })
	for _, tc := range []struct {
		name, endpoint string
		suffixes       []string
		want           int
	}{
		{"global subdomain", "https://mcp.lumenlan.net/x", []string{".lumenlan.net"}, 1},
		{"global apex", "https://lumenlan.net/x", []string{".lumenlan.net"}, 1},
		{"cn denied", "https://mcp.lumenlan.com/x", []string{".lumenlan.net"}, 0},
		{"empty denies all", "https://mcp.lumenlan.net/x", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := deployprofile.Profile{Schema: 1, Name: "team", Region: "private",
				Daemon: deployprofile.Daemon{TrustedMCPHostSuffixes: tc.suffixes}}
			if err := ApplyOptions(Options{Profile: profile}); err != nil {
				t.Fatal(err)
			}
			access := &wire.AppMCPAccess{Servers: []wire.AppMCPServer{
				{Name: "robin", Endpoint: tc.endpoint, TokenEnv: "ROBIN_ACCESS_TOKEN"},
			}}
			accepted, _ := validateAppMCPAccess(access, map[string]string{"ROBIN_ACCESS_TOKEN": "fixture"}, "invalid")
			commands, err := appMCPCommands(accepted, "kite-daemon")
			if err != nil || len(commands) != tc.want {
				t.Fatalf("appMCPCommands = %v, %v; want %d commands", commands, err, tc.want)
			}
		})
	}
}

func applyFixtureDeployment(t *testing.T) {
	t.Helper()
	priorDeployment, priorChannel := deployment, updateChannel
	t.Cleanup(func() { deployment, updateChannel = priorDeployment, priorChannel })
	deployment = deployprofile.Daemon{
		RuntimeMirrorBase:      "https://mirror.example.test/kite-dl/runtimes/",
		TrustedMCPHostSuffixes: []string{".lumenlan.com"},
	}
	updateChannel.RuntimeMirror = deployment.RuntimeMirrorBase
}
