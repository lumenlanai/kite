package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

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
	// C1: ProbeAgents projects capabilities with the registered agent name.
	index := slices.IndexFunc(wire.SupportedVendors, func(spec wire.VendorSpec) bool { return spec.Vendor == vendor })
	if index < 0 {
		t.Fatal("Antigravity is missing from the agent registry")
	}
	info := wire.AgentInfo{Name: wire.SupportedVendors[index].Name, Vendor: vendor}
	projectAgentCaps(info.Name, &info)
	if info.Caps == nil || !info.Caps.PerModelEfforts {
		t.Fatal("ACP agent does not advertise per-model effort")
	}
	for _, spec := range wire.SupportedVendors {
		if spec.Name == spec.Vendor || agentRows[spec.Vendor].acp == nil {
			continue
		}
		byName := wire.AgentInfo{Name: spec.Name, Vendor: spec.Vendor}
		byVendor := byName
		projectAgentCaps(spec.Name, &byName)
		projectAgentCaps(spec.Vendor, &byVendor)
		if byName.Caps == nil || byVendor.Caps == nil || byName.Caps.PerModelEfforts != byVendor.Caps.PerModelEfforts {
			t.Errorf("%s and %s disagree about per-model effort", spec.Name, spec.Vendor)
		}
	}
	if runtime.GOOS != "linux" {
		return
	}
	t.Run("sandbox_template_completion", func(t *testing.T) {
		fs, src, copyPath, grant := sandboxTestBinaries(t, self)
		info.Name, info.Path, info.Installed, info.Version = "agy", src, true, version
		link := &RelayLink{sandboxFS: fs, modelsCache: newAgentModelsCache(), agents: []wire.AgentInfo{info},
			ctx: t.Context(), log: zap.NewNop(), send: make(chan wire.Frame, 8)}
		prior := sandboxTemplateLink.Swap(link)
		defer sandboxTemplateLink.Store(prior)
		link.scanSandboxSupport(info.Name, src, true)
		args := map[string]string{"agent": vendor}
		finish := func(template, state, approval string) {
			t.Helper()
			fireAdminTemplateFinished("sandbox_userns_"+template, args, "succeeded")
			select {
			case frame := <-link.send:
				var update wire.AgentsUpdated
				if frame.Type != wire.TypeAgentsUpdated || frame.Decode(&update) != nil || len(update.Agents) != 1 {
					t.Fatalf("unexpected update: %+v", frame)
				}
				if a := update.Agents[0]; a.Sandbox == nil || a.Sandbox.State != state || a.Caps.AutoApproval != approval || len(link.send) != 0 {
					t.Fatalf("unexpected sandbox update: %+v", a)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("completion did not schedule a model probe")
			}
		}
		t.Setenv("KITE_ACP_FAKE_MODE", "recorded_options")
		grant(true)
		(permissionStartFailures{cache: link.modelsCache, fingerprint: fs.detectSandboxSupport(vendor, src).fingerprint}).record(vendor, version, "auto", permissionRefused)
		finish("enable", "enabled", "auto")
		checks := 0
		fs.rootOwned = func(path string) bool { checks++; return path == copyPath }
		fireAdminTemplateFinished("sandbox_userns_enable", args, "auth_failed")
		if checks != 1 || len(link.send) != 0 {
			t.Fatalf("unchanged failed authorization: %d detections, %d frames", checks, len(link.send))
		}
		t.Setenv("KITE_ACP_FAKE_MODE", "recorded_refusal")
		grant(false)
		finish("disable", "suggested", "allow_all")
		grant(true)
		finish("enable", "failed", "allow_all")
	})
}
