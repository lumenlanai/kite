package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

type appWriteProbe struct {
	mu          sync.Mutex
	runs        int
	calls       []appWriteCall
	creds       []ext.AgentCaller
	ownRuns     int
	ownAsk      int
	auditDetail string
}

func (p *appWriteProbe) record(ctx context.Context, call appWriteCall) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cred, _ := ext.ToolCallerFromContext(ctx)
	p.runs++
	p.calls = append(p.calls, call)
	p.creds = append(p.creds, cred)
}

func (p *appWriteProbe) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.runs
}

func (p *appWriteProbe) last() (appWriteCall, ext.AgentCaller) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.calls) == 0 {
		return appWriteCall{}, ext.AgentCaller{}
	}
	return p.calls[len(p.calls)-1], p.creds[len(p.creds)-1]
}

func setAppWriteFixture(t *testing.T, tool string, entry appWrite) {
	t.Helper()
	prior, had := appWriteTable[tool]
	appWriteTable[tool] = entry
	t.Cleanup(func() {
		if had {
			appWriteTable[tool] = prior
		} else {
			delete(appWriteTable, tool)
		}
	})
}

func appWriteManifest(name string, permissions ...string) string {
	enc, _ := json.Marshal(permissions)
	return `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}],` +
		`"entry":"main","uses":["self:*"],"permissions":` + string(enc) + `}`
}

func installWriteTestApp(t *testing.T, a *App, router *gin.Engine, token, name, source string, permissions ...string) string {
	t.Helper()
	options := addonFixtureOptions{
		name: name, prefix: name, protocol: "1.6", servers: `{}`, tools: `{}`,
		app:    appWriteManifest(name, permissions...),
		views:  map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>" + name + "</p>")},
		assets: map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# " + name)},
	}
	client := relaytestHTTP(router, token)
	var inspect gin.H
	if source == "official" || source == "builtin" {
		serveSignedAddonFixture(t, a, source, "1.0.0", `,"description":{"en":"B2 app","zh":"B2 应用"}`, options)
		inspect = gin.H{"name": name}
	} else {
		origin := serveAddonFixture(t, a, "1.0.0", `,"description":{"en":"B2 app","zh":"B2 应用"}`, nil, options)
		inspect = gin.H{"url": origin}
	}
	reply := client.Request(http.MethodPost, "/v1/plugins/inspect", inspect)
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	var preview wire.PluginInstallPreview
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &preview))
	view := installAddonFixture(t, a, router, token, addonInstallInput{
		InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
		RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "b2-" + name,
	})
	return view.InstallID
}

func chooseWritePermission(t *testing.T, router *gin.Engine, token, installID string, choices gin.H) {
	t.Helper()
	reply := relaytestHTTP(router, token).Request(http.MethodPost, "/v1/plugins/"+installID+":set-permissions", gin.H{"choices": choices})
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
}

func postAppWrite(t *testing.T, client relaytest.Client, installID, tool, key string, args gin.H) wire.AppCallReply {
	t.Helper()
	raw, err := json.Marshal(args)
	mcpCheck.NoError(t, err)
	reply := client.Request(http.MethodPost, "/v1/apps/"+installID+"/calls",
		wire.AppCallRequest{View: "main", Name: tool, Arguments: raw, IdempotencyKey: key})
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	var out wire.AppCallReply
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &out))
	return out
}

func appGetCall(t *testing.T, client relaytest.Client, installID, callID string) (int, wire.AppCallReply) {
	t.Helper()
	reply := client.Request(http.MethodGet, "/v1/apps/"+installID+"/calls/"+callID, nil)
	var out wire.AppCallReply
	if reply.Code == http.StatusOK {
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &out))
	}
	return reply.Code, out
}

func answerAppApproval(t *testing.T, client relaytest.Client, decisionID, answer string) int {
	t.Helper()
	reply := client.Request(http.MethodPost, "/v1/decisions/"+decisionID+"/answer", gin.H{"answer": answer})
	return reply.Code
}

func appCardFaceOfVariant(t *testing.T, a *App, decisionID string) actionApproval {
	t.Helper()
	ap, ok := a.approvalOf(decisionID)
	mcpCheck.True(t, ok, decisionID)
	return ap
}

// TestAppWriteArbitration covers permission arbitration, the write table's
// four classes, identity isolation, denial paths and the app.write audit.
func TestAppWriteArbitration(t *testing.T) {
	app, router, _ := setupMCP(t)
	const token, actor = "b2arb", "user-b2arb"
	web := relaytestHTTP(router, token)
	var probe appWriteProbe

	// The write table must give every real write tool except own_ask a card face.
	for tool, entry := range appWriteTable {
		if entry.class != appWriteOwnAsk {
			mcpCheck.True(t, entry.card != nil, "missing card face for %s", tool)
		}
	}

	setAppWriteFixture(t, sessiontools.UpdateDispatchPolicy, appWrite{
		class: appWriteDirect,
		run: func(a *App, ctx context.Context, call appWriteCall) (any, error) {
			probe.record(ctx, call)
			probe.mu.Lock()
			probe.auditDetail = appAuditDetail(ctx, "task=tk_fixture")
			probe.mu.Unlock()
			return map[string]any{"status": "saved"}, nil
		},
		card: func(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
			return appCardFace{
				Variant: appActionDispatchPolicy,
				Facts:   []ext.DecisionApprovalFact{{Code: "tierAdd", Params: map[string]string{"name": "x", "to": "y"}, Tone: "warn"}},
			}, nil
		},
	})
	setAppWriteFixture(t, sessiontools.SetActionConcurrency, appWrite{
		class: appWriteOwnCard,
		run: func(a *App, ctx context.Context, call appWriteCall) (any, error) {
			cred, _ := ctx.Value(sessionToolAgentKey{}).(agentCredential)
			if cred.App != nil && cred.App.AskFirst {
				return nil, errAppMustAsk
			}
			probe.mu.Lock()
			defer probe.mu.Unlock()
			probe.ownRuns++
			return map[string]any{"status": "applied"}, nil
		},
		card: func(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
			return appCardFace{
				Variant: appActionActionLimits, Subject: "MixAction",
				Facts: []ext.DecisionApprovalFact{{Code: "limitChange", Params: map[string]string{"from": "1", "to": "2"}}},
			}, nil
		},
	})
	setAppWriteFixture(t, sessiontools.RequestActionForceEnd, appWrite{
		class: appWriteOwnAsk,
		run: func(a *App, ctx context.Context, call appWriteCall) (any, error) {
			probe.ownAsk++
			return map[string]any{"status": "needs_user_decision", "decisionId": "av_retro_b2"}, nil
		},
	})

	signed := installWriteTestApp(t, app, router, token, "b2signed", "official", "dispatch_policy_manage")
	undeclared := installWriteTestApp(t, app, router, token, "b2undecl", "official")

	// Four authorization states: undeclared, pending, denied and allowed.
	// b2undecl declares nothing, so the tool is undeclared for it.
	// b2signed declares dispatch_policy_manage below.
	args := gin.H{"policy": gin.H{"tiers": []any{}}, "expectedRevision": 0, "secretArg": "b2-secret-arg-value"}
	noDecl := postAppWrite(t, web, undeclared, sessiontools.UpdateDispatchPolicy, "state-undeclared", args)
	mcpCheck.Equal(t, "failed", noDecl.Status)
	mcpCheck.Equal(t, wire.AppErrToolUndeclared, noDecl.Code)
	undeclaredAudit, err := json.Marshal(app.audit.Query(AuditQuery{Kind: "app.call_undeclared", Actor: actor, Target: undeclared, Limit: 10}))
	mcpCheck.NoError(t, err)
	mcpCheck.Contains(t, string(undeclaredAudit), undeclared)

	pending := postAppWrite(t, web, signed, sessiontools.UpdateDispatchPolicy, "state-pending", args)
	mcpCheck.Equal(t, "failed", pending.Status)
	mcpCheck.Equal(t, wire.AppErrPermissionRequired, pending.Code)
	mcpCheck.Equal(t, 0, probe.count())

	chooseWritePermission(t, router, token, signed, gin.H{"dispatch_policy_manage": "deny"})
	denied := postAppWrite(t, web, signed, sessiontools.UpdateDispatchPolicy, "state-denied", args)
	mcpCheck.Equal(t, "failed", denied.Status)
	mcpCheck.Equal(t, wire.AppErrPermissionRequired, denied.Code)
	mcpCheck.Equal(t, 0, probe.count())

	chooseWritePermission(t, router, token, signed, gin.H{"dispatch_policy_manage": "allow"})
	allowed := postAppWrite(t, web, signed, sessiontools.UpdateDispatchPolicy, "state-allowed", args)
	mcpCheck.Equal(t, "done", allowed.Status, allowed.Code)
	mcpCheck.Equal(t, 1, probe.count())
	call, cred := probe.last()
	mcpCheck.Equal(t, "user:"+actor, cred.ID)
	mcpCheck.Equal(t, actor, cred.Owner)
	mcpCheck.Equal(t, "", cred.ClientID)
	mcpCheck.True(t, cred.App != nil)
	mcpCheck.Equal(t, signed, cred.App.InstallID)
	mcpCheck.Equal(t, "dispatch_policy_manage", cred.App.Permission)
	mcpCheck.True(t, cred.App.Title != "")
	mcpCheck.False(t, cred.App.ThirdParty)
	mcpCheck.False(t, cred.App.AskFirst)
	key, err := json.Marshal(call.key)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, `"`+appWriteKey(signed, "state-allowed")+`"`, string(key))
	mcpCheck.True(t, len(call.key) <= 80, "key length %d", len(call.key))
	mcpCheck.NotEqual(t, "state-allowed", call.key)
	mcpCheck.Contains(t, string(call.args), "b2-secret-arg-value")
	probe.mu.Lock()
	mcpCheck.Equal(t, "task=tk_fixture via=app install="+signed, probe.auditDetail)
	probe.mu.Unlock()

	// Write operations on a demo account are always refused.
	priorDemo := app.cfg.DemoActors
	app.cfg.DemoActors = []string{actor}
	t.Cleanup(func() { app.cfg.DemoActors = priorDemo })
	demo := postAppWrite(t, web, signed, sessiontools.UpdateDispatchPolicy, "demo-write", args)
	mcpCheck.Equal(t, wire.AppErrNotAllowed, demo.Code)
	mcpCheck.Equal(t, 1, probe.count())
	app.cfg.DemoActors = priorDemo

	// A write operation without a request idempotency key is refused as input.
	missingKey := postAppWrite(t, web, signed, sessiontools.UpdateDispatchPolicy, "", args)
	mcpCheck.Equal(t, "failed", missingKey.Status)
	mcpCheck.Equal(t, "mcp_input_invalid", missingKey.Code)
	mcpCheck.True(t, missingKey.Detail != nil && missingKey.Detail.Field == "idempotencyKey")
	mcpCheck.Contains(t, string(missingKey.Result), "idempotencyKey")
	mcpCheck.Equal(t, 1, probe.count())

	// The app.write audit carries install, permission and class, never arguments.
	audits := app.audit.Query(AuditQuery{Kind: AuditAppWrite, Actor: actor, Target: sessiontools.UpdateDispatchPolicy, Limit: 20})
	mcpCheck.True(t, len(audits) > 0)
	foundOK := false
	for _, entry := range audits {
		mcpCheck.NotContains(t, entry.Detail, "b2-secret-arg-value")
		if entry.Result == "ok" && strings.Contains(entry.Detail, signed) &&
			strings.Contains(entry.Detail, "dispatch_policy_manage") && strings.Contains(entry.Detail, "direct") &&
			!strings.Contains(entry.Detail, "b2-secret-arg-value") {
			foundOK = true
		}
	}
	mcpCheck.True(t, foundOK, "%+v", audits)

	// A recognised write refused because the install is disabled is audited as
	// denied; so is one refused by the rate limit. Neither leaks the arguments.
	_, err = app.setAddonState(t.Context(), actor, signed, "disabled", nil)
	mcpCheck.NoError(t, err)
	disabledWrite := postAppWrite(t, web, signed, sessiontools.UpdateDispatchPolicy, "audit-disabled", args)
	mcpCheck.Equal(t, wire.AppErrUnavailable, disabledWrite.Code)
	_, err = app.setAddonState(t.Context(), actor, signed, "active", nil)
	mcpCheck.NoError(t, err)
	app.appCallRate.mu.Lock()
	priorWindows := app.appCallRate.windows
	app.appCallRate.windows = map[string]appRateWindow{signed: {start: time.Now(), count: appCallsPerInstall}}
	app.appCallRate.mu.Unlock()
	limited := postAppWrite(t, web, signed, sessiontools.UpdateDispatchPolicy, "audit-limited", args)
	mcpCheck.Equal(t, wire.AppErrRateLimited, limited.Code)
	app.appCallRate.mu.Lock()
	app.appCallRate.windows = priorWindows
	app.appCallRate.mu.Unlock()
	deniedAudits := app.audit.Query(AuditQuery{Kind: AuditAppWrite, Actor: actor, Target: sessiontools.UpdateDispatchPolicy, Limit: 100})
	foundDenied := 0
	for _, entry := range deniedAudits {
		mcpCheck.NotContains(t, entry.Detail, "b2-secret-arg-value")
		if entry.Result == "denied" && strings.Contains(entry.Detail, signed) &&
			strings.Contains(entry.Detail, "dispatch_policy_manage") && strings.Contains(entry.Detail, "direct") {
			foundDenied++
		}
	}
	mcpCheck.True(t, foundDenied >= 2, "%+v", deniedAudits)

	// A third-party direct write becomes an application card and does not write
	// before approval. The frontend prepends the fixed "third-party app" row from
	// approval.app.thirdParty, so the backend keeps only the card's own facts.
	third := installWriteTestApp(t, app, router, token, "b2third", "third_party", "dispatch_policy_manage")
	chooseWritePermission(t, router, token, third, gin.H{"dispatch_policy_manage": "allow"})
	thirdReply := postAppWrite(t, web, third, sessiontools.UpdateDispatchPolicy, "third-direct", args)
	mcpCheck.Equal(t, "needs_confirmation", thirdReply.Status, thirdReply.Code)
	mcpCheck.True(t, strings.HasPrefix(thirdReply.CallID, approvalIDPrefix))
	mcpCheck.True(t, thirdReply.Decision != nil && len(thirdReply.Decision.DecisionIDs) == 1 && thirdReply.Decision.DecisionIDs[0] == thirdReply.CallID)
	mcpCheck.Equal(t, 1, probe.count(), "third-party direct write ran before the card")
	ap := appCardFaceOfVariant(t, app, thirdReply.CallID)
	mcpCheck.Equal(t, approvalAppAction, ap.Kind)
	mcpCheck.True(t, ap.Payload.App != nil)
	mcpCheck.Equal(t, third, ap.Payload.App.InstallID)
	mcpCheck.Equal(t, "dispatch_policy_manage", ap.Payload.App.Permission)
	mcpCheck.Equal(t, sessiontools.UpdateDispatchPolicy, ap.Payload.App.Tool)
	mcpCheck.True(t, ap.Payload.App.Title != "")
	mcpCheck.True(t, ap.Payload.App.ThirdParty)
	mcpCheck.Equal(t, appActionDispatchPolicy, ap.Payload.Variant)
	mcpCheck.True(t, len(ap.Payload.Facts) == 1)
	mcpCheck.Equal(t, "warn", ap.Payload.Facts[0].Tone)
	// Creating the application card records a pending app.write audit.
	pendingAudits := app.audit.Query(AuditQuery{Kind: AuditAppWrite, Actor: actor, Target: sessiontools.UpdateDispatchPolicy, Limit: 100})
	foundPending := false
	for _, entry := range pendingAudits {
		mcpCheck.NotContains(t, entry.Detail, "b2-secret-arg-value")
		if entry.Result == "pending" && strings.Contains(entry.Detail, third) &&
			strings.Contains(entry.Detail, "dispatch_policy_manage") && strings.Contains(entry.Detail, "direct") {
			foundPending = true
		}
	}
	mcpCheck.True(t, foundPending, "%+v", pendingAudits)
	decision, found, err := app.decisions.GetDecision(t.Context(), actor, thirdReply.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	view := app.decisionViewOf(decision)
	mcpCheck.True(t, view.Approval != nil && view.Approval.App != nil)
	mcpCheck.Equal(t, ap.Payload.App.Title, view.Approval.App.Title)
	mcpCheck.True(t, view.Approval.App.ThirdParty)
	mcpCheck.Equal(t, "warn", view.Approval.Facts[0].Tone)
	mcpCheck.False(t, view.Approval.Irreversible)

	// A tool opened by two permissions passes when the first declared one is
	// denied and the second is allowed; both denied asks for permission.
	multi := installWriteTestApp(t, app, router, token, "b2multi", "official", "debug_manage", "container_manage")
	pendingMulti := postAppWrite(t, web, multi, "kite_list_machines", "multi-pending", gin.H{})
	mcpCheck.Equal(t, wire.AppErrPermissionRequired, pendingMulti.Code)
	chooseWritePermission(t, router, token, multi, gin.H{"debug_manage": "deny", "container_manage": "allow"})
	allowedMulti := postAppWrite(t, web, multi, "kite_list_machines", "multi-second-allowed", gin.H{})
	mcpCheck.Equal(t, "done", allowedMulti.Status, allowedMulti.Code)
	chooseWritePermission(t, router, token, multi, gin.H{"debug_manage": "deny", "container_manage": "deny"})
	deniedMulti := postAppWrite(t, web, multi, "kite_list_machines", "multi-both-denied", gin.H{})
	mcpCheck.Equal(t, wire.AppErrPermissionRequired, deniedMulti.Code)

	// A tool opened by both the narrow linked-action permission and a wider one
	// prefers the wider permission; the narrow one is used only when it is the
	// remaining allowed choice.
	wide := installWriteTestApp(t, app, router, token, "b2wide", "official", "action_files", "action_insights", "action_files_manage")
	chooseWritePermission(t, router, token, wide, gin.H{"action_files": "allow", "action_insights": "allow", "action_files_manage": "allow"})
	wideInstall, err := app.addons.getInstall(t.Context(), wide)
	mcpCheck.NoError(t, err)
	gotPerm, err := app.appCallPermission(t.Context(), actor, appIdentityOf(wideInstall), sessiontools.ListActionFiles)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "action_insights", gotPerm)
	chooseWritePermission(t, router, token, wide, gin.H{"action_insights": "deny"})
	gotPerm, err = app.appCallPermission(t.Context(), actor, appIdentityOf(wideInstall), sessiontools.ListActionFiles)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "action_files_manage", gotPerm)
	chooseWritePermission(t, router, token, wide, gin.H{"action_files_manage": "deny"})
	gotPerm, err = app.appCallPermission(t.Context(), actor, appIdentityOf(wideInstall), sessiontools.ListActionFiles)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "action_files", gotPerm)

	// A third-party own_card tool stops before writing and the bridge sends an
	// application card instead.
	mixed := installWriteTestApp(t, app, router, token, "b2mix", "third_party", "action_manage")
	chooseWritePermission(t, router, token, mixed, gin.H{"action_manage": "allow"})
	mixedReply := postAppWrite(t, web, mixed, sessiontools.SetActionConcurrency, "mix-card", gin.H{"actionId": "tk_fixture", "max": 2})
	mcpCheck.Equal(t, "needs_confirmation", mixedReply.Status, mixedReply.Code)
	mcpCheck.True(t, strings.HasPrefix(mixedReply.CallID, approvalIDPrefix))
	probe.mu.Lock()
	mcpCheck.Equal(t, 0, probe.ownRuns)
	probe.mu.Unlock()
	mixedAP := appCardFaceOfVariant(t, app, mixedReply.CallID)
	mcpCheck.Equal(t, approvalAppAction, mixedAP.Kind)
	mcpCheck.True(t, mixedAP.Payload.App != nil && mixedAP.Payload.App.ThirdParty)
	mcpCheck.Equal(t, appActionActionLimits, mixedAP.Payload.Variant)
	// The third-party card builder runs through the bridge too: its card carries
	// the frozen tool and arguments the bridge will run after approval.
	frozen, err := decodeFrozenApproval[frozenAppAction](mixedAP)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, sessiontools.SetActionConcurrency, frozen.Tool)
	mcpCheck.Equal(t, appWriteKey(mixed, "mix-card"), frozen.Key)

	// own_ask returns done with the pending decision id and writes no app card.
	askApp := installWriteTestApp(t, app, router, token, "b2ask", "official", "action_manage")
	chooseWritePermission(t, router, token, askApp, gin.H{"action_manage": "allow"})
	askReply := postAppWrite(t, web, askApp, sessiontools.RequestActionForceEnd, "ask-key", gin.H{"actionId": "tk_fixture"})
	mcpCheck.Equal(t, "done", askReply.Status, askReply.Code)
	mcpCheck.Contains(t, string(askReply.Result), "av_retro_b2")
	mcpCheck.Equal(t, 1, probe.ownAsk)
}

// TestAppActionCardRunsOnce covers app_action and tool-own-card idempotency,
// one execution, cross-install isolation, pre-execution rechecks and the
// getAppCall state mapping.
func TestAppActionCardRunsOnce(t *testing.T) {
	app, router, _ := setupMCP(t)
	const token, actor = "b2card", "user-b2card"
	ctx := t.Context()
	web := relaytestHTTP(router, token)
	if app.actionGrants.db != nil {
		_, err := app.actionGrants.db.ExecContext(ctx, `DELETE FROM account_action_defaults WHERE owner=?`, actor)
		mcpCheck.NoError(t, err)
		t.Cleanup(func() {
			_, _ = app.actionGrants.db.ExecContext(context.Background(), `DELETE FROM account_action_defaults WHERE owner=?`, actor)
		})
	}

	countAudit := func(kind AuditKind, target, result, needle string) int {
		n := 0
		for _, entry := range app.audit.Query(AuditQuery{Kind: kind, Actor: actor, Target: target, Limit: 200}) {
			if entry.Result == result && (needle == "" || strings.Contains(entry.Detail, needle)) {
				n++
			}
		}
		return n
	}
	decisionCounts := func() (total, pending int) {
		all, err := app.decisions.ListDecisions(ctx, actor, false, 200)
		mcpCheck.NoError(t, err)
		waiting, err := app.decisions.ListDecisions(ctx, actor, true, 200)
		mcpCheck.NoError(t, err)
		return len(all), len(waiting)
	}

	var mu sync.Mutex
	stopRuns := 0
	stopGone := false
	stopBlock := false
	stopStarted := make(chan struct{}, 4)
	stopRelease := make(chan struct{})
	setAppWriteFixture(t, "kite_stop_container", appWrite{
		class: appWriteCard,
		run: func(a *App, ctx context.Context, call appWriteCall) (any, error) {
			mu.Lock()
			stopRuns++
			block, started, release := stopBlock, stopStarted, stopRelease
			mu.Unlock()
			if block {
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
			}
			return map[string]any{"status": "stopped"}, nil
		},
		card: func(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
			mu.Lock()
			gone := stopGone
			mu.Unlock()
			if gone {
				return appCardFace{}, errors.New("not_found")
			}
			return appCardFace{
				Variant: appActionContainerStop, Subject: "Box",
				Facts:        []ext.DecisionApprovalFact{{Code: "interrupt", Params: map[string]string{"n": "1"}, Tone: "warn"}},
				Irreversible: true,
			}, nil
		},
	})

	// A tool's own consent card through the real action end tool.
	setAppWriteFixture(t, sessiontools.EndAction, appWrite{
		class: appWriteOwnCard,
		run: func(a *App, ctx context.Context, call appWriteCall) (any, error) {
			cred, _ := ctx.Value(sessionToolAgentKey{}).(agentCredential)
			return a.agentEndActionTool(ctx, cred, call.args)
		},
		card: func(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
			return appCardFace{Variant: appActionActionLimits, Subject: "OwnCard"}, nil
		},
	})

	// A real defaults write checks that its business audit names the installation.
	setAppWriteFixture(t, sessiontools.SetActionDefaults, appWrite{
		class: appWriteOwnCard,
		run: func(a *App, ctx context.Context, call appWriteCall) (any, error) {
			cred, _ := ctx.Value(sessionToolAgentKey{}).(agentCredential)
			return a.agentSetActionDefaults(ctx, cred, call.args)
		},
		card: func(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
			return appCardFace{Variant: appActionActionLimits, Subject: "Defaults"}, nil
		},
	})

	// Third-party own_card: AskFirst stops before writing; after approval the
	// same tool runs without AskFirst; if it now needs its own card the outcome
	// is failed + preview_stale and no orphan card is stored. The switches also
	// cover a tool-created own card, state changes after approval and declined replay.
	var mixMu sync.Mutex
	mixNeedOwn := false
	mixConflict := false
	mixCreateOwn := false
	mixRuns := 0
	mixCalls := 0
	var mixStaleErr error
	setAppWriteFixture(t, sessiontools.SetActionConcurrency, appWrite{
		class: appWriteOwnCard,
		run: func(a *App, ctx context.Context, call appWriteCall) (any, error) {
			cred, _ := ctx.Value(sessionToolAgentKey{}).(agentCredential)
			mixMu.Lock()
			mixCalls++
			conflict, needOwn, createOwn := mixConflict, mixNeedOwn, mixCreateOwn
			mixMu.Unlock()
			if conflict {
				return nil, errors.New("conflict")
			}
			if cred.App != nil && cred.App.AskFirst && !createOwn {
				return nil, errAppMustAsk
			}
			if createOwn || needOwn {
				keyed := appWriteArgsWithKey(call.args, call.key)
				input, err := a.consentToolInput(ctx, cred, call.tool, keyed)
				if err != nil {
					return nil, err
				}
				id, replay, err := a.lookupConsent(ctx, cred, approvalRaiseLimit, input)
				if err != nil || replay != nil {
					return replay, err
				}
				ap := actionApproval{Kind: approvalRaiseLimit, Payload: actionApprovalPayload{
					Kind: approvalRaiseLimit, From: 1, To: 2, Max: 1,
				}}
				result, err := a.createConsent(ctx, cred, id, input, ap, nil, map[string]any{"from": 1, "to": 2}, approvalAsk(approvalRaiseLimit, "", nil), "")
				if err != nil {
					if needOwn {
						mixMu.Lock()
						mixStaleErr = err
						mixMu.Unlock()
					}
					return nil, err
				}
				return result, nil
			}
			mixMu.Lock()
			mixRuns++
			mixMu.Unlock()
			return map[string]any{"status": "applied"}, nil
		},
		card: func(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
			return appCardFace{
				Variant: appActionActionLimits, Subject: "MixAction",
				Facts: []ext.DecisionApprovalFact{{Code: "limitChange", Params: map[string]string{"from": "1", "to": "2"}}},
			}, nil
		},
	})

	cardA := installWriteTestApp(t, app, router, token, "b2carda", "official", "container_manage")
	cardB := installWriteTestApp(t, app, router, token, "b2cardb", "official", "container_manage")
	ownApp := installWriteTestApp(t, app, router, token, "b2own", "official", "action_manage")
	mixApp := installWriteTestApp(t, app, router, token, "b2mixcard", "third_party", "action_manage")
	for _, id := range []string{cardA, cardB} {
		chooseWritePermission(t, router, token, id, gin.H{"container_manage": "allow"})
	}
	chooseWritePermission(t, router, token, ownApp, gin.H{"action_manage": "allow"})
	chooseWritePermission(t, router, token, mixApp, gin.H{"action_manage": "allow"})

	// A real defaults write through the application bridge records via=app and
	// the install id in the business audit.
	defaultsReply := postAppWrite(t, web, ownApp, sessiontools.SetActionDefaults, "defaults-tighten",
		gin.H{"expectedRevision": 0, "maxConcurrent": 5})
	mcpCheck.Equal(t, "done", defaultsReply.Status, defaultsReply.Code)
	mcpCheck.Contains(t, string(defaultsReply.Result), "updated")
	defaultsAudits := app.audit.Query(AuditQuery{Kind: AuditActionGrant, Actor: actor, Result: "defaults_set", Limit: 20})
	foundDefaultsSource := false
	for _, entry := range defaultsAudits {
		if strings.Contains(entry.Detail, "via=app install="+ownApp) && strings.Contains(entry.Detail, "by=agent:user:"+actor) {
			foundDefaultsSource = true
		}
	}
	mcpCheck.True(t, foundDefaultsSource, "%+v", defaultsAudits)

	stopArgs := gin.H{"containerId": "box-1"}
	first := postAppWrite(t, web, cardA, "kite_stop_container", "run-once", stopArgs)
	mcpCheck.Equal(t, "needs_confirmation", first.Status, first.Code)
	mcpCheck.True(t, strings.HasPrefix(first.CallID, approvalIDPrefix))
	second := postAppWrite(t, web, cardA, "kite_stop_container", "run-once", stopArgs)
	mcpCheck.Equal(t, first.CallID, second.CallID, "same key must return the same card")
	mu.Lock()
	mcpCheck.Equal(t, 0, stopRuns)
	mu.Unlock()
	code, pending := appGetCall(t, web, cardA, first.CallID)
	mcpCheck.Equal(t, http.StatusOK, code)
	mcpCheck.Equal(t, "needs_confirmation", pending.Status)

	// Two installs with the same arguments get two distinct cards, and neither
	// can read the other install's call.
	other := postAppWrite(t, web, cardB, "kite_stop_container", "run-once", stopArgs)
	mcpCheck.Equal(t, "needs_confirmation", other.Status, other.Code)
	mcpCheck.NotEqual(t, first.CallID, other.CallID)
	crossCode, _ := appGetCall(t, web, cardA, other.CallID)
	mcpCheck.Equal(t, http.StatusNotFound, crossCode)
	crossReply := web.Request(http.MethodGet, "/v1/apps/"+cardA+"/calls/"+other.CallID, nil)
	mcpCheck.Contains(t, crossReply.Body.String(), wire.AppErrCallNotFound)

	// Approving runs the frozen write once; a second answer or a sweep does not.
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, first.CallID, "approval.approve"))
	mu.Lock()
	mcpCheck.Equal(t, 1, stopRuns)
	mu.Unlock()
	mcpCheck.Equal(t, http.StatusConflict, answerAppApproval(t, web, first.CallID, "approval.approve"))
	app.sweepApprovals(t.Context())
	mu.Lock()
	mcpCheck.Equal(t, 1, stopRuns)
	mu.Unlock()
	code, done := appGetCall(t, web, cardA, first.CallID)
	mcpCheck.Equal(t, http.StatusOK, code)
	mcpCheck.Equal(t, "done", done.Status, done.Code)
	var doneBody struct {
		DecisionID string            `json:"decisionId"`
		Receipt    map[string]string `json:"receipt"`
	}
	appToolResultPayload(t, done, &doneBody)
	mcpCheck.Equal(t, first.CallID, doneBody.DecisionID)
	mcpCheck.True(t, doneBody.Receipt != nil)

	// Declining a card maps to ops_call_rejected.
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, other.CallID, "approval.decline"))
	_, declined := appGetCall(t, web, cardB, other.CallID)
	mcpCheck.Equal(t, "failed", declined.Status)
	mcpCheck.Equal(t, wire.AppErrCallRejected, declined.Code)

	// A withdrawn card is also rejected; a started outcome is terminal done.
	withdrawReply := postAppWrite(t, web, cardA, "kite_stop_container", "withdraw-me", stopArgs)
	mcpCheck.Equal(t, "needs_confirmation", withdrawReply.Status)
	dismiss := web.Request(http.MethodPost, "/v1/decisions/"+withdrawReply.CallID+"/dismiss", nil)
	mcpCheck.Equal(t, http.StatusOK, dismiss.Code, dismiss.Body.String())
	_, withdrawn := appGetCall(t, web, cardA, withdrawReply.CallID)
	mcpCheck.Equal(t, wire.AppErrCallRejected, withdrawn.Code)

	startedReply := postAppWrite(t, web, cardA, "kite_stop_container", "started-map", stopArgs)
	mcpCheck.Equal(t, "needs_confirmation", startedReply.Status)
	_, _, err := app.decisions.ResolveDecision(ctx, actor, startedReply.CallID, decisionAnswered, "approval.approve", decisionByUser, "web", time.Now())
	mcpCheck.NoError(t, err)
	settled, err := app.actionGrants.settleApproval(ctx, startedReply.CallID, actionApprovalOutcome{
		Status: "started", Receipt: map[string]string{"taskId": "tk_started"}, At: time.Now().UTC(),
	})
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, settled)
	_, startedGot := appGetCall(t, web, cardA, startedReply.CallID)
	mcpCheck.Equal(t, "done", startedGot.Status, startedGot.Code)
	var startedBody struct {
		DecisionID string            `json:"decisionId"`
		Receipt    map[string]string `json:"receipt"`
	}
	appToolResultPayload(t, startedGot, &startedBody)
	mcpCheck.Equal(t, startedReply.CallID, startedBody.DecisionID)
	mcpCheck.Equal(t, "tk_started", startedBody.Receipt["taskId"])

	// Unknown, expired and in-progress outcomes have their own stable codes.
	unknownReply := postAppWrite(t, web, cardA, "kite_stop_container", "unknown-map", stopArgs)
	mcpCheck.Equal(t, "needs_confirmation", unknownReply.Status)
	unknownDecision, found, err := app.decisions.GetDecision(ctx, actor, unknownReply.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	unknownAP := appCardFaceOfVariant(t, app, unknownReply.CallID)
	app.finishApprovalOutcome(ctx, unknownDecision, unknownAP, actionApprovalOutcome{Status: "unknown", At: time.Now().UTC()}, false)
	_, unknownGot := appGetCall(t, web, cardA, unknownReply.CallID)
	mcpCheck.Equal(t, wire.AppErrCallUnknown, unknownGot.Code)
	mcpCheck.True(t, countAudit(AuditAppWrite, "kite_stop_container", "unknown", cardA) > 0)

	expiredReply := postAppWrite(t, web, cardA, "kite_stop_container", "expired-map", stopArgs)
	mcpCheck.Equal(t, "needs_confirmation", expiredReply.Status)
	_, _, err = app.decisions.ResolveDecision(ctx, actor, expiredReply.CallID, decisionExpired, "", decisionByRelay, "system", time.Now())
	mcpCheck.NoError(t, err)
	_, expiredGot := appGetCall(t, web, cardA, expiredReply.CallID)
	mcpCheck.Equal(t, wire.AppErrCallExpired, expiredGot.Code)

	applyingReply := postAppWrite(t, web, cardA, "kite_stop_container", "applying-map", stopArgs)
	mcpCheck.Equal(t, "needs_confirmation", applyingReply.Status)
	_, _, err = app.decisions.ResolveDecision(ctx, actor, applyingReply.CallID, decisionAnswered, "approval.approve", decisionByUser, "web", time.Now())
	mcpCheck.NoError(t, err)
	claimed, err := app.actionGrants.claimApprovalAttempt(ctx, applyingReply.CallID, 1, false)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, claimed)
	_, applyingGot := appGetCall(t, web, cardA, applyingReply.CallID)
	mcpCheck.Equal(t, wire.AppErrCallInProgress, applyingGot.Code)
	// Clean the applying row so the sweep cannot turn it into another failure.
	finished, err := app.actionGrants.replaceApprovalOutcome(ctx, applyingReply.CallID, actionApprovalOutcome{
		Status: "applied", Attempt: 1, At: time.Now().UTC(),
	})
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, finished)

	t.Run("app_action card rechecks", func(t *testing.T) {
		// App_action pre-execution recheck: permission revoked before approval.
		permReply := postAppWrite(t, web, cardA, "kite_stop_container", "pre-revoke", stopArgs)
		mcpCheck.Equal(t, "needs_confirmation", permReply.Status)
		chooseWritePermission(t, router, token, cardA, gin.H{"container_manage": "deny"})
		mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, permReply.CallID, "approval.approve"))
		apPerm := appCardFaceOfVariant(t, app, permReply.CallID)
		mcpCheck.True(t, apPerm.Outcome != nil)
		mcpCheck.Equal(t, "failed", apPerm.Outcome.Status)
		mcpCheck.Equal(t, wire.AppErrPermissionRequired, apPerm.Outcome.Code)
		_, permGot := appGetCall(t, web, cardA, permReply.CallID)
		mcpCheck.Equal(t, wire.AppErrPermissionRequired, permGot.Code)
		mu.Lock()
		mcpCheck.Equal(t, 1, stopRuns)
		mu.Unlock()
		chooseWritePermission(t, router, token, cardA, gin.H{"container_manage": "allow"})

		// App_action pre-execution recheck: install disabled before approval.
		disabledReply := postAppWrite(t, web, cardA, "kite_stop_container", "pre-disable", stopArgs)
		mcpCheck.Equal(t, "needs_confirmation", disabledReply.Status)
		_, err = app.setAddonState(ctx, actor, cardA, "disabled", nil)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, disabledReply.CallID, "approval.approve"))
		apDisabled := appCardFaceOfVariant(t, app, disabledReply.CallID)
		mcpCheck.True(t, apDisabled.Outcome != nil)
		mcpCheck.Equal(t, "failed", apDisabled.Outcome.Status)
		mcpCheck.Equal(t, wire.AppErrUnavailable, apDisabled.Outcome.Code)
		_, disabledGot := appGetCall(t, web, cardA, disabledReply.CallID)
		mcpCheck.Equal(t, wire.AppErrUnavailable, disabledGot.Code)
		mu.Lock()
		mcpCheck.Equal(t, 1, stopRuns)
		mu.Unlock()
		_, err = app.setAddonState(ctx, actor, cardA, "active", nil)
		mcpCheck.NoError(t, err)

	})

	t.Run("tool own card rechecks", func(t *testing.T) {
		const endTaskID = "tk_b2_end_fixture"
		now := time.Now().UTC()
		mcpCheck.NoError(t, app.tasks.CreateTask(ctx, AgentTask{
			ID: endTaskID, Owner: actor, Title: "B2 action end", State: actionStateActive, CreatedAt: now, UpdatedAt: now,
		}))
		endArgs := gin.H{"actionId": endTaskID}

		// Permission revoked before approval: the real action_end card fails and
		// the action is still active.
		ownRevoke := postAppWrite(t, web, ownApp, sessiontools.EndAction, "own-revoke", endArgs)
		mcpCheck.Equal(t, "needs_confirmation", ownRevoke.Status, ownRevoke.Code)
		ownRevokeAP := appCardFaceOfVariant(t, app, ownRevoke.CallID)
		mcpCheck.Equal(t, approvalActionEnd, ownRevokeAP.Kind)
		mcpCheck.True(t, ownRevokeAP.Payload.App != nil && ownRevokeAP.Payload.App.InstallID == ownApp &&
			ownRevokeAP.Payload.App.Permission == "action_manage" && ownRevokeAP.Payload.App.Tool == sessiontools.EndAction)
		frozenRevoke, err := decodeFrozenApproval[frozenActionEnd](ownRevokeAP)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, endTaskID, frozenRevoke.Spec.TaskID)
		chooseWritePermission(t, router, token, ownApp, gin.H{"action_manage": "deny"})
		mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, ownRevoke.CallID, "approval.approve"))
		ownRevokeAP = appCardFaceOfVariant(t, app, ownRevoke.CallID)
		mcpCheck.True(t, ownRevokeAP.Outcome != nil)
		mcpCheck.Equal(t, "failed", ownRevokeAP.Outcome.Status)
		mcpCheck.Equal(t, wire.AppErrPermissionRequired, ownRevokeAP.Outcome.Code)
		endTask, found, err := app.tasks.GetTask(ctx, endTaskID)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, found && endTask.EndedAt == nil)
		_, ownRevokeGot := appGetCall(t, web, ownApp, ownRevoke.CallID)
		mcpCheck.Equal(t, wire.AppErrPermissionRequired, ownRevokeGot.Code)
		chooseWritePermission(t, router, token, ownApp, gin.H{"action_manage": "allow"})

		// Install disabled before approval: same failure with app_unavailable.
		ownDisable := postAppWrite(t, web, ownApp, sessiontools.EndAction, "own-disable", endArgs)
		mcpCheck.Equal(t, "needs_confirmation", ownDisable.Status, ownDisable.Code)
		ownDisableAP := appCardFaceOfVariant(t, app, ownDisable.CallID)
		mcpCheck.Equal(t, approvalActionEnd, ownDisableAP.Kind)
		_, err = app.setAddonState(ctx, actor, ownApp, "disabled", nil)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, ownDisable.CallID, "approval.approve"))
		ownDisableAP = appCardFaceOfVariant(t, app, ownDisable.CallID)
		mcpCheck.True(t, ownDisableAP.Outcome != nil)
		mcpCheck.Equal(t, "failed", ownDisableAP.Outcome.Status)
		mcpCheck.Equal(t, wire.AppErrUnavailable, ownDisableAP.Outcome.Code)
		endTask, found, err = app.tasks.GetTask(ctx, endTaskID)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, found && endTask.EndedAt == nil)
		_, ownDisableGot := appGetCall(t, web, ownApp, ownDisable.CallID)
		mcpCheck.Equal(t, wire.AppErrUnavailable, ownDisableGot.Code)
		_, err = app.setAddonState(ctx, actor, ownApp, "active", nil)
		mcpCheck.NoError(t, err)

		// With permission and install back, the real action_end card ends the
		// action once, records the application source, and replays without a
		// second execution or pending audit.
		ownOK := postAppWrite(t, web, ownApp, sessiontools.EndAction, "own-ok", endArgs)
		mcpCheck.Equal(t, "needs_confirmation", ownOK.Status, ownOK.Code)
		ownOKAP := appCardFaceOfVariant(t, app, ownOK.CallID)
		mcpCheck.Equal(t, approvalActionEnd, ownOKAP.Kind)
		frozenOK, err := decodeFrozenApproval[frozenActionEnd](ownOKAP)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, endTaskID, frozenOK.Spec.TaskID)
		mcpCheck.Equal(t, handoffByAgent, frozenOK.Spec.By)
		pendingBeforeReplay := countAudit(AuditAppWrite, sessiontools.EndAction, "pending", ownApp)
		mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, ownOK.CallID, "approval.approve"))
		ownOKAP = appCardFaceOfVariant(t, app, ownOK.CallID)
		mcpCheck.True(t, ownOKAP.Outcome != nil && ownOKAP.Outcome.Status == "applied", "%+v", ownOKAP.Outcome)
		mcpCheck.Equal(t, endTaskID, ownOKAP.Outcome.Receipt["taskId"])
		endTask, found, err = app.tasks.GetTask(ctx, endTaskID)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, found && endTask.EndedAt != nil)
		endedAt := *endTask.EndedAt
		_, ownOKGot := appGetCall(t, web, ownApp, ownOK.CallID)
		mcpCheck.Equal(t, "done", ownOKGot.Status, ownOKGot.Code)
		var ownOKBody struct {
			DecisionID string            `json:"decisionId"`
			Receipt    map[string]string `json:"receipt"`
		}
		appToolResultPayload(t, ownOKGot, &ownOKBody)
		mcpCheck.Equal(t, ownOK.CallID, ownOKBody.DecisionID)
		mcpCheck.Equal(t, endTaskID, ownOKBody.Receipt["taskId"])
		mcpCheck.Equal(t, 1, countAudit(AuditTaskEnd, "", "ok", "task="+endTaskID+" "))
		mcpCheck.Equal(t, 1, countAudit(AuditTaskEnd, "", "ok", "via=app install="+ownApp))
		replayOK := postAppWrite(t, web, ownApp, sessiontools.EndAction, "own-ok", endArgs)
		mcpCheck.Equal(t, "done", replayOK.Status, replayOK.Code)
		mcpCheck.Equal(t, ownOK.CallID, appReplyCardID(t, replayOK))
		endTask, found, err = app.tasks.GetTask(ctx, endTaskID)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, found && endTask.EndedAt != nil && endTask.EndedAt.Equal(endedAt))
		mcpCheck.Equal(t, 1, countAudit(AuditTaskEnd, "", "ok", "task="+endTaskID+" "))
		mcpCheck.Equal(t, pendingBeforeReplay, countAudit(AuditAppWrite, sessiontools.EndAction, "pending", ownApp))

		// Declining a real own card preserves its terminal outcome on replay:
		// same key returns ops_call_rejected and stores no new card, while a
		// different request under the same key is refused.
		const endDeclineID = "tk_b2_end_decline"
		mcpCheck.NoError(t, app.tasks.CreateTask(ctx, AgentTask{
			ID: endDeclineID, Owner: actor, Title: "B2 declined action end", State: actionStateActive, CreatedAt: now, UpdatedAt: now,
		}))
		declineArgs := gin.H{"actionId": endDeclineID}
		ownDecline := postAppWrite(t, web, ownApp, sessiontools.EndAction, "own-decline", declineArgs)
		mcpCheck.Equal(t, "needs_confirmation", ownDecline.Status, ownDecline.Code)
		mcpCheck.Equal(t, approvalActionEnd, appCardFaceOfVariant(t, app, ownDecline.CallID).Kind)
		mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, ownDecline.CallID, "approval.decline"))
		_, ownDeclineGot := appGetCall(t, web, ownApp, ownDecline.CallID)
		mcpCheck.Equal(t, wire.AppErrCallRejected, ownDeclineGot.Code)
		totalBeforeReplay, pendingBeforeReplayDecisions := decisionCounts()
		declineReplay := postAppWrite(t, web, ownApp, sessiontools.EndAction, "own-decline", declineArgs)
		mcpCheck.Equal(t, "failed", declineReplay.Status)
		mcpCheck.Equal(t, wire.AppErrCallRejected, declineReplay.Code)
		totalAfterReplay, pendingAfterReplay := decisionCounts()
		mcpCheck.Equal(t, totalBeforeReplay, totalAfterReplay)
		mcpCheck.Equal(t, pendingBeforeReplayDecisions, pendingAfterReplay)
		declineDifferent := postAppWrite(t, web, ownApp, sessiontools.EndAction, "own-decline", gin.H{"actionId": endDeclineID, "summary": "different"})
		mcpCheck.Equal(t, "failed", declineDifferent.Status)
		mcpCheck.Equal(t, "idempotency_key_reused", declineDifferent.Code)
	})

	// P0-1 barrier: the sweep claims and blocks inside the non-idempotent tool,
	// then the normal answer arrives. It must not execute the tool a second time.
	raceReply := postAppWrite(t, web, cardA, "kite_stop_container", "concurrent-reply", stopArgs)
	mcpCheck.Equal(t, "needs_confirmation", raceReply.Status, raceReply.Code)
	_, found, err = app.decisions.GetDecision(ctx, actor, raceReply.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	_, _, err = app.decisions.ResolveDecision(ctx, actor, raceReply.CallID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web", time.Now())
	mcpCheck.NoError(t, err)
	raceDecision, found, err := app.decisions.GetDecision(ctx, actor, raceReply.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	mcpCheck.True(t, app.actionGrants.db != nil, "concurrency barrier needs the SQL store")
	_, err = app.actionGrants.db.ExecContext(ctx, `UPDATE action_approvals SET created_at=? WHERE decision_id=?`, time.Now().Add(-time.Hour).UTC(), raceReply.CallID)
	mcpCheck.NoError(t, err)
	app.actionGrants.invalidateApprovalCA2(raceReply.CallID)
	mu.Lock()
	beforeRaceRuns := stopRuns
	stopBlock = true
	stopStarted = make(chan struct{}, 4)
	stopRelease = make(chan struct{})
	releaseRace := stopRelease
	mu.Unlock()
	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		app.sweepApprovals(ctx)
	}()
	select {
	case <-stopStarted:
	case <-time.After(3 * time.Second):
		close(releaseRace)
		t.Fatal("sweep did not enter the application write tool")
	}
	settleDone := make(chan struct{})
	go func() {
		defer close(settleDone)
		app.settleApprovalDecision(ctx, raceDecision)
	}()
	select {
	case <-settleDone:
	case <-time.After(2 * time.Second):
		close(releaseRace)
		<-sweepDone
		t.Fatal("normal answer executed while the sweep already owned the card")
	}
	mu.Lock()
	raceRuns := stopRuns
	stopBlock = false
	mu.Unlock()
	mcpCheck.Equal(t, beforeRaceRuns+1, raceRuns, "non-idempotent app_action executed more than once")
	close(releaseRace)
	select {
	case <-sweepDone:
	case <-time.After(3 * time.Second):
		t.Fatal("sweep did not finish after the tool returned")
	}
	raceAP := appCardFaceOfVariant(t, app, raceReply.CallID)
	mcpCheck.True(t, raceAP.Outcome != nil && raceAP.Outcome.Status == "applied", "%+v", raceAP.Outcome)
	_, raceGot := appGetCall(t, web, cardA, raceReply.CallID)
	mcpCheck.Equal(t, "done", raceGot.Status, raceGot.Code)
	mu.Lock()
	mcpCheck.Equal(t, beforeRaceRuns+1, stopRuns)
	mu.Unlock()

	// Replay after the approved delete: the current object is gone (card builder
	// would now fail), but the same key returns the original done card.
	mu.Lock()
	stopGone = true
	mu.Unlock()
	replayDeleted := postAppWrite(t, web, cardA, "kite_stop_container", "run-once", stopArgs)
	mcpCheck.Equal(t, "done", replayDeleted.Status, replayDeleted.Code)
	mcpCheck.Equal(t, first.CallID, appReplyCardID(t, replayDeleted))
	replayDeletedDifferent := postAppWrite(t, web, cardA, "kite_stop_container", "run-once", gin.H{"containerId": "box-2"})
	mcpCheck.Equal(t, "failed", replayDeletedDifferent.Status)
	mcpCheck.Equal(t, "idempotency_key_reused", replayDeletedDifferent.Code)
	mu.Lock()
	mcpCheck.Equal(t, beforeRaceRuns+1, stopRuns)
	mu.Unlock()

	// Third-party own_card that genuinely creates its own consent card exposes
	// ThirdParty on the view, and a declined card replays as rejected without a
	// new pending card or a second pending audit.
	totalBeforeOwnCard, pendingBeforeOwnCard := decisionCounts()
	mixMu.Lock()
	mixCreateOwn = true
	mixMu.Unlock()
	mixOwn := postAppWrite(t, web, mixApp, sessiontools.SetActionConcurrency, "mix-own-decline", gin.H{"actionId": "tk_fixture", "max": 3})
	mcpCheck.Equal(t, "needs_confirmation", mixOwn.Status, mixOwn.Code)
	mixOwnAP := appCardFaceOfVariant(t, app, mixOwn.CallID)
	mcpCheck.Equal(t, approvalRaiseLimit, mixOwnAP.Kind)
	mcpCheck.True(t, mixOwnAP.Payload.App != nil && mixOwnAP.Payload.App.InstallID == mixApp && mixOwnAP.Payload.App.ThirdParty)
	mixOwnDecision, found, err := app.decisions.GetDecision(ctx, actor, mixOwn.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	mixOwnView := app.decisionViewOf(mixOwnDecision)
	mcpCheck.True(t, mixOwnView.Approval != nil && mixOwnView.Approval.App != nil && mixOwnView.Approval.App.ThirdParty)
	mixOwnArgs := gin.H{"actionId": "tk_fixture", "max": 3}
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, mixOwn.CallID, "approval.decline"))
	_, mixOwnGot := appGetCall(t, web, mixApp, mixOwn.CallID)
	mcpCheck.Equal(t, wire.AppErrCallRejected, mixOwnGot.Code)
	totalAfterDecline, pendingAfterDecline := decisionCounts()
	mcpCheck.Equal(t, totalBeforeOwnCard+1, totalAfterDecline)
	mcpCheck.Equal(t, pendingBeforeOwnCard, pendingAfterDecline)
	pendingMixAudits := countAudit(AuditAppWrite, sessiontools.SetActionConcurrency, "pending", mixApp)
	replayOwnDecline := postAppWrite(t, web, mixApp, sessiontools.SetActionConcurrency, "mix-own-decline", mixOwnArgs)
	mcpCheck.Equal(t, "failed", replayOwnDecline.Status)
	mcpCheck.Equal(t, wire.AppErrCallRejected, replayOwnDecline.Code)
	totalAfterOwnDeclineReplay, pendingAfterOwnDeclineReplay := decisionCounts()
	mcpCheck.Equal(t, totalAfterDecline, totalAfterOwnDeclineReplay)
	mcpCheck.Equal(t, pendingAfterDecline, pendingAfterOwnDeclineReplay)
	mcpCheck.Equal(t, pendingMixAudits, countAudit(AuditAppWrite, sessiontools.SetActionConcurrency, "pending", mixApp))
	replayOwnDifferent := postAppWrite(t, web, mixApp, sessiontools.SetActionConcurrency, "mix-own-decline", gin.H{"actionId": "tk_fixture", "max": 4})
	mcpCheck.Equal(t, "failed", replayOwnDifferent.Status)
	mcpCheck.Equal(t, "idempotency_key_reused", replayOwnDifferent.Code)
	mixMu.Lock()
	mixCreateOwn = false
	mixMu.Unlock()

	// Third-party own_card AskFirst flow: zero writes before the card, one write
	// after approval, and a stale need-own-card after approval fails closed.
	mixCard := postAppWrite(t, web, mixApp, sessiontools.SetActionConcurrency, "mix-ask", gin.H{"actionId": "tk_fixture", "max": 2})
	mcpCheck.Equal(t, "needs_confirmation", mixCard.Status, mixCard.Code)
	mixMu.Lock()
	mcpCheck.Equal(t, 0, mixRuns)
	mixMu.Unlock()
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, mixCard.CallID, "approval.approve"))
	mixMu.Lock()
	mcpCheck.Equal(t, 1, mixRuns)
	mixCallsAfterAsk := mixCalls
	mixMu.Unlock()
	_, mixDone := appGetCall(t, web, mixApp, mixCard.CallID)
	mcpCheck.Equal(t, "done", mixDone.Status, mixDone.Code)
	// State changes after approval. The same key still replays the existing
	// app_action card without re-entering the tool.
	mixMu.Lock()
	mixConflict = true
	mixMu.Unlock()
	againMix := postAppWrite(t, web, mixApp, sessiontools.SetActionConcurrency, "mix-ask", gin.H{"actionId": "tk_fixture", "max": 2})
	mcpCheck.Equal(t, "done", againMix.Status, againMix.Code)
	mcpCheck.Equal(t, mixCard.CallID, appReplyCardID(t, againMix))
	mixMu.Lock()
	mcpCheck.Equal(t, 1, mixRuns)
	mcpCheck.Equal(t, mixCallsAfterAsk, mixCalls)
	mixConflict = false
	mixNeedOwn = true
	mixMu.Unlock()

	// The preview-stale path really calls createConsent: it must be refused
	// before storing, broadcasting or pushing an orphan card.
	totalBeforeStale, pendingBeforeStale := decisionCounts()
	mixStale := postAppWrite(t, web, mixApp, sessiontools.SetActionConcurrency, "mix-stale", gin.H{"actionId": "tk_fixture", "max": 2})
	mcpCheck.Equal(t, "needs_confirmation", mixStale.Status, mixStale.Code)
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, mixStale.CallID, "approval.approve"))
	staleAP := appCardFaceOfVariant(t, app, mixStale.CallID)
	mcpCheck.True(t, staleAP.Outcome != nil)
	mcpCheck.Equal(t, "failed", staleAP.Outcome.Status)
	mcpCheck.Equal(t, "preview_stale", staleAP.Outcome.Code)
	mixMu.Lock()
	mcpCheck.True(t, mixStaleErr != nil && mixStaleErr.Error() == "preview_stale", "%v", mixStaleErr)
	mcpCheck.Equal(t, 1, mixRuns)
	mixMu.Unlock()
	_, staleGot := appGetCall(t, web, mixApp, mixStale.CallID)
	mcpCheck.Equal(t, "preview_stale", staleGot.Code)
	totalAfterStale, pendingAfterStale := decisionCounts()
	mcpCheck.Equal(t, totalBeforeStale+1, totalAfterStale)
	mcpCheck.Equal(t, pendingBeforeStale, pendingAfterStale)

	t.Run("declined app_action audit writes to MySQL without 1406", func(t *testing.T) {
		pg, ok := app.db.(*MySQLStore)
		if !ok || pg == nil || pg.db == nil {
			t.Skip("MySQL test database not configured")
		}
		truncateExtra(t, pg, "audit_chain_anchor")
		_, err := pg.db.ExecContext(ctx, `TRUNCATE TABLE audit_log`)
		mcpCheck.NoError(t, err)
		core, logs := observer.New(zap.WarnLevel)
		auditPG := &MySQLStore{db: pg.db, log: zap.New(core), ctx: pg.ctx}
		mysqlAudit := NewMysqlAudit(auditPG)
		mysqlAudit.auditHMACKey = []byte("declined-app-action-audit")
		oldAudit := app.audit
		app.audit = mysqlAudit
		t.Cleanup(func() { app.audit = oldAudit })
		mu.Lock()
		stopGone = false
		mu.Unlock()

		declinedReply := postAppWrite(t, web, cardA, "kite_stop_container", "decline-mysql-audit", stopArgs)
		mcpCheck.Equal(t, "needs_confirmation", declinedReply.Status, declinedReply.Code)
		mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, declinedReply.CallID, "approval.decline"))
		_, got := appGetCall(t, web, cardA, declinedReply.CallID)
		mcpCheck.Equal(t, wire.AppErrCallRejected, got.Code)

		entries, err := mysqlAudit.QueryChecked(AuditQuery{Kind: AuditActionGrant, Target: declinedReply.CallID, Limit: 10})
		mcpCheck.NoError(t, err)
		found := false
		for _, entry := range entries {
			if entry.Result == "declined" && strings.Contains(entry.Detail, "kind=app_action") {
				found = true
			}
		}
		mcpCheck.True(t, found, "declined approval audit missing: %+v", entries)
		var long int
		mcpCheck.NoError(t, pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_log WHERE CHAR_LENGTH(result) > 16`).Scan(&long))
		mcpCheck.Equal(t, 0, long)
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "审计落库失败") || strings.Contains(entry.Message, "Data too long") || strings.Contains(entry.Message, "1406") {
				t.Fatalf("audit write failed: %+v", entry)
			}
		}
		verified, broke, err := mysqlAudit.VerifyChain()
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, verified && broke == 0)
	})
}

func appToolResultPayload(t *testing.T, reply wire.AppCallReply, out any) {
	t.Helper()
	var envelope struct {
		Content           []struct{ Type, Text string } `json:"content"`
		StructuredContent json.RawMessage               `json:"structuredContent"`
	}
	mcpCheck.NoError(t, json.Unmarshal(reply.Result, &envelope))
	mcpCheck.True(t, len(envelope.Content) == 1 && envelope.Content[0].Type == "text", string(reply.Result))
	mcpCheck.True(t, len(envelope.StructuredContent) > 0, string(reply.Result))
	var textBody, structuredBody any
	mcpCheck.NoError(t, json.Unmarshal([]byte(envelope.Content[0].Text), &textBody))
	mcpCheck.NoError(t, json.Unmarshal(envelope.StructuredContent, &structuredBody))
	mcpCheck.Equal(t, textBody, structuredBody)
	raw, err := json.Marshal(structuredBody)
	mcpCheck.NoError(t, err)
	mcpCheck.NoError(t, json.Unmarshal(raw, out))
}

func appReplyCardID(t *testing.T, reply wire.AppCallReply) string {
	t.Helper()
	var body struct {
		DecisionID string `json:"decisionId"`
		CallID     string `json:"callId"`
	}
	var envelope struct {
		Content           []struct{ Type, Text string } `json:"content"`
		StructuredContent json.RawMessage               `json:"structuredContent"`
	}
	mcpCheck.NoError(t, json.Unmarshal(reply.Result, &envelope))
	switch {
	case len(envelope.StructuredContent) > 0:
		mcpCheck.NoError(t, json.Unmarshal(envelope.StructuredContent, &body))
	case len(envelope.Content) > 0 && envelope.Content[0].Type == "text":
		mcpCheck.NoError(t, json.Unmarshal([]byte(envelope.Content[0].Text), &body))
	default:
		mcpCheck.NoError(t, json.Unmarshal(reply.Result, &body))
	}
	if body.DecisionID != "" {
		return body.DecisionID
	}
	return body.CallID
}
