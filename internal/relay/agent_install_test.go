package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 判据 C7（AI Native）：网页「安装」按钮与智能体 install_agent（预览 + 确认）走同一个 requestAgentInstall，
// 读 list_agent_installs 得到同一份状态。同时咬住评审 IR02 / IR05 / IR11 / IR12 / IR13 / IR22 的读写口径。
// 入口全是真的：网页走 RegisterRoutes 的路由与网页鉴权，智能体走 agentToolCall，daemon 上报走 handleDaemonFrame，
// 下发看假 daemon 连接上真正排队的帧。数据是 v2 daemon 上报的生产形态（版本是 --version 首行原文）。
func TestInstallAgentWebAndMCPShareState(t *testing.T) {
	ctx := context.Background()
	a := NewApp(&Config{}, zap.NewNop())
	a.updateRunRepo = newMemoryMachineUpdateRunRepo()
	useTestWebAuthn(a, stubWebAuthn{})
	a.agentInstallSchedule = func(time.Duration, func()) {} // 空窗到期由测试控制，不起计时器
	r := gin.New()
	a.RegisterRoutes(r)
	const owner = "user-u1"
	dc := seedOwnedMachine(a, owner, "m1", "")
	dc.agentInstallCap, dc.agentRuntimeCap, dc.agentInstallV2Cap = true, true, true
	seedOwnedMachine(a, "user-u2", "m2", "")

	plan := func(download, disk int64) *wire.AgentInstallPlan {
		return &wire.AgentInstallPlan{DownloadBytes: download, DiskBytes: disk}
	}
	facts := map[string]wire.AgentInfo{
		"agy": {Name: "agy", Vendor: "antigravity", Installed: true, Sandbox: &wire.AgentSandbox{State: "suggested"}},
		// 用户自己装的旧版 Codex；这台 daemon 比 relay 新，锁的是 0.168.0（relay 编译进的是 0.167.0）。
		"codex": {Name: "codex", Vendor: "codex", Installed: true, Version: "codex-cli 0.150.0", SelfInstall: true,
			InstallState: wire.AgentInstallStateAbsent, InstallVersion: "0.168.0", InstallPlan: plan(61_234_567, 180_000_000), InstallSource: wire.AgentInstallSourceSelf, InstallDownload: &wire.UpdateDownload{Version: "0.168.0", Mode: wire.UpdateDownloadFull, Bytes: 123}},
		"qoder": {Name: "qoder", Vendor: "qoder", SelfInstall: true, InstallState: wire.AgentInstallStateAbsent,
			InstallVersion: "1.1.85", InstallPlan: plan(0, 95_000_000)}, // npm_tree：下载量未知
		"claude": {Name: "claude", Vendor: "claude-code", Installed: true, Version: "2.1.300 (Claude Code)", SelfInstall: true,
			InstallState: wire.AgentInstallStateReady, InstallVersion: "2.1.319", InstallPlan: plan(230_000_000, 240_000_000), InstallSource: wire.AgentInstallSourceManaged},
		"opencode": {Name: "opencode", Vendor: "opencode", Installed: true, Version: "2.2.6", SelfInstall: true,
			InstallState: wire.AgentInstallStateReady, InstallVersion: "2.2.6", InstallPlan: plan(52_000_000, 150_000_000), InstallSource: wire.AgentInstallSourceManaged},
		// 云鸢那份装失败、在退避；PATH 上还有用户自己装的一份。
		"kimi": {Name: "kimi", Vendor: "kimi", Installed: true, Version: "2.5.0", SelfInstall: true, InstallState: wire.AgentInstallStateFailed,
			InstallReason: wire.AgentInstallReasonDownload, InstallRetryAt: 1_762_600_000_000, InstallVersion: "2.5.2", InstallPlan: plan(40_000_000, 120_000_000), InstallSource: wire.AgentInstallSourceSelf},
		// 云鸢那份目录完整（ready），但受管标记不在：daemon 说现在用的是用户自己装的。
		"copilot": {Name: "copilot", Vendor: "copilot", Installed: true, Version: "1.0.107", SelfInstall: true,
			InstallState: wire.AgentInstallStateReady, InstallVersion: "1.0.107", InstallPlan: plan(0, 210_000_000), InstallSource: wire.AgentInstallSourceSelf},
	}
	current := func() []wire.AgentInfo {
		list := make([]wire.AgentInfo, 0, len(facts))
		for _, f := range facts {
			list = append(list, f)
		}
		return list
	}
	// daemon 的重探上报（agents-updated）。首份事实随握手到，不经「装好后自动读模型」那条支路。
	report := func(changes ...wire.AgentInfo) {
		t.Helper()
		for _, c := range changes {
			facts[c.Name] = c
		}
		dispatchDaemonFixtureFrame(t, a, "m1", dc, mustFrame(t, wire.TypeAgentsUpdated, wire.AgentsUpdated{Agents: current()}))
	}
	a.registry.ApplyReportedAgents("m1", agentInfosFromWire(current(), false), MachineScope{})
	installFrames := func() []wire.InstallAgent {
		var out []wire.InstallAgent
		for {
			select {
			case m := <-dc.send:
				var req wire.InstallAgent
				if m.json.Type == wire.TypeInstallAgent && m.json.Decode(&req) == nil {
					out = append(out, req)
				}
			default:
				return out
			}
		}
	}
	web := func(user, agent string) (int, map[string]any) {
		req := httptest.NewRequest(http.MethodPost, "/v1/machines/m1/agents/"+agent+"/install", nil)
		req.Header.Set("Authorization", "Bearer "+user)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body
	}
	cred := agentCredential{ID: "cred-1", Owner: owner, Scopes: agentScopes, ExpiresAt: time.Now().Add(time.Hour)}
	if err := a.agentAuth.createCredential(ctx, cred); err != nil {
		t.Fatal(err)
	}
	call := func(c agentCredential, name string, args map[string]any) (map[string]any, error) {
		raw, _ := json.Marshal(args)
		out, err := a.agentToolCall(ctx, c, name, raw)
		if err != nil {
			return nil, err
		}
		b, _ := json.Marshal(out)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m, nil
	}
	mustCall := func(name string, args map[string]any) map[string]any {
		t.Helper()
		m, err := call(cred, name, args)
		if err != nil {
			t.Fatalf("%s %v: %v", name, args, err)
		}
		return m
	}
	wantErr := func(err error, code string) {
		t.Helper()
		if err == nil || err.Error() != code {
			t.Fatalf("应回 %s，实际 %v", code, err)
		}
	}
	listed := func() map[string]map[string]any {
		t.Helper()
		out := map[string]map[string]any{}
		for _, item := range mustCall(wbListAgentInstalls, map[string]any{"machineId": "m1"})["agents"].([]any) {
			row := item.(map[string]any)
			out[row["agent"].(string)] = row
		}
		return out
	}
	expect := func(rows map[string]map[string]any, agent string, want map[string]any) {
		t.Helper()
		for k, v := range want {
			if k == "noRetryAt" {
				if _, has := rows[agent]["retryAt"]; has {
					t.Fatalf("%s 不该带 retryAt：%v", agent, rows[agent])
				}
				continue
			}
			if got := rows[agent][k]; got != v {
				t.Fatalf("%s.%s = %v，期望 %v（整行 %v）", agent, k, got, v, rows[agent])
			}
		}
	}

	// IR02：用户自己装的照旧能用——没点过（absent）、云鸢那份装失败、标记丢失都不让 PATH 上那份消失；DSH 只认云鸢那份。
	m, _ := a.registry.Get("m1")
	var usable []string
	for _, ag := range m.Agents {
		usable = append(usable, ag.Name)
	}
	for _, name := range []string{"codex", "kimi", "copilot", "claude", "opencode"} {
		if !slices.Contains(usable, name) {
			t.Fatalf("%s 应当可用，实际可用的只有 %v", name, usable)
		}
	}
	if slices.Contains(usable, "qoder") {
		t.Fatal("没装的 qoder 不应可用")
	}
	if !agentRuntimeUsable(AgentInfo{Vendor: "codex", Installed: true, InstallState: wire.AgentInstallStateAbsent}) {
		t.Fatal("旧 daemon 不报来源时，PATH 上已装 + absent 仍应可用")
	}
	if agentRuntimeUsable(AgentInfo{Vendor: "deepseek-harness", Installed: true, InstallState: wire.AgentInstallStateAbsent}) {
		t.Fatal("DSH 只认云鸢装的那份")
	}
	for _, v := range a.buildSupportedAgents(nil, "m1", m.ReportedAgents, true) {
		if v.Name == "copilot" && v.InstallSource != wire.AgentInstallSourceSelf {
			t.Fatalf("网页快照的 installSource 应以 daemon 上报为准：%+v", v)
		}
	}

	// IR11 / IR13：读模型——版本按家解析，来源以 daemon 上报为准，失败退避给出 retryAt。
	rows := listed()
	download, ok := rows["codex"]["download"].(map[string]any)
	if !ok || download["version"] != "0.168.0" || download["mode"] != "full" || download["bytes"] != float64(123) {
		t.Fatalf("list download: %v", rows["codex"])
	}
	if _, ok := rows["qoder"]["download"]; ok {
		t.Fatal("unreported download appeared")
	}
	a.registry.SetAdminRun("m1", "boot-settings", &wire.AdminRunAvailability{Available: true, Templates: []wire.AdminTemplateInfo{{Name: "fixture"}}}, true)
	admin, failure := a.createAdminRun(owner, "m1", "settings-fixture", "zh",
		wire.AdminRunRequest{Kind: "template", Template: "fixture"}, adminInitiator{name: "你"})
	if failure != nil {
		t.Fatal(failure)
	}
	settings := mustCall(wbGetMachineSettings, map[string]any{"machineId": "m1"})
	if !slices.ContainsFunc(settings["agents"].([]any), func(item any) bool {
		row := item.(map[string]any)
		return row["name"] == "agy" && reflect.DeepEqual(row["sandbox"], map[string]any{"state": "suggested"})
	}) {
		t.Fatal("machine settings lost sandbox fact")
	}
	machines := a.buildFleetSnapshotFor(owner).Machines
	if len(machines) != 1 || !slices.ContainsFunc(machines[0].Agents, func(row AgentInfo) bool {
		return row.Name == "agy" && row.Sandbox != nil && row.Sandbox.State == "suggested"
	}) {
		t.Fatal("fleet lost sandbox fact")
	}
	adminSettings := settings["adminRun"].(map[string]any)
	active := adminSettings["active"].(map[string]any)
	templates := adminSettings["templates"].([]any)
	if adminSettings["available"] != true || active["runId"] != admin.id || active["state"] != "preparing" ||
		len(templates) != 1 || templates[0].(map[string]any)["name"] != "fixture" {
		t.Fatalf("administrator settings: %v", adminSettings)
	}
	if settings["shellAllowed"] != false || settings["shellOnComputer"] != "unknown" || settings["shellOffReason"] != "" {
		t.Fatalf("default machine terminal settings: %v", settings)
	}
	for _, tc := range []struct {
		defaultOn bool
		reason    string
	}{{false, "update_required"}, {true, "local_off"}} {
		a.registry.SetShellEnabled("m1", new(bool), tc.defaultOn)
		gate := mustCall(wbGetMachineSettings, map[string]any{"machineId": "m1"})
		if gate["shellAllowed"] != false || gate["shellOnComputer"] != "off" || gate["shellOffReason"] != tc.reason {
			t.Fatalf("terminal off state: %v", gate)
		}
	}
	enabled := true
	a.registry.SetShellEnabled("m1", &enabled, true)
	_, enableErr := call(cred, wbUpdateMachineSettings, map[string]any{"machineId": "m1", "shellAllowed": true})
	wantErr(enableErr, needsUserConfirmationInWeb)
	if !agentsWiden(MachineScope{}, MachineScope{Agents: []string{wire.ScopeAgentShell}}) {
		t.Fatal("the settings write gate must treat a terminal grant as wider")
	}
	if !a.authn.UpdateScope("m1", MachineScope{Agents: []string{"claude", wire.ScopeAgentShell}}) {
		t.Fatal("fixture could not enable agent terminal access")
	}
	if gate := mustCall(wbGetMachineSettings, map[string]any{"machineId": "m1"}); gate["shellAllowed"] != true || gate["shellOnComputer"] != "on" || gate["shellOffReason"] != "" {
		t.Fatalf("terminal on state: %v", gate)
	}
	if err := a.shares.SaveGrant(ctx, ShareGrant{
		ID: "terminal-settings-share", MachineID: "m1", SharerAccount: owner, GranteeAccount: "shell-viewer", Status: ShareStatusActive,
		Scope: MachineScope{Agents: []string{wire.ScopeAgentShell}},
	}); err != nil {
		t.Fatal(err)
	}
	shared := a.buildFleetSnapshotFor("shell-viewer").Machines
	if len(shared) != 1 || shared[0].ID != "m1" || shared[0].ShellAllowed {
		t.Fatalf("shared terminal grant was exposed: %+v", shared)
	}
	disabled := mustCall(wbUpdateMachineSettings, map[string]any{"machineId": "m1", "shellAllowed": false})
	card, _ := disabled["preview"].(map[string]any)
	changes, _ := card["changes"].([]any)
	if disabled["status"] != "user_decision_required" || len(changes) != 1 ||
		changes[0].(map[string]any)["effect"] != "Agents can no longer use this computer's terminal. Your own terminal is not affected." {
		t.Fatalf("disable agent terminal preview: %v", disabled)
	}
	if !a.authn.UpdateScope("m1", MachineScope{}) {
		t.Fatal("fixture could not reset machine scope")
	}
	foundDownload := false
	for _, value := range settings["agents"].([]any) {
		row := value.(map[string]any)
		if row["name"] != "codex" {
			continue
		}
		v, ok := row["download"].(map[string]any)
		if !ok || v["version"] != download["version"] || v["mode"] != download["mode"] || v["bytes"] != download["bytes"] {
			t.Fatalf("settings download: %v", row)
		}
		foundDownload = true
	}
	if !foundDownload {
		t.Fatal("codex missing from settings")
	}
	expect(rows, "codex", map[string]any{"state": "update_available", "source": "self", "installedVersion": "0.150.0", "lockedVersion": "0.168.0"})
	expect(rows, "claude-code", map[string]any{"state": "update_available", "source": "managed", "installedVersion": "2.1.300"})
	expect(rows, "opencode", map[string]any{"state": "installed", "source": "managed"})
	expect(rows, "copilot", map[string]any{"state": "installed", "source": "self"})
	expect(rows, "qoder", map[string]any{"state": "not_installed"})
	expect(rows, "kimi", map[string]any{"state": "failed", "reason": "download_failed", "source": "self", "retryAt": float64(1_762_600_000_000)})

	// IR12 / IR22：发卡零帧；目标版本是 daemon 上报的那一版；预算是顶层字段，未知的下载量不写成 0。
	cardOf := func(out map[string]any) (string, map[string]any) {
		t.Helper()
		id, _ := out["decisionId"].(string)
		preview, _ := out["preview"].(map[string]any)
		if out["status"] != "user_decision_required" || id == "" || preview == nil || out["confirmationToken"] != nil {
			t.Fatalf("install did not produce a card: %v", out)
		}
		return id, preview
	}
	approve := func(id string) *actionApprovalOutcome {
		t.Helper()
		if _, _, err := a.finishDecision(ctx, owner, id, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
			t.Fatal(err)
		}
		ap, _ := a.approvalOf(id)
		return ap.Outcome
	}
	_, pv := cardOf(mustCall(wbInstallAgent, map[string]any{"machineId": "m1", "agent": "qoder"}))
	if _, has := pv["downloadBytes"]; has || pv["downloadBytesKnown"] != false || pv["diskBytes"] != float64(95_000_000) || pv["version"] != "1.1.85" || pv["current"] != "not_installed" {
		t.Fatalf("npm_tree 预览：%v", pv)
	}
	codexCard, pv := cardOf(mustCall(wbInstallAgent, map[string]any{"machineId": "m1", "agent": "codex"}))
	if pv["version"] != "0.168.0" || pv["downloadBytes"] != float64(61_234_567) || pv["diskBytes"] != float64(180_000_000) || pv["current"] != "update_available" || pv["source"] != "self" {
		t.Fatalf("codex 预览：%v", pv)
	}
	if got := installFrames(); len(got) != 0 {
		t.Fatalf("发卡不应下发：%v", got)
	}

	// 网页点安装、用户同时在卡上同意：同一把机器锁下只下发一帧，帧里带卡上展示过的版本（自装转受管照常下发）。
	// 让第一帧在下发处停一下，等第二个请求也走到下发（最多 300ms）：没有机器锁时第二个请求必然读到
	// 「还没下发」而再发一帧；有锁时它卡在锁上等不到，第一帧放行后它读到空窗，不再下发。
	prepare := a.hub.prepareDaemonFrame
	var arrivals atomic.Int32
	second := make(chan struct{})
	a.hub.prepareDaemonFrame = func(machine string, f wire.Frame) (wire.Frame, error) {
		if f.Type == wire.TypeInstallAgent {
			switch arrivals.Add(1) {
			case 1:
				select {
				case <-second:
				case <-time.After(300 * time.Millisecond):
				}
			case 2:
				close(second)
			}
		}
		if prepare != nil {
			return prepare(machine, f)
		}
		return f, nil
	}
	var wg sync.WaitGroup
	statuses := make([]string, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, body := web("u1", "codex")
		statuses[0], _ = body["status"].(string)
	}()
	go func() {
		defer wg.Done()
		if _, _, err := a.finishDecision(ctx, owner, codexCard, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err == nil {
			if ap, _ := a.approvalOf(codexCard); ap.Outcome != nil {
				statuses[1] = ap.Outcome.Status
			}
		}
	}()
	wg.Wait()
	a.hub.prepareDaemonFrame = prepare
	sent := installFrames()
	if len(sent) != 1 || sent[0].Agent != "codex" || sent[0].Version != "0.168.0" || sent[0].Retry || statuses[0] != installRequested || statuses[1] != "started" {
		t.Fatalf("应只下发一帧 0.168.0：帧 %v，结局 %v", sent, statuses)
	}
	// 空窗里（daemon 还没接住）读到 installing；一次无关的重探不结束空窗。
	report()
	expect(listed(), "codex", map[string]any{"state": "installing"})
	// daemon 接住开始装：网页再点回 already_installing，同一请求再调回同一张卡，都不再下发。
	report(wire.AgentInfo{Name: "codex", Vendor: "codex", Installed: true, Version: "codex-cli 0.150.0", SelfInstall: true,
		InstallState: wire.AgentInstallStatePreparing, InstallVersion: "0.168.0", InstallPlan: plan(61_234_567, 180_000_000),
		InstallProgress: &wire.AgentInstallProgress{DoneBytes: 1 << 20, TotalBytes: 61_234_567}, InstallSource: wire.AgentInstallSourceSelf})
	if code, body := web("u1", "codex"); code != http.StatusOK || body["status"] != installInProgress {
		t.Fatalf("第二次网页请求：%d %v", code, body)
	}
	if again := mustCall(wbInstallAgent, map[string]any{"machineId": "m1", "agent": "codex"}); again["decisionId"] != codexCard {
		t.Fatalf("同一请求再调应回同一张卡：%v", again)
	}
	if got := installFrames(); len(got) != 0 {
		t.Fatalf("不应再下发：%v", got)
	}

	// owner / scope：别人的电脑网页回 not_owner、工具看不见；凭据范围外发起就拒，且不下发。
	if code, body := web("u2", "qoder"); code != http.StatusForbidden || body["code"] != installCodeNotOwner {
		t.Fatalf("别人的电脑：%d %v", code, body)
	}
	_, err := call(agentCredential{ID: "cred-2", Owner: "user-u2", Scopes: agentScopes}, wbInstallAgent, map[string]any{"machineId": "m1", "agent": "qoder"})
	wantErr(err, "not_found")
	narrow := cred
	narrow.ID, narrow.Machines = "cred-narrow", []string{"m2"} // 另一枚只限 m2 的凭据；同一枚凭据重调会回放它自己发过的卡
	_, err = call(narrow, wbInstallAgent, map[string]any{"machineId": "m1", "agent": "qoder"})
	wantErr(err, "machine_scope_denied")
	if got := installFrames(); len(got) != 0 {
		t.Fatalf("越权不应下发：%v", got)
	}

	// IR05：旧的受管版本要升级 → 下发；受管且已是目标版本 → already_installed；目录在但标记丢失（来源 self）→ 下发。
	for _, c := range []struct{ agent, status, version string }{
		{"claude-code", installRequested, "2.1.319"},
		{"opencode", installAlready, ""},
		{"copilot", installRequested, "1.0.107"},
	} {
		if code, body := web("u1", c.agent); code != http.StatusOK || body["status"] != c.status {
			t.Fatalf("%s：%d %v", c.agent, code, body)
		}
		got := installFrames()
		if (c.version == "") != (len(got) == 0) || (len(got) > 0 && (len(got) != 1 || got[0].Version != c.version)) {
			t.Fatalf("%s 下发的帧：%v", c.agent, got)
		}
	}

	// IR12：发卡之后 daemon 换了锁定版本 → 同意后结局 preview_stale、不下发；重新发起再同意才下发，失败重试带 retry。
	kimiCard, pv := cardOf(mustCall(wbInstallAgent, map[string]any{"machineId": "m1", "agent": "kimi", "idempotencyKey": "kimi-first"}))
	if pv["version"] != "2.5.2" || pv["current"] != "failed" {
		t.Fatalf("kimi 预览：%v", pv)
	}
	k := facts["kimi"]
	k.InstallVersion = "2.5.3"
	report(k)
	if out := approve(kimiCard); out == nil || out.Status != "failed" || out.Code != installCodePreviewStale || out.Retryable {
		t.Fatalf("版本漂移后的结局：%+v", out)
	}
	if got := installFrames(); len(got) != 0 {
		t.Fatalf("版本漂移不应下发：%v", got)
	}
	kimiCard, pv = cardOf(mustCall(wbInstallAgent, map[string]any{"machineId": "m1", "agent": "kimi", "idempotencyKey": "kimi-second"}))
	if out := approve(kimiCard); out == nil || out.Status != "started" || pv["version"] != "2.5.3" {
		t.Fatalf("重新发起后同意：%+v %v", out, pv)
	}
	if got := installFrames(); len(got) != 1 || !got[0].Retry || got[0].Version != "2.5.3" {
		t.Fatalf("失败重试应下发一帧 retry：%v", got)
	}
	// IR13：失败重试的空窗读到 installing，且不再报旧的自动重试时间。
	expect(listed(), "kimi", map[string]any{"state": "installing", "noRetryAt": true})

	t.Run("same version revision patch", func(t *testing.T) {
		facts["deepseek"] = wire.AgentInfo{Name: "deepseek", Vendor: "deepseek-harness", Installed: true, Version: "0.2.1-rc.2",
			SelfInstall: true, InstallState: wire.AgentInstallStateReady, InstallVersion: "0.2.1-rc.2",
			InstallPlan: plan(2_796_160, 803_000_000), InstallSource: wire.AgentInstallSourceManaged}
		report(facts["deepseek"])
		expect(listed(), "deepseek-harness", map[string]any{"state": "update_available", "source": "managed", "installedVersion": "0.2.1-rc.2", "lockedVersion": "0.2.1-rc.2"})
		card, pv := cardOf(mustCall(wbInstallAgent, map[string]any{"machineId": "m1", "agent": "deepseek", "idempotencyKey": "dsh-rev"}))
		if pv["current"] != "update_available" || pv["version"] != "0.2.1-rc.2" || pv["downloadBytes"] != float64(2_796_160) || pv["downloadBytesKnown"] != true {
			t.Fatalf("DSH 同版本旧 revision 预览：%v", pv)
		}
		if out := approve(card); out == nil || out.Status != "started" {
			t.Fatalf("DSH 同版本旧 revision 确认：%+v", out)
		}
		if got := installFrames(); len(got) != 1 || got[0].Agent != "deepseek-harness" || got[0].Version != "0.2.1-rc.2" || got[0].Retry {
			t.Fatalf("应下发同版本补丁帧：%v", got)
		}
		ap, _ := a.approvalOf(card)
		if out, _ := a.reconcileAgentInstallApproval(ctx, AgentDecision{Owner: owner}, ap); out.Status != "unknown" || !out.Retryable {
			t.Fatalf("未装完不应和解为已完成：%+v", out)
		}
		done := facts["deepseek"]
		done.InstallPlan = plan(0, 0)
		report(done)
		expect(listed(), "deepseek-harness", map[string]any{"state": "installed"})
		if out, _ := a.reconcileAgentInstallApproval(ctx, AgentDecision{Owner: owner}, ap); out.Status != "applied" {
			t.Fatalf("装完应和解为 applied：%+v", out)
		}
		card, pv = cardOf(mustCall(wbInstallAgent, map[string]any{"machineId": "m1", "agent": "deepseek", "idempotencyKey": "dsh-done"}))
		if pv["current"] != "installed" || pv["downloadBytesKnown"] != false {
			t.Fatalf("已满足锁定包不应假报补丁：%v", pv)
		}
		if _, has := pv["downloadBytes"]; has {
			t.Fatalf("已满足锁定包不应带下载量：%v", pv)
		}
		if out := approve(card); out == nil || out.Status != "applied" {
			t.Fatalf("已满足锁定包确认应回 applied：%+v", out)
		}
		if got := installFrames(); len(got) != 0 {
			t.Fatalf("已满足锁定包不应再下发：%v", got)
		}
	})
}
