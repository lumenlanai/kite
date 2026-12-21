package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/wire"
)

type agentCapabilityProbe func(*wire.AgentInfo)

func (probe agentCapabilityProbe) ProbeAgent(_ context.Context, info *wire.AgentInfo) {
	probe(info)
}

// C12: the production seed/automatic/manual paths share the same durable cache.
func TestAgentModelsReadAcrossDaemonUpgrade(t *testing.T) {
	t.Run("registered capabilities reach the account probe", func(t *testing.T) {
		probe := agentCapabilityProbe(func(info *wire.AgentInfo) {
			if info.Caps == nil || !info.Caps.ImageGenerate {
				t.Fatal("the account probe did not receive image generation capability")
			}
			info.AccountStatus = wire.AgentAccountStatusDetected
		})
		link := RelayLink{plugins: &daemonPluginSet{probes: []daemonext.AgentProbeContributor{probe}}}
		info := link.probeAgent(t.Context(), "codex", nil, func(_ context.Context, name string, _ []string) wire.AgentInfo {
			return wire.AgentInfo{Name: name, Vendor: name, Installed: true}
		})
		if info.Caps == nil || !info.Caps.ImageGenerate || info.AccountStatus != wire.AgentAccountStatusDetected {
			t.Fatal("the refreshed agent lost its registered capability or account status")
		}
	})

	now := time.Now().UTC()
	old := agentModelsRecord{Version: "0.0.0-old", ReaderRev: modelsReaderRev, CatalogRev: modelsCatalogRev, CLIVer: "codex-cli 0.166.0", ReadAt: now.Add(-49 * time.Hour), At: now.Add(-49 * time.Hour), Models: []string{"gpt-6.1-sol"}, Efforts: []string{"high"}, Status: wire.AgentRunOptionsOK}
	path := filepath.Join(t.TempDir(), "agent-models.json")
	raw, err := json.Marshal(agentModelsFile{Agents: map[string]agentModelsRecord{"codex": old}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	// Same JSON loading and seeding as NewRelayLink, with the file isolated from the user's cache.
	cache := &agentModelsCache{path: path}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &cache.data); err != nil {
		t.Fatal(err)
	}
	catalog, err := os.ReadFile("testdata/codex-models-cache.json")
	if err != nil {
		t.Fatal(err)
	}
	previous := readCodexCatalog
	defer func() { readCodexCatalog = previous }()
	reads, probes := 0, 0
	link := &RelayLink{modelsCache: cache, log: zap.NewNop(), send: make(chan linkItem, 64), agents: []wire.AgentInfo{{Name: "codex", Installed: true, Path: "missing-codex-fixture", Version: old.CLIVer}}}
	link.ttyProbe = func(context.Context, string, string, quotaPTYFactory) ([]string, string, string) {
		probes++
		return []string{"gpt-6.1-sol"}, wire.AgentRunOptionsOK, ""
	}
	readCodexCatalog = func() ([]byte, error) {
		reads++
		current := link.currentAgents()[0]
		if current.ModelsRead == nil || !current.ModelsRead.Reading || !reflect.DeepEqual(current.Models, old.Models) {
			t.Fatalf("C12 reading must keep old options: %+v", current)
		}
		return catalog, nil
	}
	link.seedModelsFromCache()
	if !reflect.DeepEqual(link.currentAgents()[0].Models, old.Models) {
		t.Fatal("daemon upgrade dropped successful models")
	}
	flat, _ := cache.effortsOf()
	if !reflect.DeepEqual(flat["codex"], old.Efforts) {
		t.Fatal("daemon upgrade dropped efforts")
	}
	link.RefreshModelsIfDue(context.Background(), now)
	link.RefreshModelsIfDue(context.Background(), now.Add(72*time.Hour))
	if reads != 0 || probes != 0 {
		t.Fatalf("C12 same CLI across daemon upgrade/time expiry reread: reads=%d probes=%d", reads, probes)
	}
	// CLI upgrade: exactly one automatic read, no Codex TUI, Reading=true before the read.
	var doc map[string]any
	if err := json.Unmarshal(catalog, &doc); err != nil {
		t.Fatal(err)
	}
	doc["client_version"] = "0.167.0"
	catalog, _ = json.Marshal(doc)
	link.agents[0].Version = "codex-cli 0.167.0"
	link.RefreshModelsIfDue(context.Background(), now)
	readCodexCatalog = func() ([]byte, error) { reads++; return catalog, nil }
	link.RefreshModelsIfDue(context.Background(), now)
	if reads != 1 || probes != 0 || len(link.currentAgents()[0].Models) != 8 || link.currentAgents()[0].ModelsRead.Reading {
		t.Fatalf("CLI change must read once: %d/%d %+v", reads, probes, link.currentAgents())
	}
	// Manual request follows the frame handler's probe entry, not a cache helper.
	fails, at := cache.data.Agents["codex"].Fails, cache.data.Agents["codex"].ReadAt
	link.probeAgentRunOptions(wire.AgentRunOptionsRequest{ReqID: "manual-1", Agent: "codex"})
	if reads != 2 || cache.data.Agents["codex"].Fails != fails {
		t.Fatal("manual read count/backoff changed")
	}
	// Stale catalog has a terminal outcome and retains the old list, retrying only after backoff.
	saved := link.currentAgents()[0].Models
	link.agents[0].Version = "codex-cli 0.168.0"
	link.RefreshModelsIfDue(context.Background(), now)
	rec := cache.data.Agents["codex"]
	if rec.Code != wire.ModelsCatalogStale || !reflect.DeepEqual(rec.Models, saved) || rec.Fails != 1 {
		t.Fatalf("catalog stale: %+v", rec)
	}
	count := reads
	link.RefreshModelsIfDue(context.Background(), now.Add(time.Minute))
	if reads != count {
		t.Fatal("stale catalog ignored backoff")
	}
	link.probeAgentRunOptions(wire.AgentRunOptionsRequest{ReqID: "manual-2", Agent: "codex"})
	if probes != 1 {
		t.Fatal("manual stale catalog should allow the existing PTY reader")
	}
	// Failed manual attempt keeps both retry origin and failure count.
	cache.record("codex", nil, wire.AgentRunOptionsUnavailable, "manual_failure", rec.CLIVer, true, now)
	after := cache.data.Agents["codex"]
	if after.Fails != 0 || !after.ReadAt.After(at) || !reflect.DeepEqual(after.Models, []string{"gpt-6.1-sol"}) {
		t.Fatalf("manual failure dropped options/backoff: %+v", after)
	}
	// Legacy files retain their options immediately, then migrate once.
	legacy := old
	legacy.ReaderRev = ""
	cache.data.Agents["codex"] = legacy
	if len(cache.models()["codex"]) == 0 || !cache.due("codex", old.CLIVer, now) {
		t.Fatal("legacy migration must preserve then reread")
	}
	cache.record("codex", old.Models, wire.AgentRunOptionsOK, "", old.CLIVer, false, now)
	if cache.due("codex", old.CLIVer, now.Add(72*time.Hour)) {
		t.Fatal("migration reread more than once")
	}
	for _, reusable := range []bool{false, true} {
		acp := old
		acp.ProbeReusable = reusable
		acp.ProbeNewAt = acp.ReadAt
		cache.data.Agents["antigravity"] = acp
		if cache.due("antigravity", old.CLIVer, now) != reusable ||
			!cache.due("antigravity", "different-cli-version", now) {
			t.Fatalf("ACP soft expiry incorrect with reusable=%v", reusable)
		}
	}
	// 没有当前写法版本的旧缓存启动盖回时作废、立刻到期重读；带版本的不受影响。
	stale := old
	stale.CatalogRev = ""
	cache.data.Agents["codex"] = stale
	link.seedModelsFromCache()
	if len(cache.models()["codex"]) != 0 || !cache.due("codex", old.CLIVer, now) || cache.data.Agents["codex"].CatalogRev != modelsCatalogRev {
		t.Fatalf("旧缓存应作废重读：%+v", cache.data.Agents["codex"])
	}
	// The connect queue is daemon-authored, and includes only agents it will actually read.
	delete(cache.data.Agents, "codex")
	link.ttyModels = nil
	link.agents[0].Models = nil
	link.queueModelsRead()
	link.emitModelsReading()
	if !link.currentAgents()[0].ModelsRead.Reading {
		t.Fatal("connect did not announce queued read")
	}
	// A changed binary fingerprint probes only this agent, then reads only if the CLI version changed.
	bin := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(bin, []byte("old-binary"), 0600); err != nil {
		t.Fatal(err)
	}
	old.BinStamp = modelsBinaryStamp(bin)
	cache.data.Agents["codex"] = old
	link.agents = []wire.AgentInfo{{Name: "codex", Installed: true, Path: bin, Version: old.CLIVer}}
	link.modelsQueued = nil
	link.seedModelsFromCache()
	versionReads := 0
	link.modelsVersionProbe = func(_ context.Context, agent string, bins []string) wire.AgentInfo {
		versionReads++
		return wire.AgentInfo{Name: agent, Vendor: wire.VendorOf(agent), Installed: true, Path: bins[0], Version: "codex-cli 0.167.0"}
	}
	if err := os.WriteFile(bin, []byte("new-binary-content"), 0600); err != nil {
		t.Fatal(err)
	}
	count = reads
	link.RefreshModelsIfDue(context.Background(), now)
	link.RefreshModelsIfDue(context.Background(), now)
	if versionReads != 1 || reads != count+1 {
		t.Fatalf("fingerprint must discover CLI change once: versions=%d models=%d", versionReads, reads-count)
	}
	if err := os.WriteFile(bin, []byte("same-version-reinstalled-binary"), 0600); err != nil {
		t.Fatal(err)
	}
	link.RefreshModelsIfDue(context.Background(), now)
	if versionReads != 2 || reads != count+1 {
		t.Fatal("unchanged CLI version reread after binary replacement")
	}

}

func TestACPModelsHandshakeRead(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		agent, mode string
		models      []string
	}{
		{"antigravity", "agy_shape", []string{"gemini-4-neon", "gemini-4-carbon", "gemini-helium", "gemini-4-hydrogen", "gemini-pro-orchestrator-neon", "gemini-pro-orchestrator", "claude-opus-5-5", "claude-sonnet-5-5"}},
		{"grok", "grok_shape", []string{"grok-4.7", "grok-4.7-build-fast", "grok-4.6", "grok-4.5"}},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
			t.Setenv("KITE_ACP_FAKE_ENTRY", "main")
			trace := filepath.Join(dir, "trace.jsonl")
			t.Setenv("KITE_ACP_FAKE_TRACE", trace)
			cache := newAgentModelsCache()
			link := &RelayLink{modelsCache: cache, log: zap.NewNop(), send: make(chan linkItem, 32),
				agents: []wire.AgentInfo{{Name: tc.agent, Path: self, Installed: true, Version: "fixture-version"}}}
			link.modelsVersionProbe = func(context.Context, string, []string) wire.AgentInfo { return link.agents[0] }
			read := func(mode, code string, models []string, methods ...string) int {
				t.Helper()
				t.Setenv("KITE_ACP_FAKE_MODE", mode)
				if err := os.WriteFile(trace, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				ctx := t.Context()
				if mode == "hang" {
					bounded, cancel := context.WithTimeout(ctx, time.Second)
					defer cancel()
					ctx = bounded
				}
				if mode == "mode_only" || mode == "hang" || mode == tc.mode && cache.probeState(tc.agent).session == "" {
					rec := cache.data.Agents[tc.agent]
					rec.ReaderRev = ""
					cache.data.Agents[tc.agent] = rec
					link.RefreshModelsIfDue(ctx, time.Now())
				} else {
					link.probeAgentRunOptions(wire.AgentRunOptionsRequest{ReqID: "manual", Agent: tc.agent})
				}
				var latest wire.AgentsUpdated
				for len(link.send) > 0 {
					frame := <-link.send
					if frame.Type == wire.TypeAgentsUpdated {
						var update wire.AgentsUpdated
						if err := frame.Decode(&update); err != nil {
							t.Fatal(err)
						}
						latest = update
					}
				}
				if len(latest.Agents) != 1 || !slices.Equal(latest.Agents[0].Models, models) ||
					latest.Agents[0].ModelsRead == nil || latest.Agents[0].ModelsRead.Code != code {
					traceData, _ := os.ReadFile(trace)
					t.Fatalf("%s: cache result=%+v, expected models=%v code=%q; trace=%s",
						mode, cache.data.Agents[tc.agent], models, code, traceData)
				}
				log, err := os.ReadFile(trace)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				var call acpFixtureCall
				for _, line := range strings.Split(strings.TrimSpace(string(log)), "\n") {
					if err := json.Unmarshal([]byte(line), &call); err != nil {
						t.Fatalf("%s: missing or malformed ACP call trace: %v", mode, err)
					}
					if call.Method != "session/set_mode" && call.Method != "session/set_config_option" {
						got = append(got, call.Method)
					}
				}
				if !slices.Equal(got, methods) {
					t.Fatalf("%s: methods=%v, want %v", mode, got, methods)
				}
				return call.PID
			}
			read(tc.mode, "", tc.models, "initialize", "session/new", "session/close")
			// 见到 model.key.v1 后同一份清单输出规范目录：agy 的规则表只改 agy（厂商、协作模式分组），通用 ACP（grok）不分厂商。
			link.modelKeyCap.Store(true)
			link.emitModelsReading()
			var keyed wire.AgentsUpdated
			for len(link.send) > 0 {
				if frame := <-link.send; frame.Type == wire.TypeAgentsUpdated {
					_ = frame.Decode(&keyed)
				}
			}
			link.modelKeyCap.Store(false)
			wantKeys := tc.models
			if tc.agent == "antigravity" {
				wantKeys = []string{"google/gemini-4-neon", "google/gemini-4-carbon", "google/gemini-helium", "google/gemini-4-hydrogen", "google/gemini-pro-orchestrator-neon", "google/gemini-pro-orchestrator", "anthropic/claude-opus-5-5", "anthropic/claude-sonnet-5-5"}
			}
			options := keyed.Agents[0].ModelOptions
			if len(options) != len(wantKeys) || !slices.Equal(keyed.Agents[0].Models, wantKeys) {
				t.Fatalf("规范目录应与原生清单同序同长：%+v", keyed.Agents[0])
			}
			for i, o := range options {
				planner, collab := []string{"", "", "", "", "Neon", "Carbon", "", ""}[i%8], tc.agent == "antigravity" && (i == 4 || i == 5)
				if o.Key != wantKeys[i] || o.Native != tc.models[i] || o.Label == "" || (o.Group != nil) != collab || (tc.agent == "grok" && o.Provider != "") ||
					collab && (o.Group.Key != "collab" || o.Group.Label.ZH != "协作模式" || o.Group.Label.EN != "Collaboration" || o.Planner != planner) || !collab && o.Planner != "" {
					t.Fatalf("规范目录第 %d 项错：%+v", i, o)
				}
			}
			if tc.agent == "antigravity" {
				if got := keyed.Agents[0].ModelEfforts["google/gemini-4-neon"]; !slices.Equal(got, []string{"low", "medium", "high", "xhigh"}) {
					t.Fatalf("深度索引应换成键：%+v", keyed.Agents[0].ModelEfforts)
				}
				extra := slices.Concat(tc.models, []string{"mystery-x"})
				names := map[string]string{"mystery-x": "Mystery", "gemini-pro-orchestrator-neon": "Orchestrator (Neon)"}
				if o := buildModelOptions("antigravity", modelEntriesOf(extra, names, nil))[8]; o.Key != "mystery-x" || o.Provider != "" || o.Group != nil || o.Planner != "" || o.Label != "Mystery" {
					t.Fatalf("新取值应原样进默认组：%+v", o)
				}
				for i, o := range buildModelOptions("grok", modelEntriesOf(extra, names, nil)) {
					if o.Key != extra[i] || o.Provider != "" || o.Group != nil || o.Planner != "" {
						t.Fatalf("agy 的规则不该对别家生效：%+v", o)
					}
				}
			}
			first := newAgentModelsCache().probeState(tc.agent)
			read(tc.mode, "", tc.models, "initialize", "session/resume", "session/close")
			if got := cache.probeState(tc.agent); got != first || !first.reusable || first.session == "" {
				t.Fatalf("probe was not reused: first=%+v now=%+v", first, got)
			}
			if tc.agent == "grok" {
				return
			}
			read("resume_error", wire.ModelsProbeSessionUnavailable, tc.models, "initialize", "session/resume")
			old := first
			old.newAt = time.Now().Add(-25 * time.Hour)
			if err := cache.setProbeState(tc.agent, old); err != nil {
				t.Fatal(err)
			}
			read("resume_error", "", tc.models, "initialize", "session/resume", "session/new", "session/close")
			if newAgentModelsCache().probeState(tc.agent).session == first.session {
				t.Fatal("replacement probe ID was not persisted")
			}
			read("update_only", "", tc.models, "initialize", "session/resume", "session/close")
			read("mode_only", wire.ModelsACPNoModelOption, tc.models, "initialize", "session/resume", "session/close")
			if rec := cache.data.Agents[tc.agent]; rec.Fails != 1 || cache.due(tc.agent, rec.CLIVer, rec.ReadAt.Add(9*time.Minute)) {
				t.Fatalf("missing model option must back off: %+v", rec)
			}
			if err := cache.setProbeState(tc.agent, acpProbeState{}); err != nil {
				t.Fatal(err)
			}
			read("login_required", "agent_login_required", tc.models, "initialize", "session/new")
			if err := cache.setProbeState(tc.agent, acpProbeState{}); err != nil {
				t.Fatal(err)
			}
			pid := read("hang", "handshake_timeout", tc.models, "initialize", "session/new")
			if runtime.GOOS != "windows" {
				group, err := os.FindProcess(-pid)
				if err != nil {
					t.Fatal(err)
				}
				if err := group.Signal(syscall.Signal(0)); !errors.Is(err, os.ErrProcessDone) {
					t.Fatalf("timed-out ACP process group %d was not reaped: %v", pid, err)
				}
			}
		})
	}
}

// T1: a binary reprobe replaces the facts it owns and keeps independently published fields.
func TestBinaryReprobePreservesAgentFactsOutsideProbe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode")
	if err := os.WriteFile(path, []byte("replaced binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := wire.AgentInfo{
		Name: "opencode", Vendor: "opencode", Installed: true, Path: path, Version: "1.8",
		Install: wire.AgentInstalling, InstallSource: wire.AgentInstallSourceManaged,
		Tier: "fixture", Status: "fixture-status",
		Features: map[string]string{"plugin.capability": "yes", agentFeatureOpencodeProbe: "old"},
	}
	discovered := wire.AgentInfo{
		Name: "opencode", Vendor: "opencode", Installed: true, Path: path, Version: "2.0",
		Features: map[string]string{agentFeatureOpencodeProbe: "new", agentFeatureOpencodeStandalone: "yes"},
	}
	link := RelayLink{
		agents: []wire.AgentInfo{before},
		modelsCache: &agentModelsCache{data: agentModelsFile{Agents: map[string]agentModelsRecord{
			"opencode": {BinStamp: "old stamp"},
		}}},
		modelsVersionProbe: func(context.Context, string, []string) wire.AgentInfo { return discovered },
	}
	fresh := link.refreshModelsBinaryVersions(t.Context(), []wire.AgentInfo{before})[0]
	want := before
	projectAgentCaps("opencode", &discovered)
	discovered = markDSRAgentCapabilities(markReadinessCapability([]wire.AgentInfo{discovered}))[0]
	want.Version = discovered.Version
	want.Features = map[string]string{"plugin.capability": "yes", agentFeatureOpencodeProbe: "new", agentFeatureOpencodeStandalone: "yes"}
	want.Caps = discovered.Caps
	want.RunIDEcho, want.Terminal, want.Readiness, want.DeliveredOn = discovered.RunIDEcho, discovered.Terminal, discovered.Readiness, discovered.DeliveredOn
	if !reflect.DeepEqual(fresh, want) || !reflect.DeepEqual(link.agents[0], want) {
		t.Fatalf("reprobe facts = %+v; stored = %+v; want %+v", fresh, link.agents[0], want)
	}
}
