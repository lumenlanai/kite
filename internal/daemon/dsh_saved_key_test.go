package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/lib/secrethpke"
	"github.com/lumenlanai/kite/wire"
)

// dshKeyFake 冒充 DSH 运行包：记下每次启动实际收到的钥匙环境和叠加配置；提问时按真实 DSH 的 ACP 形态回余额不足。
func dshKeyFake(capture string) {
	if slices.Contains(os.Args, "--dump-config") {
		fmt.Print(`- {id: llm-deepseek, config: {baseURL: "http://127.0.0.1:1"}}
- {id: web-search-deepseek, config: {apiKeyEnv: DEEPSEEK_API_KEY, apiKey: fake-literal}}
- {id: web-deepseek-api, config: {apiKeyEnv: DEEPSEEK_API_KEY}}
`)
		return
	}
	seen := map[string]string{"saved": os.Getenv(dshSavedKeyEnv), "plain": os.Getenv("DEEPSEEK_API_KEY")}
	for i, arg := range os.Args {
		if arg == "--patch" && i+1 < len(os.Args) {
			body, _ := os.ReadFile(os.Args[i+1])
			seen["patch"] += string(body)
		}
	}
	line, _ := json.Marshal(seen)
	_ = os.WriteFile(capture, line, 0o600)
	if slices.Contains(os.Args, "headless") {
		fmt.Println("ok")
		return
	}
	provider, model := dshFakePatchModel(seen["patch"])
	pair := dshFakePair(provider, model)
	flashPair := dshFakePair("deepseek-official", "deepseek-flash")
	proPair := dshFakePair("deepseek-official", "deepseek-v4-pro")
	choices := []dshConfigChoice{
		{Value: flashPair, Name: "DeepSeek-V4.1-Flash"},
		{Value: proPair, Name: "DeepSeek-V4-Pro"},
	}
	if pair != flashPair && pair != proPair {
		choices = append(choices, dshConfigChoice{Value: pair, Name: model})
	}
	state := dshConfigResult{SessionID: "native", ConfigOptions: []dshConfigOption{
		{ID: dshOptModel, Category: dshCategoryModel, CurrentValue: pair, Options: []dshConfigChoice{{Group: provider, Name: provider, Options: choices}}},
		{ID: dshOptEffort, Category: dshCategoryEffort, CurrentValue: "high", Options: []dshConfigChoice{
			{Value: "off", Name: "Off"}, {Value: "low", Name: "Low"}, {Value: "high", Name: "High"}, {Value: "max", Name: "Max"},
		}},
	}}
	image := provider == "deepseek-official" && model == "deepseek-flash"
	_ = acp.NewPeer(os.Stdout, os.Stdin, func(_ context.Context, req acp.Request) (any, *acp.Error) {
		switch req.Method {
		case "initialize":
			return map[string]any{"protocolVersion": 1, "agentInfo": map[string]string{"version": "0.2.1-rc.2-r3"},
				"agentCapabilities": map[string]any{"promptCapabilities": map[string]bool{"image": image}}}, nil
		case "session/new", "session/resume":
			return state, nil
		case "session/set_config_option":
			var params struct {
				ConfigID string `json:"configId"`
				Value    string `json:"value"`
			}
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return nil, &acp.Error{Code: -32602, Message: "bad config"}
			}
			for i := range state.ConfigOptions {
				if state.ConfigOptions[i].ID == params.ConfigID {
					state.ConfigOptions[i].CurrentValue = params.Value
				}
			}
			return state, nil
		case "session/prompt":
			return nil, &acp.Error{Code: -32603, Message: "Internal error: turn failed: Insufficient Balance",
				Data: json.RawMessage(`{"failure":{"code":"QUOTA","status":402,"requestId":"fake"}}`)}
		}
		return map[string]any{"protocolVersion": 1}, nil
	}, nil).Serve(context.Background())
}

func dshFakePair(provider, model string) string {
	raw, _ := json.Marshal([]string{provider, model})
	return string(raw)
}

func dshFakePatchModel(patch string) (string, string) {
	provider, model := "deepseek-official", "deepseek-v4-flash"
	if patch == "" {
		return provider, model
	}
	var entries []struct {
		ID     string         `yaml:"id"`
		Config map[string]any `yaml:"config"`
	}
	if yaml.Unmarshal([]byte(patch), &entries) == nil {
		for _, entry := range entries {
			if entry.ID != "acp" {
				continue
			}
			if value, ok := entry.Config["provider"].(string); ok && value != "" {
				provider = value
			}
			if value, ok := entry.Config["model"].(string); ok && value != "" {
				model = value
			}
		}
	}
	return provider, model
}

func dshPatchACPModel(patch string) (provider, model string, ok bool) {
	var entries []struct {
		ID     string         `yaml:"id"`
		Config map[string]any `yaml:"config"`
	}
	if yaml.Unmarshal([]byte(patch), &entries) != nil {
		return "", "", false
	}
	for _, entry := range entries {
		if entry.ID != "acp" {
			continue
		}
		provider, _ = entry.Config["provider"].(string)
		model, _ = entry.Config["model"].(string)
		return provider, model, true
	}
	return "", "", false
}

func dshPatchACPConfig(t *testing.T, patch string) map[string]any {
	t.Helper()
	var entries []struct {
		ID     string         `yaml:"id"`
		Config map[string]any `yaml:"config"`
	}
	if err := yaml.Unmarshal([]byte(patch), &entries); err != nil {
		t.Fatalf("patch is not YAML: %v\n%s", err, patch)
	}
	for _, entry := range entries {
		if entry.ID == "acp" {
			return entry.Config
		}
	}
	t.Fatalf("patch has no acp entry:\n%s", patch)
	return nil
}

func requireDSHACPModel(t *testing.T, patch, wantProvider, wantModel string) {
	t.Helper()
	provider, model, ok := dshPatchACPModel(patch)
	if !ok || provider != wantProvider || model != wantModel {
		t.Fatalf("patch has no acp %s/%s: provider=%q model=%q:\n%s", wantProvider, wantModel, provider, model, patch)
	}
}

type dshTestTeamChannel struct {
	daemonext.GatewayChannel
	selection daemonext.DSHSelection
}

func (c dshTestTeamChannel) ChildEnvironment(base []string, _ bool) ([]string, error) {
	return base, nil
}

func (c dshTestTeamChannel) DSHSelection(string) (daemonext.DSHSelection, error) {
	return c.selection, nil
}

// answerRuntimeKeys 替 relay 应答每一次取钥匙，交出的都是 runtimeSentinel。
func answerRuntimeKeys(t *testing.T, r *runtimeRig) *wire.AgentKeyVersion {
	version := &wire.AgentKeyVersion{BindingID: "rb_fixture", VaultVersion: 1}
	go func() {
		for n := 1; ; n++ {
			var f wire.Frame
			select {
			case <-t.Context().Done():
				return
			case f = <-r.frames:
			}
			switch f.Type {
			case wire.TypeAgentKeyRelease:
				var q wire.AgentKeyRelease
				_ = f.Decode(&q)
				pk, _ := unb64u(q.RecipientPK)
				ready := wire.AgentKeyReady{ReqID: q.ReqID, ReleaseID: fmt.Sprintf("sr_fixture%d", n), BindingID: version.BindingID, KeyVersion: version, AuthSeq: 1, ItemGeneration: 1, MachineEpoch: 1}
				aad, _ := secrethpke.RuntimeAAD(ready.ReleaseID, "user-夹具", version.BindingID, 1, 1, "m_fixture0001", 1, q.BootID, q.ReqID)
				enc, ct, _ := secrethpke.Seal(pk, []byte(secrethpke.RuntimeInfo), aad, []byte(runtimeSentinel))
				ready.Sealed = &wire.AgentKeySealed{Suite: secretSuiteID, Enc: b64u(enc), Ct: b64u(ct)}
				r.s.OnReady(ready)
			case wire.TypeAgentKeyDelivered:
				var d wire.AgentKeyDelivered
				_ = f.Decode(&d)
				r.s.OnConfirmed(wire.AgentKeyConfirmed{ReqID: d.ReqID, ReleaseID: d.ReleaseID})
			}
		}
	}()
	return version
}

// startKeyedDSH 经真实的开对话入口起 bin 指向的运行包；来源是云鸢保存时，钥匙由 answerRuntimeKeys 交出。
func startKeyedDSH(t *testing.T, ctx context.Context, home, bin string, source wire.AgentKeySource) (sup *ProcSupervisor, out *dshOut, version *wire.AgentKeyVersion, sid string) {
	t.Helper()
	lock, _ := agents.DSH()
	t.Setenv(dshBinEnv, bin)
	dshManagerMu.Lock()
	previous := dshManagerInst
	dshManagerInst = newManagedDSHManager(filepath.Join(home, "agents", "dsh"), lock)
	dshManagerMu.Unlock()
	t.Cleanup(func() { dshManagerMu.Lock(); dshManagerInst = previous; dshManagerMu.Unlock() })
	rig := newRuntimeRig(t)
	if source == wire.AgentKeySourceSaved {
		version = answerRuntimeKeys(t, rig)
	}
	out = &dshOut{}
	sup = NewProcSupervisor(ctx, &Config{MachineID: "m_fixture0001", Workspace: home, AgentBins: map[string]AgentSpec{"deepseek-harness": {Bin: bin}}}, out.emit, nil, zap.NewNop())
	sup.runtimeKeys = rig.s
	sup.state = &sessionStateStore{path: filepath.Join(home, string(source)+".json")}
	sid, err := sup.StartAgent(wire.SessionStart{Agent: "deepseek", Workspace: home, Transport: wire.SessionTransportACP, RequestID: "key-" + string(source), KeySource: source, KeyVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sup.acpSessionFor(sid).Close(); waitGroupTimeout(&sup.sessWG, closeAllSettleTimeout) })
	return sup, out, version, sid
}

// 保存的钥匙换专用变量名交给 DSH（对话与一次性运行）；本机登录照旧；余额不足要带着原因到达对话。
func TestDSHSavedKeyReachesRuntime(t *testing.T) {
	const localKey = "fake-local-key"
	home := t.TempDir()
	capture := filepath.Join(home, "seen.json")
	self, _ := os.Executable()
	for k, v := range map[string]string{"HOME": home, "DSH_HOME": filepath.Join(home, "dsh"), "XDG_CONFIG_HOME": home, "XDG_DATA_HOME": home,
		"DEEPSEEK_API_KEY": localKey, "KITE_DSH_KEY_FAKE": capture} {
		t.Setenv(k, v)
	}
	for _, source := range []wire.AgentKeySource{wire.AgentKeySourceSaved, wire.AgentKeySourceLocal} {
		t.Run(string(source), func(t *testing.T) {
			saved := source == wire.AgentKeySourceSaved
			check := func(entry string) {
				t.Helper()
				var seen map[string]string
				raw, err := os.ReadFile(capture)
				if err != nil || json.Unmarshal(raw, &seen) != nil {
					t.Fatalf("%s 没有起运行包: %v", entry, err)
				}
				_ = os.Remove(capture)
				patch := seen["patch"]
				wantACP := entry == "对话" || entry == "模型目录探测"
				provider, model, hasACP := dshPatchACPModel(patch)
				if wantACP && (!hasACP || provider != "deepseek-official" || model != "deepseek-flash") {
					t.Fatalf("%s 没有落到默认启用图片的模型补丁: provider=%q model=%q patch=%q", entry, provider, model, patch)
				}
				if !saved {
					if seen["saved"] != "" || seen["plain"] != localKey || strings.Contains(patch, "apiKeyEnv") {
						t.Fatalf("%s 本机登录时不该改钥匙来源: patch=%q", entry, patch)
					}
					return
				}
				if seen["saved"] != runtimeSentinel || seen["plain"] != "" {
					t.Fatalf("%s 保存的钥匙没有单独交出: 专用变量命中=%v 原变量为空=%v", entry, seen["saved"] == runtimeSentinel, seen["plain"] == "")
				}
				if strings.Count(patch, "apiKeyEnv: "+dshSavedKeyEnv) != 3 || !strings.Contains(patch, "http://127.0.0.1:1") ||
					strings.Contains(patch, "fake-literal") || strings.Contains(patch, runtimeSentinel) {
					t.Fatalf("%s 叠加配置不对: %q", entry, patch)
				}
			}
			sup, out, version, sid := startKeyedDSH(t, t.Context(), home, self, source)
			check("对话")
			if conn := sup.acpSessionFor(sid).imageConn(); conn == nil || !*conn {
				t.Fatal("默认模型对话没有声明图片能力")
			}
			sup.acpSessionFor(sid).Deliver(wire.TermDeliver{SessionID: sid, DeliveryID: "d1", Generation: "g1", Text: "hi"})
			var done wire.TurnDone
			eventuallyWithin(t, 20*time.Second, "turn.done", func() bool {
				frames := out.ofType(wire.TypeTurnDone)
				return len(frames) == 1 && frames[0].Decode(&done) == nil && out.last("d1") == "failed/agent_error"
			})
			var receipt wire.TermDelivered
			_ = out.ofType(wire.TypeTermDelivered)[len(out.ofType(wire.TypeTermDelivered))-1].Decode(&receipt)
			if done.Code != wire.DSRErrorAgentQuotaExhausted || !receipt.TurnDoneFollows {
				t.Fatalf("余额不足没有写明: code=%s turnDoneFollows=%v", done.Code, receipt.TurnDoneFollows)
			}
			// 断线重连按账本重放这条回执，标记要还在。
			sent := len(out.ofType(wire.TypeTermDelivered))
			sup.replayDeliveryOutcomes()
			receipts := out.ofType(wire.TypeTermDelivered)
			var replayed wire.TermDelivered
			_ = receipts[len(receipts)-1].Decode(&replayed)
			if len(receipts) == sent || replayed.Reason != wire.DeliverReasonAgentError || !replayed.TurnDoneFollows {
				t.Fatalf("重放的回执丢了标记: replayed=%v reason=%s turnDoneFollows=%v", len(receipts) > sent, replayed.Reason, replayed.TurnDoneFollows)
			}
			link := &RelayLink{cfg: sup.cfg, log: zap.NewNop(), ctx: t.Context(), remote: newRemoteInitiator(), runtimeKeys: sup.runtimeKeys, sup: sup}
			if resp := link.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "one-" + string(source), Agent: "deepseek", Prompt: "hi", KeySource: source, KeyVersion: version}); resp.Error != "" {
				t.Fatalf("一次性运行失败: %s %s", resp.ErrorCode, resp.Error)
			}
			check("一次性运行")
			launch, _ := resolveManagedLaunch("deepseek-harness")
			catalog, err := link.probeReadinessCatalog(t.Context(), launch, runtimePlan(source, version))
			check("模型目录探测")
			if err != nil || catalog == nil || catalog.Default.Model != `["deepseek-official","deepseek-flash"]` {
				t.Fatalf("模型目录探测没有以默认模型启动: %+v, %v", catalog, err)
			}
		})
	}

	t.Run("managed ACP launch model", func(t *testing.T) {
		home := t.TempDir()
		capture := filepath.Join(home, "seen.json")
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]string{"HOME": home, "DSH_HOME": filepath.Join(home, "dsh"), "XDG_CONFIG_HOME": home, "XDG_DATA_HOME": home, "KITE_DSH_KEY_FAKE": capture} {
			t.Setenv(k, v)
		}
		lock, _ := agents.DSH()
		t.Setenv(dshBinEnv, self)
		dshManagerMu.Lock()
		previous := dshManagerInst
		dshManagerInst = newManagedDSHManager(filepath.Join(home, "agents", "dsh"), lock)
		dshManagerMu.Unlock()
		t.Cleanup(func() { dshManagerMu.Lock(); dshManagerInst = previous; dshManagerMu.Unlock() })
		rig := newRuntimeRig(t)
		out := &dshOut{}
		cfg := &Config{MachineID: "m_fixture0001", Workspace: home, AgentBins: map[string]AgentSpec{"deepseek-harness": {Bin: self}}}
		sup := NewProcSupervisor(t.Context(), cfg, out.emit, nil, zap.NewNop())
		sup.runtimeKeys = rig.s
		sup.state = &sessionStateStore{path: filepath.Join(home, "state.json")}
		t.Cleanup(func() { sup.CloseAll(); waitGroupTimeout(&sup.sessWG, closeAllSettleTimeout) })
		readPatch := func() string {
			t.Helper()
			raw, err := os.ReadFile(capture)
			if err != nil {
				t.Fatal(err)
			}
			var seen map[string]string
			if err := json.Unmarshal(raw, &seen); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(capture)
			return seen["patch"]
		}
		start := func(model string) (string, string) {
			t.Helper()
			_ = os.Remove(capture)
			sid, err := sup.StartAgent(wire.SessionStart{Agent: "deepseek", Workspace: home, Transport: wire.SessionTransportACP, Model: model, KeySource: wire.AgentKeySourceLocal, RunID: "start"})
			if err != nil {
				t.Fatal(err)
			}
			return sid, readPatch()
		}
		closeSession := func(sid string) {
			t.Helper()
			if s := sup.acpSessionFor(sid); s != nil {
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			eventuallyWithin(t, 5*time.Second, "ACP process retired", func() bool { return sup.acpSessionFor(sid) == nil })
		}
		resume := func(sid string) string {
			t.Helper()
			_ = os.Remove(capture)
			if err := sup.ResumeSession(wire.SessionResume{SessionID: sid, RunID: "resume", KeySource: wire.AgentKeySourceLocal}); err != nil {
				t.Fatal(err)
			}
			return readPatch()
		}

		sid, patch := start(`["deepseek-official","deepseek-v4-pro"]`)
		requireDSHACPModel(t, patch, "deepseek-official", "deepseek-v4-pro")
		closeSession(sid)

		sid, patch = start(`["custom-provider","custom-vision"]`)
		requireDSHACPModel(t, patch, "custom-provider", "custom-vision")
		closeSession(sid)
		patch = resume(sid)
		requireDSHACPModel(t, patch, "custom-provider", "custom-vision")
		closeSession(sid)

		sid, _ = start("deepseek-v4-pro")
		closeSession(sid)
		patch = resume(sid)
		requireDSHACPModel(t, patch, "deepseek-official", "deepseek-v4-pro")
		closeSession(sid)

		sid, _ = start(`["deepseek-official","deepseek-v4-flash"]`)
		closeSession(sid)
		patch = resume(sid)
		requireDSHACPModel(t, patch, "deepseek-official", "deepseek-flash")
		closeSession(sid)

		sid, _ = start("deepseek-v4-pro")
		closeSession(sid)
		st, err := loadDSHState(sup.deliveryDir(sid))
		if err != nil {
			t.Fatal(err)
		}
		st.SelectedModel, st.Model = "", ""
		if err := saveDurableJSON(sup.deliveryDir(sid), dshStateFile, st); err != nil {
			t.Fatal(err)
		}
		patch = resume(sid)
		requireDSHACPModel(t, patch, "deepseek-official", "deepseek-flash")
		closeSession(sid)

		writePatch := func(path, body string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		profilePatch := filepath.Join(home, "dsh", "profiles", "acp", "cordis.patch.yml")
		homePatch := filepath.Join(home, "dsh", "cordis.patch.yml")
		writePatch(profilePatch, "- id: acp\n  config:\n    provider: custom-provider\n    model: custom-vision\n    timeout: 30\n")
		writePatch(homePatch, "- name: \"@deepseek-ai/dsh-acp\"\n  config:\n    provider: deepseek-official\n    model: deepseek-v4-flash\n    timeout: 45\n")
		sid, patch = start("")
		requireDSHACPModel(t, patch, "deepseek-official", "deepseek-flash")
		if got := fmt.Sprint(dshPatchACPConfig(t, patch)["timeout"]); got != "45" {
			t.Fatalf("acp extra field = %q, want 45:\n%s", got, patch)
		}
		closeSession(sid)
		if err := os.Remove(homePatch); err != nil {
			t.Fatal(err)
		}
		sid, patch = start("")
		if _, _, ok := dshPatchACPModel(patch); ok {
			t.Fatalf("local user acp config was overridden:\n%s", patch)
		}
		closeSession(sid)
		if err := os.Remove(profilePatch); err != nil {
			t.Fatal(err)
		}

		rig.s.containerChannel = "team"
		rig.s.gateway.Store(&platformGateway{channel: dshTestTeamChannel{selection: argvSelectionFixture{patch: []dshPatchEntry{{ID: "llm-deepseek-account", Name: "account"}}}}})
		cfg.ContainerChannel = "team"
		sid, patch = start("")
		if !strings.Contains(patch, "id: llm-deepseek-account") {
			t.Fatalf("team selection patch missing:\n%s", patch)
		}
		if _, _, ok := dshPatchACPModel(patch); ok {
			t.Fatalf("team channel gained the non-team default model patch:\n%s", patch)
		}
		closeSession(sid)
		rig.s.gateway.Store(nil)
		cfg.ContainerChannel = ""
	})

	t.Run("env and cordis patch layering", func(t *testing.T) {
		unixHome, winProfile := "/home/unix", "/profiles/windows"
		if got := dshHomePathForOS([]string{"DSH_HOME=/first", "DSH_HOME=/last"}, "linux"); got != "/last" {
			t.Fatalf("repeated DSH_HOME = %q, want /last", got)
		}
		if got := dshEnvValue([]string{"HOME=/first", "HOME=/last"}, "HOME", "linux"); got != "/last" {
			t.Fatalf("repeated HOME = %q, want /last", got)
		}
		if got := dshHomePathForOS([]string{"DSH_HOME=/right", "dsh_home=/wrong", "HOME=" + unixHome}, "linux"); got != "/right" {
			t.Fatalf("unix case-folded DSH_HOME = %q, want /right", got)
		}
		if got := dshHomePathForOS([]string{"dsh_home=/wrong", "HOME=" + unixHome}, "linux"); got != filepath.Join(unixHome, ".dsh") {
			t.Fatalf("unix lowercase dsh_home = %q", got)
		}
		if got := dshHomePathForOS([]string{"HOME=" + unixHome, "USERPROFILE=" + winProfile}, "linux"); got != filepath.Join(unixHome, ".dsh") {
			t.Fatalf("unix used USERPROFILE: %q", got)
		}
		if got := dshHomePathForOS([]string{"HOME=" + unixHome, "USERPROFILE=" + winProfile}, "windows"); got != filepath.Join(winProfile, ".dsh") {
			t.Fatalf("windows did not prefer USERPROFILE: %q", got)
		}
		if got := dshHomePathForOS([]string{"HOME=" + unixHome, "userprofile=" + winProfile}, "windows"); got != filepath.Join(winProfile, ".dsh") {
			t.Fatalf("windows lowercase userprofile = %q", got)
		}
		if got := dshHomePathForOS([]string{"HOME=" + unixHome, "USERPROFILE="}, "windows"); got != filepath.Join(unixHome, ".dsh") {
			t.Fatalf("windows fallback HOME = %q", got)
		}

		home := t.TempDir()
		profilePath := filepath.Join(home, "profiles", "acp", "cordis.patch.yml")
		homePath := filepath.Join(home, "cordis.patch.yml")
		writePatch := func(path, body string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		env := []string{"DSH_HOME=" + home}
		configured := func() bool {
			return dshACPConfigConfigured(dshUserACPConfigForOS(env, home, "linux"))
		}
		defaultConfig := func() *yaml.Node {
			t.Helper()
			patch := dshACPDefaultPatch(env, home)
			if len(patch) != 1 {
				t.Fatalf("default patch entries = %d, want 1", len(patch))
			}
			config, ok := patch[0].Config.(*yaml.Node)
			if !ok || config == nil || dshACPConfigValue(config, "provider") != "deepseek-official" || dshACPConfigValue(config, "model") != "deepseek-flash" {
				t.Fatalf("default patch config = %#v", patch[0].Config)
			}
			return config
		}

		writePatch(profilePath, "- id: acp\n  config:\n    provider: custom-provider\n    model: custom-vision\n    timeout: 30\n")
		writePatch(homePath, "- name: \"@deepseek-ai/dsh-acp\"\n  config:\n    provider: deepseek-official\n    model: deepseek-v4-flash\n    timeout: 45\n")
		if configured() {
			t.Fatal("home layer did not override profile layer")
		}
		if got := dshACPConfigValue(defaultConfig(), "timeout"); got != "45" {
			t.Fatalf("preserved acp config timeout = %q, want 45", got)
		}

		if err := os.Remove(homePath); err != nil {
			t.Fatal(err)
		}
		writePatch(profilePath, strings.Join([]string{
			"- id: acp\n  config: {provider: custom-provider, model: custom-vision}",
			"- id: acp\n  config: {provider: deepseek-official}",
		}, "\n")+"\n")
		if configured() {
			t.Fatal("later provider-only official patch did not invalidate the custom model")
		}
		defaultConfig()

		writePatch(profilePath, "- id: acp\n  config: {provider: custom-provider, model: custom-vision}\n"+strings.Repeat("#", 1<<20+1))
		if configured() {
			t.Fatal("oversized user patch was read past the limit")
		}
		defaultConfig()

		for _, body := range []string{"- id: acp\n  config: [\n", "", "[]\n"} {
			writePatch(profilePath, body)
			if configured() {
				t.Fatalf("corrupt or empty user patch treated as configured: %q", body)
			}
			defaultConfig()
		}
		writePatch(profilePath, "- name: \"@deepseek-ai/dsh-acp\"\n  config: {provider: custom-provider, model: custom-vision}\n")
		if !configured() || dshACPDefaultPatch(env, home) != nil {
			t.Fatal("name-matched custom provider was not preserved")
		}
	})
}
