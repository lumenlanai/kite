package relay

// KZ2 v3 R5.8 / M1 / I8，C8 / C9：按厂商分组、对话中换模型能力、1.x 原因码、读回模型进快照。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/convproj"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestOpenCodeModelOptionsAndSwitch(t *testing.T) {
	app := newTestApp()
	const owner, oc, oc1, ds, sid = "alice", "PC-OC", "PC-OC1", "PC-DS", "s_oc_1"
	ctx, yes := context.Background(), true
	// G6：目录项里 provider 是显式字段（键只用于比较，不拆）；opencode 带注入的固定名字，huggingface 不带，当作「没有名字的来源」的对照。
	models := []string{"opencode/deepseek-v4.1-flash-free", "huggingface/deepseek-ai/DeepSeek-R1", "opencode/big-pickle"}
	ocOptions := []wire.ModelOption{
		{Key: models[0], Provider: "opencode", Model: "deepseek-v4.1-flash-free", Native: models[0], ProviderLabel: "OpenCode Zen"},
		{Key: models[1], Provider: "huggingface", Model: "deepseek-ai/DeepSeek-R1", Native: models[1]},
		{Key: models[2], Provider: "opencode", Model: "big-pickle", Native: models[2], ProviderLabel: "OpenCode Zen"},
	}
	standalone := map[string]string{wire.AgentFeatureOpencodeStandalone: "yes"}
	_ = app.agentKeys.Recheck(ctx, owner, true) // 先于挂机器：首次核出会作废这个账号名下已有的核实结果
	dc := seedOwnedMachine(app, owner, oc, "")
	app.registry.Connect(oc, "host", "~/work", []AgentInfo{{Name: "opencode", Vendor: "opencode", Installed: true, State: AgentIdle, Version: "2.2.6", Models: models, ModelOptions: ocOptions, Features: standalone},
		{Name: "claude", Vendor: "claude-code", Installed: true, State: AgentIdle, Models: []string{"claude-opus-5-5"}}}, MachineScope{})
	dc.opencodeEffortCap = true
	dc1 := seedOwnedMachine(app, owner, oc1, "")
	app.registry.Connect(oc1, "host", "~/work", []AgentInfo{{Name: "opencode", Vendor: "opencode", Installed: true, State: AgentIdle, Version: "1.18.15", Models: models}}, MachineScope{})
	dc1.opencodeEffortCap = true
	dsc := seedOwnedMachine(app, owner, ds, "")
	app.registry.Connect(ds, "host", "~/work", []AgentInfo{{Name: "deepseek", Vendor: "deepseek-harness", Installed: true, State: AgentIdle, Readiness: &yes}}, MachineScope{})
	dsc.dshACPCap = true
	dsModels := []string{`["deepseek-official","deepseek-v4-flash"]`, `["gateway","deepseek-v4"]`, `["deepseek-official","deepseek-v4-pro"]`}
	catalog := &wire.ReadinessCatalog{Default: wire.ReadinessSelection{Model: dsModels[0]}}
	for _, m := range dsModels {
		catalog.Models = append(catalog.Models, wire.ReadinessModel{ID: m, Efforts: []string{}})
	}
	now := time.Now().UnixMilli()
	if err := app.agentReadiness.store.Put(ctx, wire.AgentReadiness{Version: 1, CheckID: "rd_1", MachineID: ds, Agent: "deepseek", Ready: true,
		CheckedAt: now, ExpiresAt: now + wire.AgentReadinessTTLMillis, Items: []wire.ReadinessItem{}, Catalog: catalog}); err != nil {
		t.Fatal(err)
	}

	rows := map[string]modelOptionView{}
	for _, row := range app.modelOptionsFor(ctx, owner) {
		rows[row.MachineID+"/"+row.Agent] = row
	}
	want := []modelGroupView{{Provider: "opencode", Models: []string{models[0], models[2]}}, {Provider: "huggingface", Models: []string{models[1]}}}
	if row := rows[oc+"/opencode"]; !row.Supported || !reflect.DeepEqual(row.ModelGroups, want) || !reflect.DeepEqual(row.Models, models) {
		t.Fatalf("OpenCode 2.x 应按目录里显式的 provider 分组、组内是完整键：%+v", row)
	}
	// MCP / 网页拿到的是序列化后的字段：注入的名字原样出现，没名字的来源写「其他来源」，Native 不外露，model 字段可原样回填。
	raw, _ := json.Marshal(rows[oc+"/opencode"])
	var shown struct {
		ModelOptions []map[string]any `json:"modelOptions"`
	}
	if err := json.Unmarshal(raw, &shown); err != nil || len(shown.ModelOptions) != 3 {
		t.Fatalf("modelOptions 应与 models 同序同数：%v %s", err, raw)
	}
	for i, wantRow := range []struct{ key, provider, model, providerLabel string }{
		{"opencode/deepseek-v4.1-flash-free", "opencode", "deepseek-v4.1-flash-free", "OpenCode Zen"},
		{"huggingface/deepseek-ai/DeepSeek-R1", "huggingface", "deepseek-ai/DeepSeek-R1", "其他来源"},
		{"opencode/big-pickle", "opencode", "big-pickle", "OpenCode Zen"},
	} {
		got := shown.ModelOptions[i]
		if _, leaked := got["native"]; leaked || got["key"] != wantRow.key || got["provider"] != wantRow.provider || got["model"] != wantRow.model || got["providerLabel"] != wantRow.providerLabel {
			t.Fatalf("第 %d 项视图不对（原生值不该外露）：%v", i, got)
		}
	}
	wantDS := []modelGroupView{{Provider: "deepseek-official", Models: []string{"deepseek-official/deepseek-v4-flash", "deepseek-official/deepseek-v4-pro"}}, {Provider: "gateway", Models: []string{"gateway/deepseek-v4"}}}
	if row := rows[ds+"/deepseek"]; !reflect.DeepEqual(row.ModelGroups, wantDS) || !reflect.DeepEqual(row.Models, []string{"deepseek-official/deepseek-v4-flash", "gateway/deepseek-v4", "deepseek-official/deepseek-v4-pro"}) {
		t.Fatalf("DeepSeek 旧数组目录应在收入口换成键，并按显式 provider 分组：%+v", row)
	}
	if row := rows[oc+"/claude"]; row.ModelGroups != nil {
		t.Fatalf("不按厂商聚合的智能体不该有分组：%+v", row.ModelGroups)
	}
	if row := rows[oc1+"/opencode"]; row.Supported || row.UpgradeRequired || row.Reason != convproj.ReasonVersionUnsupported {
		t.Fatalf("OpenCode 1.x 应 supported=false、reason=version_unsupported：%+v", row)
	}

	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{SessionID: sid, MachineID: oc, Agent: "opencode", Vendor: "opencode", Workspace: "~/work", TUI: true})
	session, _ := app.sessions.Get(sid)
	if app.switchCapability(ctx, session) {
		t.Fatal("daemon 没声明 opencode.switch-model.v1 时不该能换模型")
	}
	dc.opencodeSwitchCap = true
	if !app.switchCapability(ctx, session) {
		t.Fatal("声明了 opencode.switch-model.v1 的 2.x 对话应能换模型")
	}

	// C8 / Q1：读回帧带了模型就用帧里的（起会话即读回、终端里自己换的），没带才沿用旧值。
	for _, step := range []struct{ frame, want string }{{"opencode/big-pickle", "opencode/big-pickle"}, {"", "opencode/big-pickle"}} {
		if _, err := app.sessions.SetRuntimeOptions(sid, wire.RuntimeOptions{Model: step.frame, Effort: "high", Source: wire.RuntimeSourceReadback, At: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if s, _ := app.sessions.Get(sid); s.RuntimeOptions == nil || s.RuntimeOptions.Model != step.want || s.RuntimeOptions.Source != wire.RuntimeSourceReadback {
			t.Fatalf("帧模型 %q：快照应为 %q（opencode_readback），得 %+v", step.frame, step.want, s.RuntimeOptions)
		}
	}
	// 同一上行入口处理 Claude 终端自行改深度的增量帧；get_session 与网页共享此快照。
	const claudeSID = "s_claude_options"
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{SessionID: claudeSID, MachineID: oc, Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, Model: "claude-opus-5-5", Effort: "high"})
	frame, err := wire.NewFrame(wire.TypeSessionRuntimeOptions, wire.SessionRuntimeOptions{SessionID: claudeSID, Options: wire.RuntimeOptions{Effort: "medium", Source: "user_switch", At: time.Now().UTC()}})
	if err != nil {
		t.Fatal(err)
	}
	app.handleRuntimeOptions(oc, frame)
	claude, _ := app.sessions.Get(claudeSID)
	view := app.sessionToolViewOf(claude, sessionPendingIndex{})
	if view.EffortEffective != "medium" || view.RuntimeOptions == nil || view.RuntimeOptions.Effort != "medium" || view.RuntimeOptions.Model != "claude-opus-5-5" {
		t.Fatalf("Claude incremental effort readback lost: %+v", view)
	}
}

func TestModelOptionsPreferLiveReadOverSnapshot(t *testing.T) {
	app := newTestApp()
	ctx := context.Background()
	const owner, machine = "alice", "PC-live-models"
	dc := seedOwnedMachine(app, owner, machine, "")
	if err := app.agentOptions.PutAgentRunOptions(ctx, agentRunOptionsSnapshot{MachineID: machine, Agent: "codex", Status: wire.AgentRunOptionsOK, Models: []string{"gpt-6.1"}, ProbedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	read := &wire.ModelsRead{Status: wire.AgentRunOptionsUnavailable, Code: "empty_list"}
	app.registry.Connect(machine, "host", "~/work", []AgentInfo{{Name: "codex", Vendor: "codex", Installed: true, ModelsRead: read}}, MachineScope{})
	found := false
	for _, row := range app.modelOptionsFor(ctx, owner) {
		if row.MachineID == machine && row.Agent == "codex" {
			found = true
			if len(row.Models) != 0 {
				t.Fatalf("online empty read fell back to old snapshot: %v", row.Models)
			}
		}
	}
	if !found {
		t.Fatal("missing codex model options row")
	}
	for _, tc := range []struct{ status, code, want string }{
		{"", "", "never"},
		{wire.AgentRunOptionsUnavailable, "manual_failure", "failed"},
	} {
		app.registry.Connect(machine, "host", "~/work", []AgentInfo{{Name: "codex", Vendor: "codex", Installed: true, ModelsRead: &wire.ModelsRead{Status: tc.status, Code: tc.code}}}, MachineScope{})
		found = false
		for _, row := range app.modelOptionsFor(ctx, owner) {
			if row.MachineID == machine && row.Agent == "codex" {
				found = true
				if row.ReadState != tc.want || len(row.Models) != 0 {
					t.Fatalf("status %q: %+v", tc.status, row)
				}
			}
		}
		if !found {
			t.Fatal("missing codex row")
		}
	}
	app.hub.removeDaemon(machine, dc)
	if got := app.reportedAgentModels(ctx, machine, "codex"); !reflect.DeepEqual(got, []string{"gpt-6.1"}) {
		t.Fatalf("offline snapshot should remain available: %v", got)
	}
}

// C12: real HTTP output freezes the fixtures consumed by ChatPane C11 tests.
func TestModelOptionsReadsCacheOnlyAndStates(t *testing.T) {
	ctx := context.Background()
	app := newTestApp()
	useTestWebAuthn(app, stubWebAuthn{})
	const owner, machine = "user-alice", "PC-model-options"
	dc := seedOwnedMachine(app, owner, machine, "")
	dc.ttyModelCap, dc.ttyEffortCap = true, true
	catalogRaw, err := os.ReadFile("../daemon/testdata/codex-models-cache.json")
	if err != nil {
		t.Fatal(err)
	}
	var catalog struct {
		Models []struct{ Slug, Visibility string }
	}
	if err := json.Unmarshal(catalogRaw, &catalog); err != nil {
		t.Fatal(err)
	}
	var models []string
	for _, model := range catalog.Models {
		if model.Visibility == "list" {
			models = append(models, model.Slug)
		}
	}
	if len(models) != 8 {
		t.Fatalf("real Codex catalog changed: %v", models)
	}
	router := gin.New()
	app.RegisterRoutes(router)
	get := func(r *gin.Engine) []byte {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/model-options", nil)
		req.Header.Set("Authorization", "Bearer alice")
		reqCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		req = req.WithContext(reqCtx)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("GET /model-options: %d %s", w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	at := time.Date(2026, 11, 12, 2, 0, 0, 0, time.UTC)
	for _, state := range []string{modelsReadReading, modelsReadOK, modelsReadFailed} {
		read := &wire.ModelsRead{Status: wire.AgentRunOptionsOK, CLIVer: "codex-cli 0.167.0", At: at, Reading: state == modelsReadReading}
		list, efforts := models, []string{"low", "medium", "high", "xhigh"}
		if state == modelsReadReading {
			list, efforts = nil, nil
			read.Status = ""
		}
		if state == modelsReadFailed {
			read.Status, read.Code = wire.AgentRunOptionsUnavailable, wire.ModelsCatalogStale
		}
		app.registry.Connect(machine, "fixture-host", "/work/kite", []AgentInfo{
			{Name: "codex", Vendor: "codex", Installed: true, Version: "codex-cli 0.167.0", Models: list, Efforts: efforts, ModelsRead: read},
			{Name: "claude", Vendor: "claude-code", Installed: true, Version: "2.1.322 (Claude Code)", Models: []string{"opus[1m]", "fable", "sonnet", "haiku"}, Efforts: []string{"low", "medium", "high", "xhigh", "max"}, ModelsRead: &wire.ModelsRead{Status: wire.AgentRunOptionsOK, CLIVer: "2.1.322 (Claude Code)", At: at}},
		}, MachineScope{})
		body := get(router)
		var response struct {
			Models []modelOptionView `json:"modelOptions"`
		}
		if err := json.Unmarshal(body, &response); err != nil {
			t.Fatal(err)
		}
		if len(response.Models) != 2 {
			t.Fatalf("missing visible machine rows: %s", body)
		}
		row := response.Models[1]
		if row.Agent != "codex" || row.ReadState != state || row.CLIVersion != read.CLIVer || row.ReadAt == "" {
			t.Fatalf("state/identity lost: %+v", row)
		}
		if state == modelsReadFailed && len(row.Models) != 8 {
			t.Fatal("failed read lost successful catalog")
		}
		fixture := filepath.Join("../../web/src/components/chat/__fixtures__", "model-options-"+state+".json")
		var pretty any
		_ = json.Unmarshal(body, &pretty)
		golden, _ := json.MarshalIndent(pretty, "", "  ")
		golden = append(golden, '\n')
		if os.Getenv("UPDATE_MODEL_OPTIONS_FIXTURES") == "1" {
			if err := os.WriteFile(fixture, golden, 0600); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(fixture)
		if err != nil {
			t.Fatal(err)
		}
		if string(want) != string(golden) {
			t.Fatalf("%s differs from HTTP response", fixture)
		}
	}
	// Reading with a previous list, and never without daemon evidence (no relay inference).
	for _, reading := range []bool{true, false} {
		state, _ := modelsReadState(AgentInfo{ModelsRead: &wire.ModelsRead{Reading: reading}}, reading)
		want := modelsReadNever
		if reading {
			want = modelsReadReading
		}
		if state != want {
			t.Fatalf("daemon evidence: %s != %s", state, want)
		}
	}
	ds := newTestApp()
	useTestWebAuthn(ds, stubWebAuthn{})
	_ = ds.agentKeys.Recheck(ctx, owner, true)
	dsdc := seedOwnedMachine(ds, owner, "PC-DS-options", "")
	dsdc.dshACPCap = true
	yes := true
	ds.registry.Connect("PC-DS-options", "fixture-host", "/work/kite", []AgentInfo{{Name: "deepseek", Vendor: "deepseek-harness", Installed: true, Readiness: &yes}}, MachineScope{})
	expired := time.Now().Add(-time.Minute).UnixMilli()
	if err := ds.agentReadiness.store.Put(ctx, wire.AgentReadiness{Version: 1, CheckID: "rd_old_options", MachineID: "PC-DS-options", Agent: "deepseek", Ready: true, CheckedAt: expired - wire.AgentReadinessTTLMillis, ExpiresAt: expired, Items: []wire.ReadinessItem{}, Catalog: &wire.ReadinessCatalog{Default: wire.ReadinessSelection{Model: "deepseek-v4"}, Models: []wire.ReadinessModel{{ID: "deepseek-v4", Efforts: []string{}}}}}); err != nil {
		t.Fatal(err)
	}
	drain(dsdc)
	dsrouter := gin.New()
	ds.RegisterRoutes(dsrouter)
	var stale struct {
		Models []modelOptionView `json:"modelOptions"`
	}
	if err := json.Unmarshal(get(dsrouter), &stale); err != nil {
		t.Fatal(err)
	}
	if len(stale.Models) != 1 || !reflect.DeepEqual(stale.Models[0].Models, []string{"deepseek-v4"}) {
		t.Fatalf("GET waited on live verification instead of returning stale facts: %+v", stale)
	}
	ds.agentReadiness.stateMu.Lock()
	kicked := len(ds.agentReadiness.kicked)
	ds.agentReadiness.stateMu.Unlock()
	if kicked != 1 {
		t.Fatal("expired result did not queue one background verification")
	}
	// MCP and templates call exactly these same cache-only row producers.
	if len(ds.modelOptionsFor(ctx, owner)[0].Models) != 1 || len(ds.effortOptionsFor(ctx, owner)) != 1 {
		t.Fatal("shared read entry lost stale options")
	}
}

func TestImageConnRefreshedOnResume(t *testing.T) {
	for _, withImage := range []bool{false, true} {
		app := newTestApp()
		frame := wire.SessionStarted{SessionID: "s-image", MachineID: "m-image", Agent: "deepseek", Transport: wire.SessionTransportACP,
			RuntimeOptions: &wire.RuntimeOptions{Source: "startup", Model: "deepseek-flash", At: time.Now(), ImageConn: new(false)}}
		if err := app.sessions.start(frame, ""); err != nil {
			t.Fatal(err)
		}
		old, _ := app.sessions.Get(frame.SessionID)
		frame.RuntimeOptions = nil
		if withImage {
			frame.RuntimeOptions = &wire.RuntimeOptions{Source: "startup", At: time.Now(), ImageConn: new(true)}
		}
		if err := app.sessions.start(frame, ""); err != nil {
			t.Fatal(err)
		}
		current, _ := app.sessions.Get(frame.SessionID)
		if current.RuntimeOptions.ImageConn == nil || *current.RuntimeOptions.ImageConn != withImage || *old.RuntimeOptions.ImageConn {
			t.Fatalf("with incoming image capability %t: previous=%+v current=%+v", withImage, old.RuntimeOptions, current.RuntimeOptions)
		}
	}
}

func TestACPAgentModelOptionsAndStartGate(t *testing.T) {
	const owner, machine, agent = "user-alice", "acp-models-machine", "antigravity"
	models := []string{"gemini-4-neon", "gemini-4-carbon"}
	app := newTestApp()
	app.fleetCoalescer = nil // Broadcast on this goroutine; the test rewrites daemon capabilities below.
	useTestWebAuthn(app, stubWebAuthn{})
	dc := seedOwnedMachine(app, owner, machine, "")
	dc.agentACPCap, dc.acpModelCap = true, true
	web := fakeWebConn(owner, false)
	app.hub.addWeb(web)
	router := gin.New()
	app.RegisterRoutes(router)
	setOptions := func(values []string, read *wire.ModelsRead) {
		app.registry.Connect(machine, "fixture-host", "/work", []AgentInfo{{
			Name: agent, Vendor: agent, Installed: true, State: AgentIdle,
			Caps: &wire.AgentCaps{ACP: true}, Models: values, ModelsRead: read,
		}}, MachineScope{})
	}
	get := func() modelOptionView {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/model-options", nil)
		req.Header.Set("Authorization", "Bearer alice")
		router.ServeHTTP(w, req)
		var result struct {
			Models []modelOptionView `json:"modelOptions"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Models) != 1 {
			t.Fatalf("GET /v1/model-options: %d %s", w.Code, w.Body.String())
		}
		return result.Models[0]
	}
	setOptions(models, nil)
	if row := get(); !row.Supported || row.UpgradeRequired || !reflect.DeepEqual(row.Models, models) || row.ReadState != "ok" {
		t.Fatalf("ACP model options: %+v", row)
	}
	failed := &wire.ModelsRead{Status: wire.AgentRunOptionsUnavailable, Code: "agent_login_required"}
	setOptions(nil, failed)
	if row := get(); row.ReadState != "never" || row.Reason != failed.Code || len(row.Models) != 0 {
		t.Fatalf("ACP without a catalog: %+v", row)
	}
	setOptions(models, failed)
	if row := get(); row.ReadState != "ok" || row.Reason != "" || !reflect.DeepEqual(row.Models, models) {
		t.Fatalf("ACP with a saved catalog: %+v", row)
	}
	for _, tc := range []struct {
		model, code string
		cap         bool
	}{
		{models[1], "", true},
		{"missing-model", errModelInvalid, true},
		{models[1], errModelUpgradeRequired, false},
	} {
		dc.acpModelCap = tc.cap
		drain(web)
		drain(dc)
		app.handleWebCommand(owner, mustFrame(t, wire.TypeSessionStart, wire.SessionStart{
			RequestID: "acp-model-" + tc.code, MachineID: machine, Agent: agent, Model: tc.model,
		}))
		var starts int
		for _, frame := range collectDaemonFrames(dc) {
			if frame.Type == wire.TypeSessionStart {
				var start wire.SessionStart
				if frame.Decode(&start) != nil || start.Model != tc.model || start.Transport != wire.SessionTransportACP {
					t.Fatalf("unexpected start: %+v", start)
				}
				starts++
			}
		}
		if tc.code == "" && starts != 1 || tc.code != "" && starts != 0 {
			t.Fatalf("unexpected starts=%d for %q", starts, tc.code)
		}
		if tc.code != "" {
			var failure wire.SessionError
			for _, frame := range collectDaemonFrames(web) {
				if frame.Type == wire.TypeSessionError {
					_ = frame.Decode(&failure)
				}
			}
			if failure.Code != tc.code {
				t.Fatalf("start failure=%+v, want %q", failure, tc.code)
			}
		}
	}
	if row := get(); row.Supported || len(row.Models) != 0 {
		t.Fatalf("old ACP daemon advertised model selection: %+v", row)
	}
	const sid = "s_acp_switch_options"
	dc.switchModelCap, dc.acpSwitchCap = true, true
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{
		SessionID: sid, MachineID: machine, Agent: agent, Vendor: agent, Workspace: "/work", Transport: wire.SessionTransportACP,
		RuntimeOptions: &wire.RuntimeOptions{Source: wire.RuntimeSourceStartup, At: time.Now(), Model: models[0], Choices: &wire.RuntimeChoices{
			Models: []wire.RuntimeChoice{{Value: models[0]}, {Value: models[1]}}, Efforts: []wire.RuntimeChoice{{Value: "low"}},
		}},
	})
	session, _ := app.sessions.Get(sid)
	if view := app.decorateSessionSwitch(nil, session); view.SwitchModel == nil || !view.SwitchModel.Available {
		t.Fatalf("ACP with session choices must be available: %+v", view.SwitchModel)
	}
	for _, tc := range []struct {
		args sessionToolArgs
		code string
	}{
		{sessionToolArgs{Model: "outside-catalogue", AcknowledgeQualityImpact: true}, errSwitchModelNotListed},
		{sessionToolArgs{Effort: "high"}, errSwitchEffortNotListed},
	} {
		if _, err := app.executeSessionSwitchTool(t.Context(), owner, session, sessiontools.SwitchModel, tc.args); err == nil || err.Error() != tc.code {
			t.Fatalf("MCP switch got %v, want %s", err, tc.code)
		}
	}
	drain(dc)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+sid+"/switch",
		strings.NewReader(`{"model":"gemini-4-carbon","effort":"medium","acknowledgeQualityImpact":true}`))
	req.Header.Set("Authorization", "Bearer alice")
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	var result struct{ Request switchView }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Request.State != switchApplying {
		t.Fatalf("ACP switch POST: %d %s", w.Code, w.Body.String())
	}
	var sent wire.SessionSwitchModel
	for _, frame := range collectDaemonFrames(dc) {
		if frame.Type == wire.TypeSessionSwitchModel {
			_ = frame.Decode(&sent)
		}
	}
	if sent.SessionID != sid || sent.Model != models[1] || sent.Effort != "medium" {
		t.Fatalf("switch downlink = %+v", sent)
	}
	dc.acpSwitchCap = false
	if app.decorateSessionSwitch(nil, session).SwitchModel.Available {
		t.Fatal("old ACP daemon must not advertise switching")
	}
	if _, err := app.executeSessionSwitchTool(t.Context(), owner, session, sessiontools.SwitchModel, sessionToolArgs{Effort: "low"}); err == nil || err.Error() != errSwitchUnsupported {
		t.Fatalf("old ACP daemon MCP switch = %v", err)
	}
	dc.acpSwitchCap = true
	options := *session.RuntimeOptions
	options.Choices = &wire.RuntimeChoices{Efforts: []wire.RuntimeChoice{{Value: "low"}}}
	session.RuntimeOptions = &options
	if !app.decorateSessionSwitch(nil, session).SwitchModel.Available {
		t.Fatal("ACP with effort choices alone must advertise switching")
	}
	unverified := session
	unverified.Agent, unverified.Vendor = "kiro", "kiro"
	if app.decorateSessionSwitch(nil, unverified).SwitchModel.Available {
		t.Fatal("ACP switching must remain closed to unverified vendors")
	}
	app.plugins = append(app.plugins, mcpTestWorkspacePolicy{RelayPlugin: frameTestPlugin{name: "switch-team"}})
	const teamMachine = "m-mcp-team-space"
	teamDaemon := seedOwnedMachine(app, owner, teamMachine, "")
	teamDaemon.dshACPCap, teamDaemon.switchModelCap, teamDaemon.acpSwitchCap = true, true, true
	app.registry.Connect(teamMachine, "host", "/work", []AgentInfo{{
		Name: "deepseek", Vendor: "deepseek-harness", Installed: true, Readiness: new(true),
	}}, MachineScope{})
	// 团队 DSH 换模型：旧 daemon 收 ACP 数组串；新 daemon 收键（由 SwitchModel 按会话目录还原）。
	teamDaemon.modelKeyCap = true
	if got, err := app.modelOnWire(teamMachine, teamDaemon, wire.TypeSessionSwitchModel, "deepseek", "deepseek-official/deepseek-v4-pro"); err != nil || got != "deepseek-official/deepseek-v4-pro" {
		t.Fatalf("新 daemon 的团队换模型应收键：%q %v", got, err)
	}
	teamDaemon.modelKeyCap = false
	if got, err := app.modelOnWire(teamMachine, teamDaemon, wire.TypeSessionSwitchModel, "deepseek", "deepseek-official/deepseek-v4-pro"); err != nil || got != `["deepseek-official","deepseek-v4-pro"]` {
		t.Fatalf("旧 daemon 的团队换模型应收数组串：%q %v", got, err)
	}
	team := session
	team.MachineID, team.Agent, team.Vendor = teamMachine, "deepseek", "deepseek-harness"
	teamView := app.decorateSessionSwitch(nil, team)
	if !teamView.SwitchModel.Available || teamView.RuntimeOptions.Choices != nil || team.RuntimeOptions.Choices == nil {
		t.Fatalf("team DSH must keep the team catalogue without exposing session choices: %+v", teamView)
	}
	options.Choices = nil
	session.RuntimeOptions = &options
	if app.decorateSessionSwitch(nil, session).SwitchModel.Available {
		t.Fatal("ACP without choices must not advertise switching")
	}
}

// G4：没声明 model.key.v1 的旧 daemon——目录在收入口换成键，向它下发的三类帧（起会话、会话内换模型、一次性工单）带回原生写法。
func TestOldDaemonModelKeysInAndNativeOut(t *testing.T) {
	app := newTestApp()
	const owner, ds, cx, sid = "alice", "PC-DS-OLD", "PC-CX-OLD", "s_ds_old"
	ctx, yes := context.Background(), true
	flashArr, gatewayArr := `["deepseek-official","deepseek-v4-flash"]`, `["gateway","deepseek-v4"]`
	flashKey, gatewayKey := "deepseek-official/deepseek-v4-flash", "gateway/deepseek-v4"
	app.agentKeys.cacheAnswer(owner, ext.AgentKeyAnswer{Check: "not_found", CheckedAt: app.agentKeys.now()})
	if err := app.agentKeys.Recheck(ctx, owner, false); err != nil {
		t.Fatal(err)
	}
	dsc := seedOwnedMachine(app, owner, ds, "")
	dsc.dshACPCap, dsc.switchModelCap, dsc.acpSwitchCap, dsc.initialDeliveryCap, dsc.agentKeyV2 = true, true, true, true, true
	app.registry.ApplyReportedAgents(ds, agentInfosFromWire([]wire.AgentInfo{{Name: "deepseek", Vendor: "deepseek-harness", Installed: true, Readiness: &yes}}, false), MachineScope{})
	now := time.Now().UnixMilli()
	if err := app.agentReadiness.store.Put(ctx, wire.AgentReadiness{Version: 1, CheckID: "rd_old", MachineID: ds, Agent: "deepseek", Ready: true,
		CheckedAt: now, ExpiresAt: now + wire.AgentReadinessTTLMillis, Items: []wire.ReadinessItem{}, Catalog: &wire.ReadinessCatalog{
			Default: wire.ReadinessSelection{Model: flashArr},
			Models:  []wire.ReadinessModel{{ID: flashArr, Efforts: []string{}}, {ID: gatewayArr, Efforts: []string{}}},
		}}); err != nil {
		t.Fatal(err)
	}
	cxc := seedOwnedMachine(app, owner, cx, "")
	cxc.ttyModelCap = true
	app.registry.ApplyReportedAgents(cx, agentInfosFromWire([]wire.AgentInfo{{Name: "codex", Vendor: "codex", Installed: true, Models: []string{"gpt-5.5"}}}, false), MachineScope{})
	// agy 的旧写法是裸取值：按族表补厂商（claude- 归 anthropic、gemini- 归 google）；已经带厂商的键保持不变。
	const ag = "PC-AGY-OLD"
	seedOwnedMachine(app, owner, ag, "")
	app.registry.ApplyReportedAgents(ag, agentInfosFromWire([]wire.AgentInfo{{Name: "antigravity", Vendor: "antigravity", Installed: true,
		Models: []string{"gemini-4-neon", "claude-opus-5-5", "google/gemini-4-carbon"}}}, false), MachineScope{})
	rows := map[string]modelOptionView{}
	for _, row := range app.modelOptionsFor(ctx, owner) {
		rows[row.MachineID+"/"+row.Agent] = row
	}
	if got := rows[ag+"/antigravity"].Models; !reflect.DeepEqual(got, []string{"google/gemini-4-neon", "anthropic/claude-opus-5-5", "google/gemini-4-carbon"}) {
		t.Fatalf("agy 旧原生目录的视图应按族表补厂商、已是键的不叠前缀：%v", got)
	}
	if got := rows[ds+"/deepseek"].Models; !reflect.DeepEqual(got, []string{flashKey, gatewayKey}) {
		t.Fatalf("DSH 旧数组目录的视图应是键：%v", got)
	}
	if row := rows[cx+"/codex"]; !reflect.DeepEqual(row.Models, []string{"openai/gpt-5.5"}) || len(row.ModelOptions) != 1 || row.ModelOptions[0].Native != "" || row.ModelOptions[0].Provider != "openai" {
		t.Fatalf("Codex 旧原生目录的视图应是键、厂商显式、不带原生值：%+v", row)
	}
	// relay 先上线、旧 daemon 的运行选项里分组还是字符串：解码不能失败（失败会丢掉整条事件），字符串当分组键与中文名。
	var oldChoices wire.RuntimeChoices
	if err := json.Unmarshal([]byte(`{"models":[{"value":"a","group":"deepseek-official"},{"value":"b","group":{"key":"collab","label":{"zh":"协作模式","en":"Collaboration"}}}],"efforts":[]}`), &oldChoices); err != nil ||
		len(oldChoices.Models) != 2 || oldChoices.Models[0].Group == nil || oldChoices.Models[0].Group.Key != "deepseek-official" || oldChoices.Models[0].Group.Label.ZH != "deepseek-official" ||
		oldChoices.Models[1].Group == nil || oldChoices.Models[1].Group.Key != "collab" || oldChoices.Models[1].Group.Label.EN != "Collaboration" {
		t.Fatalf("旧 daemon 的字符串分组应能解码，新写法不受影响：%+v %v", oldChoices, err)
	}
	// 网页起会话：库里与视图都是键，发给旧 daemon 的是原生数组串。
	decodeSent := func(c *wsConn, typ wire.Type, out any) (n int) { // 解出连接上发出的某类帧（多帧取最后一个），返回帧数
		for _, frame := range collectDaemonFrames(c) {
			if frame.Type == typ && frame.Decode(out) == nil {
				n++
			}
		}
		return n
	}
	drain(dsc)
	app.handleWebCommand(owner, mustFrame(t, wire.TypeSessionStart, wire.SessionStart{RequestID: "g4-start", MachineID: ds, Agent: "deepseek", Model: gatewayKey}))
	var start wire.SessionStart
	if n := decodeSent(dsc, wire.TypeSessionStart, &start); n != 1 || start.Model != gatewayArr {
		t.Fatalf("起会话下发应带原生数组串 %s：%d %+v", gatewayArr, n, start)
	}
	// 新 daemon 也一样：DSH 的起会话与一次性请求不看能力位，按 relay 手里的就绪目录发原始选项串（daemon 不缓存该目录）。
	dsc.modelKeyCap = true
	drain(dsc)
	app.handleWebCommand(owner, mustFrame(t, wire.TypeSessionStart, wire.SessionStart{RequestID: "g4-start-new", MachineID: ds, Agent: "deepseek", Model: gatewayKey}))
	start = wire.SessionStart{}
	if n := decodeSent(dsc, wire.TypeSessionStart, &start); n != 1 || start.Model != gatewayArr {
		t.Fatalf("新 daemon 的 DSH 起会话也应带原生数组串 %s：%d %+v", gatewayArr, n, start)
	}
	drain(dsc)
	if err := app.hub.SendToDaemonChecked(ds, mustFrame(t, wire.TypeRemoteAgentRequest, wire.RemoteAgentRequest{ReqID: "g4-dsh-work", TargetMachineID: ds, Agent: "deepseek", Prompt: "核对", Model: gatewayKey})); err != nil {
		t.Fatalf("DSH 一次性请求：%v", err)
	}
	var dshRequest wire.RemoteAgentRequest
	if n := decodeSent(dsc, wire.TypeRemoteAgentRequest, &dshRequest); n != 1 || dshRequest.Model != gatewayArr {
		t.Fatalf("新 daemon 的 DSH 一次性请求也应带原生数组串 %s：%d %+v", gatewayArr, n, dshRequest)
	}
	dsc.modelKeyCap = false
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{SessionID: sid, MachineID: ds, Agent: "deepseek", Vendor: "deepseek-harness", Workspace: "~/work", Transport: wire.SessionTransportACP,
		RuntimeOptions: &wire.RuntimeOptions{Source: wire.RuntimeSourceStartup, At: time.Now(), Model: flashKey, Choices: &wire.RuntimeChoices{Models: []wire.RuntimeChoice{{Value: flashKey, Provider: "deepseek-official"}, {Value: gatewayKey, Provider: "gateway"}}}}})
	drain(dsc)
	if _, _, err := app.requestSessionSwitch(ctx, owner, sid, switchInput{Model: gatewayKey, Acknowledged: true}); err != nil {
		t.Fatalf("换模型请求：%v", err)
	}
	var switched wire.SessionSwitchModel
	decodeSent(dsc, wire.TypeSessionSwitchModel, &switched)
	if switched.SessionID != sid || switched.Model != gatewayArr {
		t.Fatalf("换模型下发应带原生数组串 %s：%+v", gatewayArr, switched)
	}
	// Codex 无人值守工单（一次性请求）：键换回原生值；目录里没有的键拒发；新 daemon 原样发键。
	send := func(model string) (wire.RemoteAgentRequest, error) {
		drain(cxc)
		err := app.hub.SendToDaemonChecked(cx, mustFrame(t, wire.TypeRemoteAgentRequest, wire.RemoteAgentRequest{ReqID: "g4-work-" + model, TargetMachineID: cx, Agent: "codex", Prompt: "核对", Model: model}))
		var request wire.RemoteAgentRequest
		decodeSent(cxc, wire.TypeRemoteAgentRequest, &request)
		return request, err
	}
	if request, err := send("openai/gpt-5.5"); err != nil || request.Model != "gpt-5.5" {
		t.Fatalf("旧 daemon 的工单应带原生值 gpt-5.5：%+v %v", request, err)
	}
	if request, err := send("openai/not-listed"); err == nil || err.Error() != errSwitchModelNotListed || request.Model != "" {
		t.Fatalf("目录里没有的键不该发给旧 daemon：%+v %v", request, err)
	}
	if headlessAuditErrorCode(errors.New(errSwitchModelNotListed)) != errSwitchModelNotListed {
		t.Fatal("无人值守工单的审计错误码应认得 model_not_listed")
	}
	cxc.modelKeyCap = true
	if request, err := send("openai/gpt-5.5"); err != nil || request.Model != "openai/gpt-5.5" {
		t.Fatalf("声明了 model.key.v1 的 daemon 应原样收到键：%+v %v", request, err)
	}
	// 旧 daemon 目录为空，或目录项没有 Native（只命中缓存）：退回按家规则换算，换得了就发原生值，换不了才拒。
	for i, tc := range []struct {
		agent, vendor, key, want string
		models                   []string
	}{
		{"claude", "claude-code", "anthropic/claude-sonnet-5-5", "claude-sonnet-5-5", nil},
		{"claude", "claude-code", "anthropic/claude-sonnet-5-5", "claude-sonnet-5-5", []string{"anthropic/claude-sonnet-5-5"}},
		{"antigravity", "antigravity", "google/gemini-4-neon", "gemini-4-neon", nil},
		{"deepseek", "deepseek-harness", gatewayKey, "", nil},
	} {
		lc := "PC-LEGACY-" + string(rune('a'+i))
		legacy := seedOwnedMachine(app, owner, lc, "")
		legacy.ttyModelCap = true
		app.registry.ApplyReportedAgents(lc, []AgentInfo{{Name: tc.agent, Vendor: tc.vendor, Installed: true, Models: tc.models}}, MachineScope{})
		drain(legacy)
		err := app.hub.SendToDaemonChecked(lc, mustFrame(t, wire.TypeRemoteAgentRequest, wire.RemoteAgentRequest{ReqID: "g4-legacy-" + tc.agent, TargetMachineID: lc, Agent: tc.agent, Prompt: "核对", Model: tc.key}))
		var request wire.RemoteAgentRequest
		decodeSent(legacy, wire.TypeRemoteAgentRequest, &request)
		if tc.want == "" && (err == nil || err.Error() != errSwitchModelNotListed || request.Model != "") || tc.want != "" && (err != nil || request.Model != tc.want) {
			t.Fatalf("旧 daemon（目录 %v）%s 的键 %s：want %q got %+v %v", tc.models, tc.agent, tc.key, tc.want, request, err)
		}
	}
}
