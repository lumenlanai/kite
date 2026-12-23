package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/cnworkday"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestSessionStartDeniedEchoesRequestID(t *testing.T) {
	app := newTestApp()
	app.registry.Connect("PC-A", "host", "", []AgentInfo{{Name: "claude"}}, MachineScope{})
	alice := fakeWebConn("alice", false)
	app.hub.addWeb(alice)
	app.handleWebCommand("alice", mustFrame(t, wire.TypeSessionStart, wire.SessionStart{
		RequestID: "start-tab-1", MachineID: "PC-A", Agent: "claude", Workspace: "/work",
	}))
	select {
	case message := <-alice.send:
		var event wire.SessionError
		if message.json.Type != wire.TypeSessionError || message.json.Decode(&event) != nil {
			t.Fatalf("expected session.error, got %s", message.json.Type)
		}
		if event.RequestID != "start-tab-1" || event.Code != "machine_offline" {
			t.Fatalf("unexpected startup error: %+v", event)
		}
	default:
		t.Fatal("missing correlated startup error")
	}

	for _, tc := range []struct {
		code     string
		password bool
		online   bool
	}{
		{code: "op_password_required", password: true},
		{code: "machine_offline"},
		{code: "shell_owner_only", online: true},
		{code: "shell_disabled", online: true},
	} {
		t.Run(tc.code, func(t *testing.T) {
			app := newTestApp()
			app.opPassword.required = tc.password
			const machine = "shell-device"
			var dc *wsConn
			if tc.code == "shell_owner_only" {
				dc = seedSharedMachine(app, "owner", "alice", machine, MachineScope{}, MachineScope{})
			} else if tc.online {
				dc = seedOwnedMachineScoped(app, "alice", machine, MachineScope{Agents: []string{"claude"}})
				app.registry.SetShellEnabled(machine, new(bool), true)
			} else {
				app.authn.Issue(machine, MachineScope{})
				app.authn.BindOwner(machine, "alice")
			}
			web := fakeWebConn("alice", false)
			app.hub.addWeb(web)
			app.handleWebCommand("alice", mustFrame(t, wire.TypeSessionStart,
				wire.SessionStart{RequestID: tc.code, MachineID: machine, Kind: wire.SessionKindShell}))
			select {
			case msg := <-web.send:
				var got wire.SessionError
				if msg.json.Type != wire.TypeSessionError || msg.json.Decode(&got) != nil ||
					got.RequestID != tc.code || got.Code != tc.code {
					t.Fatalf("unexpected startup error: %+v", got)
				}
			default:
				t.Fatal("missing correlated startup error")
			}
			if dc != nil {
				for _, frame := range collectDaemonFrames(dc) {
					if frame.Type == wire.TypeSessionStart {
						t.Fatal("denied terminal start was forwarded")
					}
				}
			}
		})
	}
}

// 模型 / 深度视图：没有快照不是「默认」，是「未知」并带原因码。
func TestSessionModelViewUnknownAndKnown(t *testing.T) {

	empty := Session{ID: "s1"}
	if got := sessionModelViewOf(empty); got.State != "unknown" || got.Reason != wire.RuntimeUnknownEvidencePending {
		t.Fatalf("空快照应为 unknown/evidence_pending，得 %+v", got)
	}
	tier := Session{ID: "s2", RuntimeOptions: &wire.RuntimeOptions{
		Model: "claude-opus-5-5", Effort: "high", Source: wire.RuntimeSourceStartup,
		Origin: wire.RuntimeOriginTier, Tier: "design", At: time.Now(),
	}}
	got := sessionModelViewOf(tier)
	if got.State != "known" || got.Model != "claude-opus-5-5" || got.Effort != "high" || got.Origin != wire.RuntimeOriginTier || got.Tier != "design" {
		t.Fatalf("档位快照应原样读出，得 %+v", got)
	}
	view := applySessionModelView(tier)
	if view.Model != "claude-opus-5-5" || view.RuntimeOptions.Origin != wire.RuntimeOriginTier || view.RuntimeOptions.ModelState != "known" {
		t.Fatalf("对外结构应来自同一份快照，得 %+v", view)
	}
}

// 快照不被空值覆盖：旧记录快照为空时，取本次 session.started 带来的值。
// 回归验证：恢复成「hadPrev 就沿用旧值」→ 本次模型丢失，断言红。
func TestSessionStartUnknownPlaceholderDoesNotBlockRealSnapshot(t *testing.T) {
	app := newTestApp()
	sid := "s_xkc_snapshot"
	if err := app.sessions.Start(wire.SessionStarted{SessionID: sid, MachineID: "m1", Agent: "claude", Vendor: "claude-code"}); err != nil {
		t.Fatalf("首登记失败：%v", err)
	}

	now := time.Now().UTC()
	if err := app.sessions.Start(wire.SessionStarted{
		SessionID: sid, MachineID: "m1", Agent: "claude", Vendor: "claude-code",
		RuntimeOptions: &wire.RuntimeOptions{Model: "claude-sonnet-4-5", Effort: "high", Source: wire.RuntimeSourceStartup, Origin: wire.RuntimeOriginExplicit, At: now},
	}); err != nil {
		t.Fatalf("二次登记失败：%v", err)
	}
	s, _ := app.sessions.Get(sid)
	if s.RuntimeOptions == nil || s.RuntimeOptions.Model != "claude-sonnet-4-5" {
		t.Fatalf("本次快照应被保留，得 %+v", s.RuntimeOptions)
	}
}

// 起会话结果闩：同一 requestId 只认第一个真相，成功后到的错误不再广播。
func TestStartOutcomeLatchFlipsOnce(t *testing.T) {
	var l startOutcomeLatch
	if prev := l.note("r1", startOutcomeError); prev != "" {
		t.Fatalf("第一次记录不应有前值，得 %q", prev)
	}
	if l.sawStarted("r1") {
		t.Fatal("只报过失败不应算成功证据")
	}
	if prev := l.note("r1", startOutcomeStarted); prev != startOutcomeError {
		t.Fatalf("先失败后成功应报翻转，得 %q", prev)
	}
	if prev := l.note("r1", startOutcomeStarted); prev != "" {
		t.Fatalf("重复成功不应再报翻转，得 %q", prev)
	}
	if !l.sawStarted("r1") || l.sawStarted("r2") {
		t.Fatal("成功证据应按 requestId 命中")
	}
}

func TestSnapshotPerFieldUnknown(t *testing.T) {
	cases := []struct{ model, effort, modelState, effortState, reason string }{
		{"", "high", "unknown", "known", wire.RuntimeUnknownEvidencePending},
		{"opus", "high", "unknown", "known", wire.RuntimeUnknownAliasPending},
		{"gpt-6-astra", "medium", "known", "known", ""},
	}
	for _, tc := range cases {
		t.Run(tc.model+tc.effort, func(t *testing.T) {
			o := wire.CopyRuntimeOptionsForAgent(&wire.RuntimeOptions{Model: tc.model, Effort: tc.effort, Source: wire.RuntimeSourceStartup, At: time.Now()}, "codex")
			v := sessionModelViewOf(Session{RuntimeOptions: o})
			if v.ModelState != tc.modelState || v.EffortState != tc.effortState || v.ModelReason != tc.reason {
				t.Fatalf("per-field snapshot: %+v", v)
			}
		})
	}
}

func TestDispatchReceiptReadsSnapshot(t *testing.T) {
	s := Session{Model: "stale", RuntimeOptions: &wire.RuntimeOptions{Model: "gpt-6-astra", Effort: "medium", Origin: wire.RuntimeOriginTier, Tier: "design", Source: wire.RuntimeSourceStartup, At: time.Now()}}
	out := map[string]any{}
	putSessionModelReceipt(out, s, "gpt-6-astra", "medium")
	if out["model"] != "gpt-6-astra" || out["modelApplied"] != true || out["effortState"] != "known" || out["origin"] != wire.RuntimeOriginTier {
		t.Fatalf("receipt: %+v", out)
	}
	out = map[string]any{}
	putSessionModelReceipt(out, Session{}, "gpt-6-astra", "medium")
	if out["modelState"] != "pending" || out["effortState"] != "pending" {
		t.Fatalf("pending receipt: %+v", out)
	}
	if _, ok := out["modelApplied"]; ok {
		t.Fatalf("unconfirmed must not report applied: %+v", out)
	}
}

func TestStartWithOffListModelRecordsSnapshot(t *testing.T) {
	a := newTestApp()
	sid := "s_11111111-1111-4111-8111-111111111111"
	_, _, err := a.sessions.prepareSession(wire.SessionStart{RequestedSessionID: sid, MachineID: "m1", Agent: "codex", StartedBy: "userA"}, false)
	if err != nil {
		t.Fatal(err)
	}
	a.sessions.NoteStartSelection(sid, wire.RuntimeOriginExplicit, "")
	if err = a.sessions.Start(wire.SessionStarted{SessionID: sid, MachineID: "m1", Agent: "codex", Vendor: "codex", Model: "gpt-6-astra", Effort: "medium", TUI: true}); err != nil {
		t.Fatal(err)
	}
	s, _ := a.sessions.Get(sid)
	if s.RuntimeOptions == nil || s.RuntimeOptions.Source != wire.RuntimeSourceStartup || s.RuntimeOptions.Model != "gpt-6-astra" || s.RuntimeOptions.Effort != "medium" || s.RuntimeOptions.Origin != wire.RuntimeOriginExplicit {
		t.Fatalf("startup snapshot lost: %+v", s.RuntimeOptions)
	}
	events, err := a.sessions.repo.LoadEvents(sid, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var persisted *wire.RuntimeOptions
	for _, e := range events {
		if e.Type == wire.TypeSessionRuntimeOptions {
			raw, _ := json.Marshal(e.Frame)
			persisted = decodeRuntimeOptionsSnapshot(raw, sid, "codex")
		}
	}
	if persisted == nil || persisted.Model != "gpt-6-astra" || persisted.Effort != "medium" || persisted.Origin != wire.RuntimeOriginExplicit {
		t.Fatalf("preparing row suppressed durable snapshot: %+v", persisted)
	}
}

// Reliable registration has the same readiness boundary as legacy ingress.
// Its history may be durable while the daemon is still starting the process.
func TestReliableRegistrationKeepsStartOutcomePendingUntilReady(t *testing.T) {
	for _, outcome := range []string{"ready", "startup_failure", "legacy_started"} {
		t.Run(outcome, func(t *testing.T) {
			a := newTestApp()
			const machine = "m-reliable-ready"
			seedOwnedMachine(a, "userA", machine, "")
			web := fakeWebConn("userA", false)
			a.hub.addWeb(web)
			const sid = "s_77777777-7777-4777-8777-777777777777"
			request := "reliable-ready-" + outcome
			start := wire.SessionStart{RequestedSessionID: sid, RequestID: request, MachineID: machine, Agent: "claude", Workspace: "~/work", StartedBy: "userA"}
			if _, _, _, err := a.preparePhaseStart(machine, mustFrame(t, wire.TypeSessionStart, start)); err != nil {
				t.Fatal(err)
			}
			awaitReady := outcome != "legacy_started"
			frame := mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: sid, RequestID: request, MachineID: machine, Agent: "claude", Vendor: "claude-code", Workspace: "~/work", StartedBy: "userA", TUI: true, AwaitReady: awaitReady})
			if err := a.applyReliableSessionStarted(context.Background(), TerminalInboxEvent{MachineID: machine, SessionID: sid, DeliveryID: "reliable-registration-" + outcome, Type: wire.TypeSessionStarted, Frame: frame, ReceivedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if outcome == "legacy_started" {
				if !a.startOutcomes.sawStarted(request) {
					t.Fatal("legacy reliable started lost its readiness evidence")
				}
				return
			}
			if a.startOutcomes.sawStarted(request) {
				t.Error("reliable registration latched success before daemon readiness")
			}
			collectDaemonFrames(web)
			if outcome == "ready" {
				a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionReady, wire.SessionReady{SessionID: sid, RequestID: request}))
				if !a.startOutcomes.sawStarted(request) {
					t.Fatal("actual daemon ready did not settle the reliable start outcome")
				}
				session, _ := a.sessions.Get(sid)
				if session.Phase != wire.PhaseReady {
					t.Fatalf("actual ready did not release preparing phase: %+v", session)
				}
				return
			}
			a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionError, wire.SessionError{SessionID: sid, RequestID: request, Code: "agent_spawn_failed"}))
			reported := false
			for _, frame := range collectDaemonFrames(web) {
				reported = reported || frame.Type == wire.TypeSessionError
			}
			if !reported {
				t.Error("reliable registration hid a startup failure before ready")
			}
		})
	}
}

func TestStartToolPersistsExplicitAndTierSnapshotAcrossPolicyChange(t *testing.T) {
	for _, name := range []string{sessiontools.Start, sessiontools.DispatchLane} {
		tools := append(sessiontools.Tools(true), sessiontools.DossierTools()...)
		for _, tool := range tools {
			if tool.Name == name && tool.InputSchema["properties"].(map[string]any)["permissionMode"] == nil {
				t.Fatalf("%s does not advertise permissionMode", name)
			}
		}
	}
	for _, origin := range []string{wire.RuntimeOriginExplicit, wire.RuntimeOriginTier, wire.RuntimeOriginAgentDefault, "confirmed_tier"} {
		t.Run(origin, func(t *testing.T) {
			confirmed := origin == "confirmed_tier"
			if confirmed {
				origin = wire.RuntimeOriginTier
			}
			a := newTestApp()
			dc := seedOwnedMachine(a, "userA", "m-model", "")
			dc.ttyModelCap, dc.ttyEffortCap = true, true
			a.registry.Connect("m-model", "fixture", "~/work", []AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true, State: AgentIdle, Models: []string{"anthropic/claude-sonnet-5-5", "anthropic/claude-opus-5-5"}, ModelOptions: []wire.ModelOption{{Key: "anthropic/claude-sonnet-5-5", Provider: "anthropic", Model: "claude-sonnet-5-5", Native: "claude-sonnet-5-5"}, {Key: "anthropic/claude-opus-5-5", Provider: "anthropic", Model: "claude-opus-5-5", Native: "claude-opus-5-5"}}, Efforts: []string{"medium", "high"}, Caps: &wire.AgentCaps{PermissionModes: []string{"auto", "acceptEdits"}, SecretModes: []string{"auto", "acceptEdits"}}}}, MachineScope{})
			policy, err := a.dispatchPolicies.put(context.Background(), "userA", 0, dispatchPolicy{Tiers: []dispatchTier{{Key: "design", Agent: "claude", Model: "claude-sonnet-5-5", Effort: "high"}}}, "fixture")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			starts := make(chan wire.SessionStart, 2)
			worker := make(chan struct{})
			go func() {
				defer close(worker)
				for {
					select {
					case <-ctx.Done():
						return
					case message := <-dc.send:
						if message.json.Type != wire.TypeSessionStart {
							continue
						}
						var start wire.SessionStart
						if message.json.Decode(&start) != nil {
							continue
						}
						starts <- start
						frame, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID, MachineID: "m-model", Agent: start.Agent, Vendor: "claude-code", Workspace: start.Workspace, StartedBy: "userA", TUI: true, AwaitReady: true, Model: start.Model, Effort: start.Effort, RuntimeOptions: &wire.RuntimeOptions{Model: start.Model, Effort: start.Effort, Source: wire.RuntimeSourceStartup, At: time.Now().UTC(), Permission: "default", PermissionSource: wire.RuntimePermissionFallback}})
						a.handleDaemonFrame("m-model", frame)
						ready, _ := wire.NewFrame(wire.TypeSessionReady, wire.SessionReady{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID})
						a.handleDaemonFrame("m-model", ready)
						return
					}
				}
			}()
			defer func() { cancel(); <-worker }()
			args := sessionToolArgs{MachineID: "m-model", Workspace: "~/work", Agent: "claude", Key: "full-start-" + origin, PermissionMode: "acceptEdits"}
			if origin == wire.RuntimeOriginTier {
				args.Tier = "design"
			} else if origin == wire.RuntimeOriginExplicit {
				args.Model, args.Effort = "anthropic/claude-sonnet-5-5", "high"
			}
			raw, _ := json.Marshal(args)
			var result any
			if confirmed {
				// 智能体发起、用户在卡上同意：按发起时的档位起对话，之后改档位不影响它。
				cred := agentCredential{ID: "preview-credential", Owner: "userA", Scopes: agentScopes, Machines: []string{"m-model"}, ExpiresAt: time.Now().Add(time.Hour)}
				if e := a.agentAuth.createCredential(ctx, cred); e != nil {
					t.Fatal(e)
				}
				card, e := a.agentStart(ctx, cred, raw)
				id, _ := decodeJournalResult(card)["decisionId"].(string)
				if e != nil || id == "" {
					t.Fatalf("start card: %v %v", card, e)
				}
				if _, _, e := a.finishDecision(ctx, "userA", id, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); e != nil {
					t.Fatal(e)
				}
				ap, _ := a.approvalOf(id)
				if ap.Outcome == nil || ap.Outcome.Status != "started" || ap.Outcome.SessionID == "" {
					t.Fatalf("start outcome: %+v", ap.Outcome)
				}
				result = map[string]any{"sessionId": ap.Outcome.SessionID}
			} else {
				result, err = a.sessionToolWrite(ctx, "userA", sessiontools.Start, raw)
			}
			if err != nil {
				t.Fatal(err)
			}
			receipt := result.(map[string]any)
			sid, _ := receipt["sessionId"].(string)
			if !confirmed && (receipt["permissionMode"] != wire.PermissionMode("acceptEdits") || receipt["canReceiveSecrets"] != true) {
				t.Fatalf("tool receipt lost permission mode: %+v", receipt)
			}
			if !confirmed && (receipt["origin"] != origin || origin != wire.RuntimeOriginAgentDefault && (receipt["modelApplied"] != true || receipt["effortApplied"] != true)) {
				t.Fatalf("tool receipt lost selection: %+v", receipt)
			}
			select {
			case start := <-starts:
				if start.PermissionMode != "acceptEdits" {
					t.Fatalf("start command carried %q", start.PermissionMode)
				}
				if origin != wire.RuntimeOriginAgentDefault && (start.Model != "claude-sonnet-5-5" || start.Effort != "high") {
					t.Fatalf("start command dropped selection: %+v", start)
				}
			default:
				t.Fatal("no daemon start command")
			}
			if !confirmed {
				<-worker // Keep any unexpected second start in the daemon's send buffer.
				second, err := a.sessionToolWrite(ctx, "userA", sessiontools.Start, raw)
				if err != nil {
					t.Fatal(err)
				}
				body, err := json.Marshal(second)
				var replay struct {
					SessionID string `json:"sessionId"`
				}
				if err != nil || json.Unmarshal(body, &replay) != nil || replay.SessionID != sid {
					t.Fatalf("duplicate MCP start returned %s", body)
				}
				for len(dc.send) != 0 {
					if frame := <-dc.send; frame.json.Type == wire.TypeSessionStart {
						t.Fatal("duplicate MCP start sent another start to the daemon")
					}
				}
			}
			// Native evidence and a later user switch update values, preserving the
			// original selection through the same daemon-frame route used in production.
			for _, event := range []wire.RuntimeOptions{
				{Model: "claude-sonnet-5-5", Effort: "high", Source: "observed", At: time.Now().UTC()},
				{Model: "claude-opus-5-5", Effort: "medium", Source: "user_switch", At: time.Now().UTC().Add(time.Second), Permission: "auto", PermissionSource: wire.RuntimePermissionMachine},
			} {
				frame, _ := wire.NewFrame(wire.TypeSessionRuntimeOptions, wire.SessionRuntimeOptions{SessionID: sid, Options: event})
				a.handleDaemonFrame("m-model", frame)
				session, _ := a.sessions.Get(sid)
				if session.RuntimeOptions == nil || session.RuntimeOptions.Origin != origin || session.RuntimeOptions.Model != "anthropic/"+event.Model || session.RuntimeOptions.Effort != event.Effort {
					t.Fatalf("native frame lost session-owned origin or values: %+v", session.RuntimeOptions)
				}
				if session.RuntimeOptions.Permission != "default" || session.RuntimeOptions.PermissionSource != wire.RuntimePermissionFallback {
					t.Fatalf("native frame rewrote startup permission: %+v", session.RuntimeOptions)
				}
			}
			// Account defaults change after dispatch. Both get_session and the durable
			// event must show this session's last observed values and original origin.
			changed, err := a.dispatchPolicies.put(ctx, "userA", policy.Revision, dispatchPolicy{Tiers: []dispatchTier{{Key: "design", Agent: "claude", Model: "claude-sonnet-5-5", Effort: "medium"}}}, "changed-policy")
			if err != nil {
				t.Fatal(err)
			}
			// 0.50 及以前存下的原值：读出换成键，保存时落成键并带上厂商与显示名快照。
			if read, err := a.readDispatchPolicy(ctx, "userA"); err != nil || len(read.Policy.Tiers) != 1 || read.Policy.Tiers[0].Model != "anthropic/claude-sonnet-5-5" {
				t.Fatalf("old tier value was not read as a key: %+v %v", read.Policy.Tiers, err)
			}
			saved, err := a.applyDispatchPolicy(ctx, "userA", "userA", changed.Revision, dispatchPolicy{Tiers: []dispatchTier{{Key: "design", Agent: "claude", Model: "claude-sonnet-5-5", Effort: "medium"}}})
			if err != nil {
				t.Fatal(err)
			}
			rawPolicy, err := a.dispatchPolicies.get(ctx, "userA")
			storedJSON, _ := json.Marshal(rawPolicy.Policy.Tiers)
			if err != nil || rawPolicy.Revision != saved.Revision || !strings.Contains(string(storedJSON), `"model":"anthropic/claude-sonnet-5-5"`) || !strings.Contains(string(storedJSON), `"provider":"anthropic"`) || !strings.Contains(string(storedJSON), `"modelLabel":"Sonnet 5.5"`) {
				t.Fatalf("saved tier lost key, provider or label snapshot: %s %v", storedJSON, err)
			}
			// 键的字节上限（80）在入口拒收：DSH 的原生取值可到 256 字节，写进分档表前先挡住过长的。
			if _, err := a.applyDispatchPolicy(ctx, "userA", "userA", saved.Revision, dispatchPolicy{Tiers: []dispatchTier{{Key: "design", Agent: "deepseek", Model: `["deepseek-official","` + strings.Repeat("a", 70) + `"]`, Effort: "medium"}}}); err == nil {
				t.Fatal("over-long tier model must be rejected")
			}
			// 降级子命令（model-keys --to-legacy）读这份已存的键：agy 的键能换回原值；行里没有智能体、目录又没有唯一命中的键换不了，
			// 列入清单，条目的所有字段（含快照）原样不动、不算改写。
			downgrade := newModelKeyCatalog()
			if native, status := downgrade.legacyModelValue("", "antigravity", "google/gemini-4-neon"); native != "gemini-4-neon" || status != modelKeyConverted {
				t.Fatalf("agy 的键应能换回原值：%q %v", native, status)
			}
			planRaw, _ := json.Marshal(dispatchPolicy{Tiers: []dispatchTier{{Key: "plan", Model: "anthropic/claude-sonnet-5-5", Provider: "anthropic", ModelLabel: "Sonnet 5.5"}}})
			report := &modelKeyTableReport{}
			if out, changed, err := downgrade.downgradePolicyJSON(report, "policy", planRaw); err != nil || changed || string(out) != string(planRaw) || report.Unconvertible != 1 || len(report.Items) != 1 {
				t.Fatalf("没有智能体的键应列入清单、条目字节不变：%s changed=%v %+v %v", out, changed, report, err)
			}
			get, _ := json.Marshal(map[string]any{"sessionId": sid})
			cred := agentCredential{ID: "permission-snapshot-reader", Owner: "userA", Scopes: agentScopes, Machines: []string{"m-model"}}
			view, err := a.agentToolCall(ctx, cred, sessiontools.Get, get)
			if err != nil {
				t.Fatal(err)
			}
			encoded, _ := json.Marshal(view)
			var decoded struct {
				PermissionMode   string `json:"permissionMode"`
				PermissionSource string `json:"permissionSource"`
				Session          struct {
					Model          string               `json:"model"`
					Effort         string               `json:"effort"`
					RuntimeOptions *wire.RuntimeOptions `json:"runtimeOptions"`
				} `json:"session"`
			}
			if json.Unmarshal(encoded, &decoded) != nil || decoded.Session.Model != "anthropic/claude-opus-5-5" || decoded.Session.Effort != "medium" || decoded.Session.RuntimeOptions == nil || decoded.Session.RuntimeOptions.Origin != origin {
				t.Fatalf("get_session consulted new policy: %s", encoded)
			}
			if decoded.PermissionMode != "default" || decoded.PermissionSource != wire.RuntimePermissionFallback {
				t.Fatalf("external get_session lost actual permission: %s", encoded)
			}
			events, err := a.sessions.repo.LoadEvents(sid, 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			var durable bool
			for _, event := range events {
				if event.Type == wire.TypeSessionRuntimeOptions {
					raw, _ := json.Marshal(event.Frame)
					options := decodeRuntimeOptionsSnapshot(raw, sid, "claude-code")
					durable = durable || options != nil && options.Model == "anthropic/claude-opus-5-5" && options.Effort == "medium" && options.Origin == origin
				}
			}
			if !durable {
				t.Fatal("preparing registration lost durable runtime snapshot")
			}
			// 只有读回变化的帧也要落进快照，没提到读回的帧沿用。
			tracked := true
			for _, event := range []wire.RuntimeOptions{
				{Model: "claude-opus-5-5", Effort: "medium", Source: "user_switch", At: time.Now().UTC(), PermissionLive: "manual", PermissionTracked: &tracked},
				{Effort: "high", Source: "user_switch", At: time.Now().UTC()},
			} {
				frame, _ := wire.NewFrame(wire.TypeSessionRuntimeOptions, wire.SessionRuntimeOptions{SessionID: sid, Options: event})
				a.handleDaemonFrame("m-model", frame)
				session, _ := a.sessions.Get(sid)
				if o := session.RuntimeOptions; o.PermissionLive != "manual" || o.PermissionTracked == nil || !*o.PermissionTracked {
					t.Fatalf("permission readback lost: %+v", o)
				}
			}
			resumed := wire.SessionStarted{SessionID: sid, Agent: "claude", Vendor: "claude-code", MachineID: "m-model",
				RuntimeOptions: &wire.RuntimeOptions{Source: wire.RuntimeSourceStartup, At: time.Now().UTC(),
					Permission: "auto", PermissionSource: wire.RuntimePermissionFactory}}
			if err := a.sessions.Start(resumed); err != nil {
				t.Fatal(err)
			}
			snapshot, _ := a.sessions.Get(sid)
			if snapshot.RuntimeOptions == nil || snapshot.RuntimeOptions.Permission != "default" ||
				snapshot.RuntimeOptions.PermissionSource != wire.RuntimePermissionFallback {
				t.Fatalf("resume rewrote startup permission: %+v", snapshot.RuntimeOptions)
			}
			// 服务端发起的续接先回到启动中：普通续接清掉读回值、保留来由；换权限的续接（user_switch 快照）取新的来由。
			for _, next := range []struct{ source, want, mode string }{{wire.RuntimeSourceStartup, wire.RuntimePermissionFallback, "default"}, {wire.RuntimeSourceUserSwitch, wire.RuntimePermissionMachine, "auto"}} {
				if _, err := a.sessions.SetRuntimeOptions(sid, wire.RuntimeOptions{Source: "user_switch", At: time.Now().UTC(), PermissionLive: "manual", PermissionTracked: &tracked}); err != nil {
					t.Fatal(err)
				}
				if _, _, err := a.sessions.DoneDurable(sid, "closed", true); err != nil {
					t.Fatal(err)
				}
				if _, ok := a.sessions.Reopen(sid, true, ""); !ok {
					t.Fatal("reopen failed")
				}
				resumed.PermissionMode = next.mode // 电脑端的 session.started 总带实际起进程的档
				resumed.RuntimeOptions = &wire.RuntimeOptions{Source: next.source, At: time.Now().UTC(), Permission: next.mode, PermissionSource: wire.RuntimePermissionMachine}
				if err := a.sessions.Start(resumed); err != nil {
					t.Fatal(err)
				}
				after, _ := a.sessions.Get(sid)
				if o := after.RuntimeOptions; o.PermissionLive != "" || o.PermissionTracked != nil || o.PermissionSource != next.want || o.Permission != next.mode {
					t.Fatalf("%s resume: %+v", next.source, o)
				}
			}
		})
	}
	// Permission source matrix on a machine whose default is manual: owner web may pick any mode,
	// other web tickets fall back to the default, agents may not widen past it.
	a := newTestApp()
	dc := seedOwnedMachineScoped(a, "userA", "m-perm", MachineScope{AgentPermissions: map[string]string{"claude": "manual"}})
	a.registry.Connect("m-perm", "fixture", "~/work", []AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true, State: AgentIdle, Conversation: &wire.ConvSupport{Vendor: "claude", Version: "2.1.307", Supported: true}, Caps: &wire.AgentCaps{PermissionModes: []string{"manual", "acceptEdits", "auto", "bypassPermissions"}, SecretModes: []string{"manual", "acceptEdits", "auto"}}}}, MachineScope{AgentPermissions: map[string]string{"claude": "manual"}})
	sentMode := func() wire.PermissionMode {
		for len(dc.send) != 0 {
			var start wire.SessionStart
			if m := <-dc.send; m.json.Type == wire.TypeSessionStart && m.json.Decode(&start) == nil {
				return start.PermissionMode
			}
		}
		return "none"
	}
	for i, ownerWeb := range []bool{true, false} {
		web := fakeWebConn("userA", false)
		web.userWeb = ownerWeb
		a.handleWebCommandCtx("userA", "", "", web, mustFrame(t, wire.TypeSessionStart, wire.SessionStart{RequestID: fmt.Sprintf("web-%d", i), MachineID: "m-perm", Agent: "claude", Workspace: "~/work", PermissionMode: "bypassPermissions"}))
		if got, want := sentMode(), map[bool]wire.PermissionMode{true: "bypassPermissions", false: "manual"}[ownerWeb]; got != want {
			t.Fatalf("web start (owner web %v) sent %q, want %q", ownerWeb, got, want)
		}
	}
	for _, row := range []struct{ mode, code string }{{"manual", ""}, {"acceptEdits", "permission_mode_not_allowed"}, {"auto", "permission_mode_not_allowed"}, {"bypassPermissions", "permission_mode_not_allowed"}, {"bogus", "permission_mode_invalid"}} {
		raw, _ := json.Marshal(sessionToolArgs{MachineID: "m-perm", Workspace: "~/work", Agent: "claude", Key: "matrix-" + row.mode, PermissionMode: wire.PermissionMode(row.mode)})
		short, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		result, err := a.sessionToolWrite(short, "userA", sessiontools.Start, raw)
		cancel()
		if got := sentMode(); row.code == "" && got != "manual" || row.code != "" && (got != "none" || !strings.Contains(fmt.Sprint(err, result), row.code)) {
			t.Fatalf("agent %s: sent %q, result %v %v", row.mode, got, result, err)
		}
	}
}

func TestStartedReadyLatchSuppressesLateErrorsButKeepsHistory(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m-late", "")
	web := fakeWebConn("userA", false)
	a.hub.addWeb(web)
	sid := "s_55555555-5555-4555-8555-555555555555"
	request := "sticky-ready-request"
	start := wire.SessionStart{RequestedSessionID: sid, RequestID: request, MachineID: "m-late", Agent: "claude", Workspace: "~/work", StartedBy: "userA"}
	if _, _, _, err := a.preparePhaseStart("m-late", mustFrame(t, wire.TypeSessionStart, start)); err != nil {
		t.Fatal(err)
	}
	a.handleDaemonFrame("m-late", mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: sid, RequestID: request, MachineID: "m-late", Agent: "claude", Vendor: "claude-code", Workspace: "~/work", StartedBy: "userA", TUI: true, AwaitReady: true}))
	a.handleDaemonFrame("m-late", mustFrame(t, wire.TypeSessionReady, wire.SessionReady{SessionID: sid, RequestID: request}))
	collectDaemonFrames(web)
	for _, code := range []string{"late_spawn_notice", "late_spawn_notice_again"} {
		a.handleDaemonFrame("m-late", mustFrame(t, wire.TypeSessionError, wire.SessionError{SessionID: sid, RequestID: request, Code: code, Message: code}))
	}
	for _, frame := range collectDaemonFrames(web) {
		if frame.Type == wire.TypeSessionError {
			t.Fatalf("ready request became a failed start in web: %+v", frame)
		}
	}
	if !a.startOutcomes.sawStarted(request) {
		t.Fatal("second late error erased the successful outcome latch")
	}
	events, err := a.sessions.repo.LoadEvents(sid, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	errors := 0
	for _, event := range events {
		if event.Type == wire.TypeSessionError {
			errors++
		}
	}
	if errors != 2 {
		t.Fatalf("late errors lost from durable history: %d", errors)
	}
	session, _ := a.sessions.Get(sid)
	if !session.Running || session.Phase != wire.PhaseReady {
		t.Fatalf("late errors ended an already-ready session: %+v", session)
	}
}

func TestRegisteredSessionBeforeReadyStillReportsStartupFailure(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m-not-ready", "")
	web := fakeWebConn("userA", false)
	a.hub.addWeb(web)
	sid := "s_66666666-6666-4666-8666-666666666666"
	request := "registered-not-ready"
	start := wire.SessionStart{RequestedSessionID: sid, RequestID: request, MachineID: "m-not-ready", Agent: "claude", Workspace: "~/work", StartedBy: "userA"}
	if _, _, _, err := a.preparePhaseStart("m-not-ready", mustFrame(t, wire.TypeSessionStart, start)); err != nil {
		t.Fatal(err)
	}
	a.handleDaemonFrame("m-not-ready", mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: sid, RequestID: request, MachineID: "m-not-ready", Agent: "claude", Vendor: "claude-code", StartedBy: "userA", TUI: true, AwaitReady: true}))
	if a.startOutcomes.sawStarted(request) {
		t.Fatal("pre-spawn registration was mistaken for successful readiness")
	}
	collectDaemonFrames(web)
	a.handleDaemonFrame("m-not-ready", mustFrame(t, wire.TypeSessionError, wire.SessionError{SessionID: sid, RequestID: request, Code: "agent_spawn_failed"}))
	var reported bool
	for _, frame := range collectDaemonFrames(web) {
		if frame.Type == wire.TypeSessionError {
			reported = true
		}
	}
	if !reported {
		t.Fatal("failure before daemon readiness was hidden from web")
	}
	// A later success is still authoritative, including for a legacy daemon
	// whose session.started is its readiness evidence.
	a.handleDaemonFrame("m-not-ready", mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: sid, RequestID: request, MachineID: "m-not-ready", Agent: "claude", Vendor: "claude-code", StartedBy: "userA", TUI: true}))
	var started bool
	for _, frame := range collectDaemonFrames(web) {
		started = started || frame.Type == wire.TypeSessionStarted
	}
	if !started || !a.startOutcomes.sawStarted(request) {
		t.Fatal("success arriving after a startup error was suppressed")
	}
}

func TestStartPreviewWarnsAtDeepSeekPeakHours(t *testing.T) {
	for _, tc := range []struct {
		name, agent, when, want string
		lane                    bool
	}{
		{"morning", "deepseek", "2026-11-12T09:00:00+08:00", "2026-11-12T12:00:00+08:00", false},
		{"afternoon", "deepseek", "2026-11-12T14:00:00+08:00", "2026-11-12T18:00:00+08:00", false},
		{"off_peak", "deepseek", "2026-11-12T12:00:00+08:00", "", false},
		{"weekend", "deepseek", "2026-11-14T10:00:00+08:00", "", false},
		{"other_agent", "claude", "2026-11-12T10:00:00+08:00", "", false},
		{"kite_dispatch_lane", "deepseek", "2026-11-12T10:00:00+08:00", "2026-11-12T12:00:00+08:00", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp()
			_ = a.agentKeys.Recheck(context.Background(), "userA", true)
			dc := seedOwnedMachine(a, "userA", "m1", "")
			now, _ := time.Parse(time.RFC3339, tc.when)
			a.agentAuth.now = func() time.Time { return now }
			a.workdays = &cnworkday.Calendar{}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if tc.agent == "deepseek" {
				yes := true
				a.registry.Connect("m1", "host", "~/work", []AgentInfo{{Name: "deepseek", Vendor: "deepseek-harness", Installed: true, State: AgentIdle, Readiness: &yes}}, MachineScope{})
				dc.dshACPCap = true
				at := time.Now().UnixMilli()
				if err := a.agentReadiness.store.Put(ctx, wire.AgentReadiness{Version: 1, CheckID: "rd_peak", MachineID: "m1", Agent: "deepseek", Ready: true, CheckedAt: at, ExpiresAt: at + wire.AgentReadinessTTLMillis, Items: []wire.ReadinessItem{}, Catalog: &wire.ReadinessCatalog{Default: wire.ReadinessSelection{Model: "deepseek-v4"}, Models: []wire.ReadinessModel{{ID: "deepseek-v4", Efforts: []string{}}}}}); err != nil {
					t.Fatal(err)
				}
			}
			cred := agentCredential{ID: "remote_peak", Owner: "userA", Scopes: agentScopes}
			args := map[string]any{"machineId": "m1", "workspace": "~/work", "agent": tc.agent}
			var result any
			var err error
			if tc.lane {
				id := seedCodenameTask(t, a, "高峰派活")
				if _, err := a.dossier.PutDoc(ctx, ActionDocPut{Owner: "userA", TaskID: id, Path: "任务单/P.md", Kind: "brief", Content: []byte("核对结果"), WriterKind: "session", Now: time.Now()}); err != nil {
					t.Fatal(err)
				}
				_, err = a.dossier.UpsertLane(ctx, ActionLane{Owner: "userA", TaskID: id, LaneKey: "P", Title: "核对结果", BriefDoc: "任务单/P.md", Contract: &LaneContract{Covers: []LaneCover{{Kind: "support", LaneKey: "J", Reason: "独立核对J的成果"}}}, Status: laneStatusQueued, UpdatedAt: time.Now()})
				if err != nil {
					t.Fatal(err)
				}
				args["actionId"], args["laneKey"], args["idempotencyKey"] = id, "P", "peak-lane"
				encoded, _ := json.Marshal(args)
				result, err = a.agentToolCall(ctx, localSessionAgent("userA", "sLead"), sessiontools.DispatchLane, encoded)
			} else {
				encoded, _ := json.Marshal(args)
				result, err = a.agentStart(ctx, cred, encoded)
			}
			if err != nil {
				t.Fatal(err)
			}
			m := decodeJournalResult(result)
			if preview, ok := m["preview"].(map[string]any); ok && !tc.lane {
				// 起对话发卡：高峰提示写在卡上的预览里。
				m = preview
			}
			count := 0
			switch warnings := m["warnings"].(type) {
			case []string:
				for _, w := range warnings {
					if w == "peak_hours" {
						count++
					}
				}
			case []any:
				for _, w := range warnings {
					if w == "peak_hours" {
						count++
					}
				}
			}
			if tc.want == "" {
				if count != 0 || m["peakHours"] != nil {
					t.Fatalf("unexpected peak notice: %v", m)
				}
			} else {
				peak, _ := m["peakHours"].(map[string]any)
				if count != 1 || peak["nextOffPeakAt"] != tc.want || peak["calendar"] != "weekday_rule" {
					t.Fatalf("peak notice: %v", m)
				}
				if tc.lane && m["status"] != "user_decision_required" {
					t.Fatalf("lane must preserve approval: %v", m)
				}
			}
		})
	}
}

// DeepSeek 的模型取值是 ["供应方","模型"] 数组写法：分档不可用的提示与改档预览都只说显示名，
// 不露这种写法，也不露机器编号；取不到机器名时写「这台电脑」。
func TestTierUnavailableHintNamesModelsForDSH(t *testing.T) {
	const flash, pro = `["deepseek-official","deepseek-v4-flash"]`, `["deepseek-official","deepseek-v4-pro"]`
	a := newTestApp()
	_ = a.agentKeys.Recheck(context.Background(), "userA", true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	yes := true
	// m1 是起会话的这台电脑（没有名字），清单里只有 Flash；m2 是同一账号的另一台，清单里有 Pro。
	for _, m := range []struct{ id, label, model string }{{"m1", "DeepSeek V4 Flash", flash}, {"m2", "DeepSeek V4 Pro", pro}} {
		dc := seedOwnedMachine(a, "userA", m.id, "")
		hostname := ""
		if m.id == "m2" {
			hostname = "办公室电脑"
		}
		a.registry.Connect(m.id, hostname, "~/work", []AgentInfo{{Name: "deepseek", Vendor: "deepseek-harness", Installed: true, State: AgentIdle, Readiness: &yes}}, MachineScope{})
		dc.dshACPCap = true
		at := time.Now().UnixMilli()
		if err := a.agentReadiness.store.Put(ctx, wire.AgentReadiness{Version: 1, CheckID: "rd_" + m.id, MachineID: m.id, Agent: "deepseek", Ready: true, CheckedAt: at, ExpiresAt: at + wire.AgentReadinessTTLMillis, Items: []wire.ReadinessItem{},
			Catalog: &wire.ReadinessCatalog{Default: wire.ReadinessSelection{Model: m.model}, Models: []wire.ReadinessModel{{ID: m.model, Label: m.label, Efforts: []string{}}}}}); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := a.dispatchPolicies.put(ctx, "userA", 0, dispatchPolicy{Tiers: []dispatchTier{{Key: "deep", Label: "深度", Agent: "deepseek", Model: pro, Description: "难题"}}}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	// 分档起会话：Pro 在 m1 上不可选。
	_, err = a.resolveDispatch(ctx, "userA", "m1", dispatchRequest{Tier: "deep", Agent: "deepseek"})
	var hinted hintedError
	if !errors.As(err, &hinted) || hinted.code != "tier_option_unavailable" {
		t.Fatalf("want tier_option_unavailable, got %v", err)
	}
	for _, want := range []string{"DeepSeek V4 Pro", "DeepSeek V4 Flash", "这台电脑"} {
		if !strings.Contains(hinted.hint, want) {
			t.Fatalf("hint lacks %q: %s", want, hinted.hint)
		}
	}
	for _, leak := range []string{"[", `"`, "m1", "deepseek-v4"} {
		if strings.Contains(hinted.hint, leak) {
			t.Fatalf("hint leaks %q: %s", leak, hinted.hint)
		}
	}
	// 改档预览：改一档的模型、新增一档。
	cred := agentCredential{ID: "dsh_tier_preview", Owner: "userA", Scopes: agentScopes}
	raw, _ := json.Marshal(map[string]any{"expectedRevision": rec.Revision, "policy": dispatchPolicy{Tiers: []dispatchTier{
		{Key: "deep", Label: "深度", Agent: "deepseek", Model: flash, Description: "难题"},
		{Label: "快速", Agent: "deepseek", Model: pro, Description: "小活"},
	}}})
	out, err := a.agentUpdateDispatchPolicy(ctx, cred, raw)
	if err != nil {
		t.Fatal(err)
	}
	// 智能体改档先出同意卡，预览在返回值的 preview 里。
	preview, _ := out.(map[string]any)["preview"].(map[string]any)
	changes, _ := preview["changes"].([]string)
	if len(changes) != 2 || changes[0] != "「深度」：deepseek / DeepSeek V4 Pro → deepseek / DeepSeek V4 Flash" || changes[1] != "新增「快速」：deepseek / DeepSeek V4 Pro；用途：小活" {
		t.Fatalf("preview changes: %q", changes)
	}
	// 回执里每一档的 model 是回填用的键，另附 modelLabel / provider；不出现数组写法，也不出现 native。
	proposed, _ := preview["proposed"].(map[string]any)
	tiers, _ := proposed["tiers"].([]dispatchTierShown)
	if len(tiers) != 2 || tiers[0].Model != "deepseek-official/deepseek-v4-flash" || tiers[0].ModelLabel != "DeepSeek V4 Flash" || tiers[0].Provider != "deepseek-official" ||
		tiers[1].Model != "deepseek-official/deepseek-v4-pro" || tiers[1].ModelLabel != "DeepSeek V4 Pro" {
		t.Fatalf("proposed tiers must carry key + label + provider: %+v", tiers)
	}
	if body, _ := json.Marshal(out); strings.Contains(string(body), `\"deepseek-official\"`) {
		t.Fatalf("receipt leaks the array form: %s", body)
	}
}
