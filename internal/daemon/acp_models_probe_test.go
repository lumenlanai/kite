package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestACPModelsProbeReadsEffortsAndPermissions(t *testing.T) {
	const vendor = "antigravity"
	const version = "v1.5.25"
	const neon, carbon = "gemini-4-neon", "gemini-4-carbon"
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	trace := filepath.Join(dir, "trace.jsonl")
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
	t.Setenv("KITE_ACP_FAKE_ENTRY", "main")
	t.Setenv("KITE_ACP_FAKE_TRACE", trace)
	cache := newAgentModelsCache()
	for _, mode := range []string{"recorded_refusal", "recorded_options"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("KITE_ACP_FAKE_MODE", mode)
			if err := os.WriteFile(trace, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			failures := permissionStartFailures{cache: cache}
			result := probeACPModels(t.Context(), vendor, AgentSpec{Bin: self}, acpProbeState{}, func(acpProbeState) {}, failures)
			if result.status != wire.AgentRunOptionsOK ||
				!slices.Equal(result.modelEfforts[neon], []string{"low", "medium", "high", "xhigh"}) ||
				!slices.Equal(result.modelEfforts[carbon], []string{"low", "medium", "high"}) {
				t.Fatalf("model probe = %+v", result)
			}
			if refused := (permissionStartFailures{cache: newAgentModelsCache()}).skip(vendor, version, "auto"); refused != (mode == "recorded_refusal") {
				t.Fatalf("persisted auto refusal = %t", refused)
			}
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			var modelCalls, modeCalls []string
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var call acpFixtureCall
				if err := json.Unmarshal([]byte(line), &call); err != nil {
					t.Fatal(err)
				}
				switch call.Method {
				case "session/set_config_option":
					modelCalls = append(modelCalls, call.Params.Value)
				case "session/set_mode":
					modeCalls = append(modeCalls, call.Params.ModeID)
				}
			}
			if len(modelCalls) != len(result.models)+1 || modelCalls[len(modelCalls)-1] != neon {
				t.Fatalf("model selection or restoration missing: %v", modelCalls)
			}
			wantModes := []string{"auto"}
			if mode == "recorded_options" {
				wantModes = append(wantModes, "default")
			}
			if !slices.Equal(modeCalls, wantModes) {
				t.Fatalf("permission probe called %v, want %v", modeCalls, wantModes)
			}
		})
	}
	info := wire.AgentInfo{Name: vendor, Vendor: vendor}
	projectAgentCaps(vendor, &info)
	if info.Caps == nil || !info.Caps.PerModelEfforts {
		t.Fatal("ACP agent does not advertise per-model effort")
	}
}
