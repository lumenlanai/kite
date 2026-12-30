package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func bridgeToken(t *testing.T, prefix string) string {
	t.Helper()
	return fmt.Sprintf("b5%s%s", prefix, strconv.FormatInt(time.Now().UnixNano(), 36))
}

func startActionDaemon(t *testing.T, app *App, daemon *wsConn, machine, agent string) *atomic.Int32 {
	t.Helper()
	var count atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-daemon.send:
				if msg.json.Type != wire.TypeSessionStart {
					continue
				}
				var start wire.SessionStart
				if msg.json.Decode(&start) != nil {
					continue
				}
				count.Add(1)
				started, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{
					SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID, MachineID: machine,
					Agent: agent, Vendor: "claude-code", StartedBy: start.StartedBy, Workspace: start.Workspace, TUI: true, AwaitReady: true,
				})
				app.handleDaemonFrame(machine, started)
				ready, _ := wire.NewFrame(wire.TypeSessionReady, wire.SessionReady{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID})
				app.handleDaemonFrame(machine, ready)
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return &count
}

func bridgeActionDoc(t *testing.T, app *App, actor, actionID, path, body string) {
	t.Helper()
	if _, _, err := app.putActionDoc(t.Context(), actor, dossierActor{Kind: dossierActorUser, ID: actor}, actionID, path, docKindOf(path), []byte(body), nil, nil); err != nil {
		t.Fatalf("put %s: %v", path, err)
	}
}

func bridgeFactsOf(ap actionApproval, code string) []ext.DecisionApprovalFact {
	out := []ext.DecisionApprovalFact{}
	for _, f := range ap.Payload.Facts {
		if f.Code == code {
			out = append(out, f)
		}
	}
	return out
}

func TestActionManageBridge(t *testing.T) {
	app, router, _ := setupMCP(t)
	ctx := t.Context()
	token := bridgeToken(t, "m")
	actor := "user-" + token
	web := relaytestHTTP(router, token)
	machine := "m" + token
	daemon := seedOwnedMachine(app, actor, machine, "")
	daemon.initialDeliveryCap = true
	starts := startActionDaemon(t, app, daemon, machine, "claude")
	appID := installWriteTestApp(t, app, router, token, "b5manage", "official", "action_manage")
	chooseWritePermission(t, router, token, appID, gin.H{"action_manage": "allow"})

	created := appInsightDone[map[string]any](t, postAppWrite(t, web, appID, sessiontools.CreateActionDraft, "create", gin.H{
		"codename": "桥接行动", "brief": "测试行动", "goal": "# 目标\n完成",
		"launch": gin.H{"machineId": machine, "workspace": "~/work", "agent": "claude"},
	}), "create draft")
	actionID, _ := created["action"].(map[string]any)["id"].(string)
	if actionID == "" {
		t.Fatalf("draft id missing: %+v", created)
	}
	load := func(id string) AgentTask {
		t.Helper()
		task, err := app.loadCodenameTask(ctx, actor, id)
		mcpCheck.NoError(t, err)
		return task
	}

	// Read tier.
	found := appInsightDone[struct {
		Actions []actionHeadView `json:"actions"`
	}](t, postAppWrite(t, web, appID, sessiontools.FindAction, "", gin.H{"query": "桥接行动"}), "find action")
	if len(found.Actions) != 1 || found.Actions[0].ID != actionID {
		t.Fatalf("find action: %+v", found)
	}
	// Authorization and host-only tools are never bridged.
	for i, name := range []string{
		sessiontools.GrantActionDispatch, sessiontools.RevokeActionGrant, sessiontools.DispatchLane,
		sessiontools.DecideSubmission, sessiontools.UpdateActionCriteriaStatus, sessiontools.HandoffTask, sessiontools.GetActionResumePack,
	} {
		reply := postAppWrite(t, web, appID, name, "deny-"+strconv.Itoa(i), gin.H{"actionId": actionID})
		if reply.Status != "failed" || reply.Code != wire.AppErrToolUndeclared {
			t.Fatalf("%s: %+v", name, reply)
		}
	}
	// A direct update with a key writes; replaying that key with changed content finds no card and conflicts.
	task := load(actionID)
	updateArgs := gin.H{"actionId": actionID, "expectedRevision": task.DossierRev, "ops": []any{gin.H{"op": "set_brief", "text": "应用改的简介"}}}
	upd := postAppWrite(t, web, appID, sessiontools.UpdateActionDossier, "upd-key", updateArgs)
	if upd.Status != "done" {
		t.Fatalf("direct dossier update: %+v", upd)
	}
	if got := load(actionID); got.Brief != "应用改的简介" {
		t.Fatalf("brief = %q", got.Brief)
	}
	afterFirst := load(actionID)
	replay := postAppWrite(t, web, appID, sessiontools.UpdateActionDossier, "upd-key", gin.H{
		"actionId": actionID, "expectedRevision": task.DossierRev, "ops": []any{gin.H{"op": "set_brief", "text": "应用改的另一简介"}},
	})
	if replay.Status != "failed" || replay.Code != "conflict" || load(actionID).DossierRev != afterFirst.DossierRev || load(actionID).Brief != "应用改的简介" {
		t.Fatalf("direct write replay must conflict without writing: %+v", replay)
	}
	// confirmationToken is rejected before anything is written.
	task = load(actionID)
	badToken := postAppWrite(t, web, appID, sessiontools.UpdateActionDossier, "token-key", gin.H{
		"actionId": actionID, "expectedRevision": task.DossierRev, "confirmationToken": "old-ticket",
		"ops": []any{gin.H{"op": "set_brief", "text": "不该写进去"}},
	})
	if badToken.Status != "failed" || badToken.Code != "confirmation_moved" {
		t.Fatalf("confirmation token: %+v", badToken)
	}
	if got := load(actionID); got.Brief != "应用改的简介" {
		t.Fatalf("token write changed brief: %q", got.Brief)
	}
	// Another owner's action is reported as not found.
	foreign, err := app.createActionDraft(ctx, "user-other-"+token, userActor, createDraftInput{Codename: "别人行动", Goal: "# 目标\n别人"})
	mcpCheck.NoError(t, err)
	foreignReply := postAppWrite(t, web, appID, sessiontools.UpdateActionDossier, "foreign-key", gin.H{
		"actionId": foreign.ID, "expectedRevision": foreign.DossierRev, "ops": []any{gin.H{"op": "set_brief", "text": "x"}},
	})
	if foreignReply.Status != "failed" || foreignReply.Code != "action_not_found" {
		t.Fatalf("foreign action: %+v", foreignReply)
	}

	// Finalizing makes the tool's own card with file facts; the agent path still gets a ticket.
	bridgeActionDoc(t, app, actor, actionID, "任务单/A.md", "# A\n")
	task = load(actionID)
	finArgs := gin.H{"actionId": actionID, "expectedRevision": task.DossierRev, "ops": []any{gin.H{"op": "finalize", "paths": []string{"任务单/A.md"}}}}
	fin := postAppWrite(t, web, appID, sessiontools.UpdateActionDossier, "fin-key", finArgs)
	if fin.Status != "needs_confirmation" || !strings.HasPrefix(fin.CallID, approvalIDPrefix) {
		t.Fatalf("finalize card: %+v", fin)
	}
	again := postAppWrite(t, web, appID, sessiontools.UpdateActionDossier, "fin-key", finArgs)
	if again.Status != "needs_confirmation" || again.CallID != fin.CallID {
		t.Fatalf("same key must replay the same card: %+v vs %+v", again, fin)
	}
	reused := postAppWrite(t, web, appID, sessiontools.UpdateActionDossier, "fin-key", gin.H{
		"actionId": actionID, "expectedRevision": task.DossierRev, "ops": []any{gin.H{"op": "finalize", "paths": []string{"任务单/A.md"}}, gin.H{"op": "set_brief", "text": "另一组参数"}},
	})
	if reused.Status != "failed" || reused.Code != "idempotency_key_reused" {
		t.Fatalf("same key with different args: %+v", reused)
	}
	reconcileStatus := func(callID string) string {
		t.Helper()
		d, ok, err := app.decisions.GetDecision(ctx, actor, callID)
		mcpCheck.NoError(t, err)
		if !ok {
			t.Fatalf("decision missing: %s", callID)
		}
		ap, ok := app.approvalOf(callID)
		if !ok {
			t.Fatalf("approval missing: %s", callID)
		}
		out, handled := app.reconcileDossierChangeApproval(ctx, d, ap)
		if !handled {
			t.Fatalf("reconcile not handled: %s", callID)
		}
		return out.Status
	}
	if status := reconcileStatus(fin.CallID); status != "unknown" {
		t.Fatalf("finalize reconcile before execution = %s", status)
	}
	finAP := appCardFaceOfVariant(t, app, fin.CallID)
	if finAP.Kind != approvalDossierChange || finAP.Payload.Variant != "finalize" || finAP.Payload.App == nil || finAP.Payload.App.InstallID != appID {
		t.Fatalf("finalize card face: %+v", finAP)
	}
	locks := bridgeFactsOf(finAP, "locksFiles")
	if len(locks) != 1 || locks[0].Tone != "warn" || locks[0].Params["n"] != "1" {
		t.Fatalf("locksFiles facts: %+v", finAP.Payload.Facts)
	}
	files := bridgeFactsOf(finAP, approvalFactFileList)
	if len(files) != 1 || !strings.Contains(files[0].Params["paths"], "任务单/A.md") {
		t.Fatalf("fileList facts: %+v", finAP.Payload.Facts)
	}
	if doc, _, err := app.dossier.GetDoc(ctx, actor, actionID, "任务单/A.md", 0); err != nil || doc.FinalizedAt != nil {
		t.Fatalf("finalized before approval: %+v %v", doc.FinalizedAt, err)
	}
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, fin.CallID, "approval.approve"))
	if doc, _, err := app.dossier.GetDoc(ctx, actor, actionID, "任务单/A.md", 0); err != nil || doc.FinalizedAt == nil {
		t.Fatalf("not finalized after approval: %+v %v", doc.FinalizedAt, err)
	}
	if _, done := appGetCall(t, web, appID, fin.CallID); done.Status != "done" {
		t.Fatalf("finalize getAppCall: %+v", done)
	}
	if status := reconcileStatus(fin.CallID); status != "applied" {
		t.Fatalf("finalize reconcile after execution = %s", status)
	}
	// Finalizing the goal, then changing it only, is the doc variant with overwritesFinal.
	task = load(actionID)
	goalFin := postAppWrite(t, web, appID, sessiontools.UpdateActionDossier, "goal-fin", gin.H{
		"actionId": actionID, "expectedRevision": task.DossierRev, "ops": []any{gin.H{"op": "finalize", "paths": []string{"目标.md"}}},
	})
	if goalFin.Status != "needs_confirmation" {
		t.Fatalf("goal finalize card: %+v", goalFin)
	}
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, goalFin.CallID, "approval.approve"))
	task = load(actionID)
	overwrite := postAppWrite(t, web, appID, sessiontools.UpdateActionDossier, "goal-edit", gin.H{
		"actionId": actionID, "expectedRevision": task.DossierRev,
		"ops": []any{gin.H{"op": "set_goal", "text": "# 目标\n应用改的目标"}, gin.H{"op": "finalize", "paths": []string{"任务单/A.md"}}},
	})
	if overwrite.Status != "needs_confirmation" {
		t.Fatalf("overwrite final goal: %+v", overwrite)
	}
	overAP := appCardFaceOfVariant(t, app, overwrite.CallID)
	if overAP.Payload.Variant != "doc" || len(bridgeFactsOf(overAP, "overwritesFinal")) != 1 || bridgeFactsOf(overAP, "overwritesFinal")[0].Params["path"] != "目标.md" || len(bridgeFactsOf(overAP, "locksFiles")) != 0 {
		t.Fatalf("overwrite final card face: %+v", overAP)
	}
	if status := reconcileStatus(overwrite.CallID); status != "unknown" {
		t.Fatalf("mixed update reconcile before execution = %s", status)
	}
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, overwrite.CallID, "approval.approve"))
	if doc, _, err := app.dossier.GetDoc(ctx, actor, actionID, "目标.md", 0); err != nil || !strings.Contains(string(doc.Content), "应用改的目标") {
		t.Fatalf("goal not overwritten: %s %v", doc.Content, err)
	}
	if status := reconcileStatus(overwrite.CallID); status != "applied" {
		t.Fatalf("mixed update reconcile after execution = %s", status)
	}
	// The same finalize through an agent credential still returns a confirmation token.
	bridgeActionDoc(t, app, actor, actionID, "任务单/Agent.md", "# Agent\n")
	task = load(actionID)
	agentRaw, err := json.Marshal(gin.H{"actionId": actionID, "expectedRevision": task.DossierRev, "ops": []any{gin.H{"op": "finalize", "paths": []string{"任务单/Agent.md"}}}})
	mcpCheck.NoError(t, err)
	agentOut, err := app.agentToolCall(ctx, agentCredential{ID: "agent-" + token, Owner: actor, Scopes: agentScopes}, sessiontools.UpdateActionDossier, agentRaw)
	mcpCheck.NoError(t, err)
	if m := agentOut.(map[string]any); m["status"] != "confirmation_required" || m["confirmationToken"] == "" {
		t.Fatalf("agent update did not get a ticket: %+v", m)
	}
	// A third-party own_card tool that needs no own card stops before writing; the bridge sends an app card.
	thirdID := installWriteTestApp(t, app, router, token, "b5third", "third_party", "action_manage")
	chooseWritePermission(t, router, token, thirdID, gin.H{"action_manage": "allow"})
	task = load(actionID)
	tp := postAppWrite(t, web, thirdID, sessiontools.UpdateActionDossier, "tp-upd", gin.H{
		"actionId": actionID, "expectedRevision": task.DossierRev, "ops": []any{gin.H{"op": "set_brief", "text": "第三方改的"}},
	})
	if tp.Status != "needs_confirmation" || !strings.HasPrefix(tp.CallID, approvalIDPrefix) {
		t.Fatalf("third-party update: %+v", tp)
	}
	if got := load(actionID); got.Brief == "第三方改的" {
		t.Fatal("third-party direct write ran before approval")
	}
	tpAP := appCardFaceOfVariant(t, app, tp.CallID)
	if tpAP.Kind != approvalAppAction || tpAP.Payload.Variant != appActionActionUpdate || tpAP.Payload.App == nil || !tpAP.Payload.App.ThirdParty {
		t.Fatalf("third-party card face: %+v", tpAP)
	}
	if changes := bridgeFactsOf(tpAP, "actionChanges"); len(changes) != 1 || !strings.Contains(changes[0].Params["items"], "set_brief") {
		t.Fatalf("third-party actionChanges facts: %+v", tpAP.Payload.Facts)
	}
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, tp.CallID, "approval.approve"))
	if got := load(actionID); got.Brief != "第三方改的" {
		t.Fatalf("third-party brief = %q", got.Brief)
	}
	if _, done := appGetCall(t, web, thirdID, tp.CallID); done.Status != "done" {
		t.Fatalf("third-party getAppCall: %+v", done)
	}
	// Third-party lowering concurrency on a plain action and tightening defaults ask first.
	plainConc := newTaskID()
	nowConc := time.Now().UTC()
	mcpCheck.NoError(t, app.tasks.CreateTask(ctx, AgentTask{ID: plainConc, Owner: actor, Title: "普通行动调低并发", State: actionStateActive, CreatedAt: nowConc, UpdatedAt: nowConc}))
	oldLimit, _, err := app.actionGrants.limitOf(ctx, plainConc)
	mcpCheck.NoError(t, err)
	newLimit := oldLimit - 1
	conc := postAppWrite(t, web, thirdID, sessiontools.SetActionConcurrency, "tp-conc", gin.H{"actionId": plainConc, "maxConcurrent": newLimit})
	if conc.Status != "needs_confirmation" || !strings.HasPrefix(conc.CallID, approvalIDPrefix) {
		t.Fatalf("third-party concurrency card: %+v", conc)
	}
	if got, _, err := app.actionGrants.limitOf(ctx, plainConc); err != nil || got != oldLimit {
		t.Fatalf("concurrency changed before approval: %d %v", got, err)
	}
	concAP := appCardFaceOfVariant(t, app, conc.CallID)
	if concAP.Kind != approvalAppAction || concAP.Payload.Variant != appActionActionLimits || concAP.Payload.App == nil || !concAP.Payload.App.ThirdParty || !strings.Contains(concAP.Payload.Subject, "普通行动调低并发") {
		t.Fatalf("third-party concurrency face: %+v", concAP)
	}
	if lc := bridgeFactsOf(concAP, "limitChange"); len(lc) != 1 || lc[0].Params["from"] != strconv.Itoa(oldLimit) || lc[0].Params["to"] != strconv.Itoa(newLimit) {
		t.Fatalf("concurrency facts: %+v", concAP.Payload.Facts)
	}
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, conc.CallID, "approval.approve"))
	if got, _, err := app.actionGrants.limitOf(ctx, plainConc); err != nil || got != newLimit {
		t.Fatalf("concurrency after approval: %d %v", got, err)
	}
	if _, done := appGetCall(t, web, thirdID, conc.CallID); done.Status != "done" {
		t.Fatalf("concurrency getAppCall: %+v", done)
	}
	curDefaults, err := app.actionGrants.getDefaults(ctx, actor)
	mcpCheck.NoError(t, err)
	tightened := curDefaults.MaxConcurrent - 1
	defs := postAppWrite(t, web, thirdID, sessiontools.SetActionDefaults, "tp-defs", gin.H{"expectedRevision": curDefaults.Revision, "maxConcurrent": tightened})
	if defs.Status != "needs_confirmation" || !strings.HasPrefix(defs.CallID, approvalIDPrefix) {
		t.Fatalf("third-party defaults card: %+v", defs)
	}
	defsAP := appCardFaceOfVariant(t, app, defs.CallID)
	if defsAP.Kind != approvalAppAction || defsAP.Payload.Variant != appActionActionLimits || defsAP.Payload.App == nil || !defsAP.Payload.App.ThirdParty {
		t.Fatalf("third-party defaults face: %+v", defsAP)
	}
	if dm := bridgeFactsOf(defsAP, "defaultMax"); len(dm) != 1 || dm[0].Params["from"] != strconv.Itoa(curDefaults.MaxConcurrent) || dm[0].Params["to"] != strconv.Itoa(tightened) {
		t.Fatalf("defaults facts: %+v", defsAP.Payload.Facts)
	}
	if got, err := app.actionGrants.getDefaults(ctx, actor); err != nil || got.MaxConcurrent != curDefaults.MaxConcurrent {
		t.Fatalf("defaults changed before approval: %d %v", got.MaxConcurrent, err)
	}
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, defs.CallID, "approval.approve"))
	if got, err := app.actionGrants.getDefaults(ctx, actor); err != nil || got.MaxConcurrent != tightened {
		t.Fatalf("defaults after approval: %d %v", got.MaxConcurrent, err)
	}
	if _, done := appGetCall(t, web, thirdID, defs.CallID); done.Status != "done" {
		t.Fatalf("defaults getAppCall: %+v", done)
	}

	// Launch and resume each dispatch once after approval and report done from getAppCall.
	launch := postAppWrite(t, web, appID, sessiontools.LaunchAction, "launch-1", gin.H{"actionId": actionID})
	if launch.Status != "needs_confirmation" || !strings.HasPrefix(launch.CallID, approvalIDPrefix) {
		t.Fatalf("launch card: %+v", launch)
	}
	if starts.Load() != 0 {
		t.Fatal("launch started before approval")
	}
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, launch.CallID, "approval.approve"))
	launchAP := appCardFaceOfVariant(t, app, launch.CallID)
	if launchAP.Outcome == nil || launchAP.Outcome.Status != "started" || starts.Load() != 1 {
		t.Fatalf("launch outcome=%+v starts=%d", launchAP.Outcome, starts.Load())
	}
	if _, done := appGetCall(t, web, appID, launch.CallID); done.Status != "done" {
		t.Fatalf("launch getAppCall: %+v", done)
	}
	active := load(actionID)
	if active.State != actionStateActive || active.MainSessionID == "" {
		t.Fatalf("launched task: %+v", active)
	}
	unhosted, err := app.createActionDraft(ctx, actor, userActor, createDraftInput{Codename: "桥接续接", Goal: "# 目标\n续接"})
	mcpCheck.NoError(t, err)
	empty := ""
	transitioned, changed, err := app.tasks.TransitionTask(ctx, actor, unhosted.ID, TaskTransition{From: []string{actionStateDraft}, To: actionStateUnhosted, NextMain: &empty, At: time.Now().UTC()})
	mcpCheck.NoError(t, err)
	if !changed {
		t.Fatal("failed to make unhosted fixture")
	}
	app.cacheTask(transitioned)
	resume := postAppWrite(t, web, appID, sessiontools.ResumeAction, "resume-1", gin.H{
		"actionId": unhosted.ID, "machineId": machine, "workspace": "~/work", "agent": "claude", "askPrevious": false,
	})
	if resume.Status != "needs_confirmation" || !strings.HasPrefix(resume.CallID, approvalIDPrefix) {
		t.Fatalf("resume card: %+v", resume)
	}
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, resume.CallID, "approval.approve"))
	resumeAP := appCardFaceOfVariant(t, app, resume.CallID)
	if resumeAP.Outcome == nil || resumeAP.Outcome.Status != "started" || starts.Load() != 2 {
		t.Fatalf("resume outcome=%+v starts=%d", resumeAP.Outcome, starts.Load())
	}
	if _, done := appGetCall(t, web, appID, resume.CallID); done.Status != "done" {
		t.Fatalf("resume getAppCall: %+v", done)
	}

	// The application may rename and end the owner's actions; an external OAuth app may not.
	userAction, err := app.createActionDraft(ctx, actor, userActor, createDraftInput{Codename: "用户改名", Goal: "# 目标\n改名"})
	mcpCheck.NoError(t, err)
	rename := postAppWrite(t, web, appID, sessiontools.RenameAction, "rename-1", gin.H{"actionId": userAction.ID, "name": "应用改名"})
	if rename.Status != "done" {
		t.Fatalf("rename: %+v", rename)
	}
	if got := load(userAction.ID); got.Codename != "应用改名" {
		t.Fatalf("renamed codename = %q", got.Codename)
	}
	oauth := agentCredential{ID: "oauth-" + token, Owner: actor, ClientID: "client-" + token, Scopes: agentScopes}
	oauthRenameRaw, _ := json.Marshal(gin.H{"actionId": userAction.ID, "name": "外部改名"})
	if _, err := app.agentToolCall(ctx, oauth, sessiontools.RenameAction, oauthRenameRaw); err == nil {
		t.Fatal("external OAuth app renamed an action")
	}
	if got := load(userAction.ID); got.Codename != "应用改名" {
		t.Fatalf("external rename changed codename: %q", got.Codename)
	}
	plainID := newTaskID()
	now := time.Now().UTC()
	mcpCheck.NoError(t, app.tasks.CreateTask(ctx, AgentTask{ID: plainID, Owner: actor, Title: "本人非应用建的行动", State: actionStateActive, CreatedAt: now, UpdatedAt: now}))
	end := postAppWrite(t, web, appID, sessiontools.EndAction, "end-1", gin.H{"actionId": plainID})
	if end.Status != "needs_confirmation" || !strings.HasPrefix(end.CallID, approvalIDPrefix) {
		t.Fatalf("end card: %+v", end)
	}
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, end.CallID, "approval.approve"))
	if t2, found, err := app.tasks.GetTask(ctx, plainID); err != nil || !found || t2.EndedAt == nil {
		t.Fatalf("action not ended: %+v %v %v", t2.EndedAt, found, err)
	}
	if _, done := appGetCall(t, web, appID, end.CallID); done.Status != "done" {
		t.Fatalf("end getAppCall: %+v", done)
	}
	plain2 := newTaskID()
	mcpCheck.NoError(t, app.tasks.CreateTask(ctx, AgentTask{ID: plain2, Owner: actor, Title: "外部应用不能结束", State: actionStateActive, CreatedAt: now, UpdatedAt: now}))
	oauthEndRaw, _ := json.Marshal(gin.H{"actionId": plain2})
	if _, err := app.agentToolCall(ctx, oauth, sessiontools.EndAction, oauthEndRaw); err == nil {
		t.Fatal("external OAuth app ended an action")
	}
	if t2, found, err := app.tasks.GetTask(ctx, plain2); err != nil || !found || t2.EndedAt != nil {
		t.Fatalf("external end changed task: %+v %v %v", t2.EndedAt, found, err)
	}

	// The three own_ask tools return a decisionId and no application card.
	crit, err := app.dossier.ApplyCriteria(ctx, CriteriaApply{Owner: actor, TaskID: actionID, Ops: []CriteriaOp{{Op: criteriaOpAdd, Title: ptrStr("应用申请放弃的条件")}}, ByKind: dossierActorUser, Now: time.Now().UTC()})
	mcpCheck.NoError(t, err)
	critID := crit.Changes[0].After.ID
	propose := postAppWrite(t, web, appID, sessiontools.ProposeActionCriteriaChange, "ask-prop", gin.H{
		"actionId": actionID, "changes": []any{gin.H{"op": "add", "title": "新条件"}}, "reason": "应用申请加一条",
	})
	proposeDone := appInsightDone[map[string]any](t, propose, "propose")
	propID, _ := proposeDone["decisionId"].(string)
	if propID == "" {
		t.Fatalf("propose decisionId missing: %+v", proposeDone)
	}
	if _, isCard := app.approvalOf(propID); isCard {
		t.Fatal("propose created an application card")
	}
	force := postAppWrite(t, web, appID, sessiontools.RequestActionForceEnd, "ask-force", gin.H{"actionId": actionID})
	forceDone := appInsightDone[map[string]any](t, force, "force end")
	forceID, _ := forceDone["decisionId"].(string)
	if forceID == "" {
		t.Fatalf("force end decisionId missing: %+v", forceDone)
	}
	if _, isCard := app.approvalOf(forceID); isCard {
		t.Fatal("force end created an application card")
	}
	drop := postAppWrite(t, web, appID, sessiontools.RequestActionCriterionDrop, "ask-drop", gin.H{"actionId": actionID, "criterionId": critID, "reason": "不需要了"})
	dropDone := appInsightDone[map[string]any](t, drop, "criterion drop")
	dropID, _ := dropDone["decisionId"].(string)
	if dropID == "" {
		t.Fatalf("criterion drop decisionId missing: %+v", dropDone)
	}
	if _, isCard := app.approvalOf(dropID); isCard {
		t.Fatal("criterion drop created an application card")
	}
	dropCard, foundCard, err := app.decisions.GetDecision(ctx, actor, dropID)
	mcpCheck.NoError(t, err)
	if !foundCard || !strings.Contains(dropCard.Context, "你在“") || !strings.Contains(dropCard.Context, "里写的理由：") || strings.Contains(dropCard.Context, "主持的理由：") {
		t.Fatalf("criterion drop context: %q", dropCard.Context)
	}
	// English reason prefix uses a trailing space and falls back to "an app" for an unnamed app.
	en := "en"
	mcpCheck.NoError(t, app.uiPrefs.put(ctx, actor, 0, uiPrefs{Locale: &en, Revision: 1, UpdatedAt: time.Now().UTC()}))
	enCriteria, err := app.dossier.ApplyCriteria(ctx, CriteriaApply{Owner: actor, TaskID: actionID, Ops: []CriteriaOp{
		{Op: criteriaOpAdd, Title: ptrStr("English titled")}, {Op: criteriaOpAdd, Title: ptrStr("English unnamed")},
	}, ByKind: dossierActorUser, Now: time.Now().UTC()})
	mcpCheck.NoError(t, err)
	englishReason := func(criterionID, title, reason string) string {
		t.Helper()
		cred := agentCredential{ID: "app-en-" + token, Owner: actor, Scopes: agentScopes, App: &ext.AppBridge{InstallID: "inst-en", Permission: "action_manage", Title: title}}
		raw, err := json.Marshal(gin.H{"actionId": actionID, "criterionId": criterionID, "reason": reason})
		mcpCheck.NoError(t, err)
		out, err := app.requestActionCriterionDrop(ctx, cred, raw)
		mcpCheck.NoError(t, err)
		id, _ := out.(map[string]any)["decisionId"].(string)
		if id == "" {
			t.Fatalf("english drop decision missing: %+v", out)
		}
		d, found, err := app.decisions.GetDecision(ctx, actor, id)
		mcpCheck.NoError(t, err)
		if !found {
			t.Fatal("english drop decision not found")
		}
		return d.Context
	}
	if got := englishReason(enCriteria.Changes[0].After.ID, "Actions", "not needed"); !strings.HasPrefix(got, "Your reason, written in Actions: not needed") {
		t.Fatalf("english titled reason: %q", got)
	}
	if got := englishReason(enCriteria.Changes[1].After.ID, "", "why not"); !strings.HasPrefix(got, "Your reason, written in an app: why not") {
		t.Fatalf("english unnamed reason: %q", got)
	}
}

func TestActionFilesManageBridge(t *testing.T) {
	app, router, _ := setupMCP(t)
	ctx := t.Context()
	token := bridgeToken(t, "f")
	actor := "user-" + token
	web := relaytestHTTP(router, token)
	pg := &MySQLStore{db: app.sqlDB(), log: zap.NewNop()}
	app.tasks, app.dossier = NewMysqlAgentTaskStore(pg), NewMysqlActionDossierStore(pg)
	appID := installWriteTestApp(t, app, router, token, "b5files", "official", "action_files_manage")
	chooseWritePermission(t, router, token, appID, gin.H{"action_files_manage": "allow"})
	head, err := app.createActionDraft(ctx, actor, userActor, createDraftInput{Codename: "文件桥接", Goal: "# 目标\n文件"})
	mcpCheck.NoError(t, err)
	id := head.ID
	mcpCheck.NoError(t, app.storage.backfillStorageTaskRefs(ctx, actor, id))

	// localPath and machineId are refused for the application bridge.
	for i, field := range []struct {
		name string
		args gin.H
	}{{"localPath", gin.H{"actionId": id, "path": "任务单/Bad.md", "content": "x", "localPath": "/tmp/secret"}}, {"machineId", gin.H{"actionId": id, "path": "任务单/Bad2.md", "content": "x", "machineId": "m1"}}, {"uploadId", gin.H{"actionId": id, "path": "任务单/Bad3.md", "content": "x", "uploadId": "up-1"}}} {
		reply := postAppWrite(t, web, appID, sessiontools.PutActionDoc, "bad-"+strconv.Itoa(i), field.args)
		if reply.Status != "failed" || reply.Code != "invalid_arguments" {
			t.Fatalf("%s accepted: %+v", field.name, reply)
		}
	}
	if _, found, err := app.dossier.GetDoc(ctx, actor, id, "任务单/Bad.md", 0); err != nil || found {
		t.Fatalf("rejected write left a doc: %v %v", found, err)
	}

	// Write a doc, then overwrite a finalized one: the card shows the path and writes only after approval.
	if reply := postAppWrite(t, web, appID, sessiontools.PutActionDoc, "put-b", gin.H{"actionId": id, "path": "任务单/B.md", "content": "# B v1\n"}); reply.Status != "done" {
		t.Fatalf("put B: %+v", reply)
	}
	if reply := postAppWrite(t, web, appID, sessiontools.PutActionDoc, "put-c", gin.H{"actionId": id, "path": "任务单/C.md", "content": "# C\n"}); reply.Status != "done" {
		t.Fatalf("put C: %+v", reply)
	}
	_, err = app.sqlDB().ExecContext(ctx, `UPDATE agent_task_docs SET finalized_at=UTC_TIMESTAMP(6) WHERE owner=? AND task_id=? AND path=? AND version=1 AND state='active'`, actor, id, "任务单/B.md")
	mcpCheck.NoError(t, err)
	over := postAppWrite(t, web, appID, sessiontools.PutActionDoc, "overwrite-b", gin.H{"actionId": id, "path": "任务单/B.md", "content": "# B v2\n"})
	if over.Status != "needs_confirmation" || !strings.HasPrefix(over.CallID, approvalIDPrefix) {
		t.Fatalf("overwrite final doc: %+v", over)
	}
	overAP := appCardFaceOfVariant(t, app, over.CallID)
	if overAP.Kind != approvalDossierChange || overAP.Payload.Variant != "doc" {
		t.Fatalf("overwrite card kind: %+v", overAP)
	}
	overwrites := bridgeFactsOf(overAP, "overwritesFinal")
	if len(overwrites) != 1 || overwrites[0].Params["path"] != "任务单/B.md" {
		t.Fatalf("overwritesFinal facts: %+v", overAP.Payload.Facts)
	}
	if doc, _, err := app.dossier.GetDoc(ctx, actor, id, "任务单/B.md", 0); err != nil || string(doc.Content) != "# B v1\n" {
		t.Fatalf("overwritten before approval: %q %v", doc.Content, err)
	}
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, over.CallID, "approval.approve"))
	if doc, _, err := app.dossier.GetDoc(ctx, actor, id, "任务单/B.md", 0); err != nil || string(doc.Content) != "# B v2\n" || doc.Version != 2 {
		t.Fatalf("overwrite after approval: %q v%d %v", doc.Content, doc.Version, err)
	}
	if _, done := appGetCall(t, web, appID, over.CallID); done.Status != "done" {
		t.Fatalf("overwrite getAppCall: %+v", done)
	}

	// Trash listing requires an owned actionId.
	if reply := postAppWrite(t, web, appID, "kite_list_storage_trash", "", gin.H{}); reply.Status != "failed" || reply.Code != "invalid_arguments" {
		t.Fatalf("trash without actionId: %+v", reply)
	}
	foreign, err := app.createActionDraft(ctx, "user-other-"+token, userActor, createDraftInput{Codename: "别人文件", Goal: "# 目标\n别人"})
	mcpCheck.NoError(t, err)
	if reply := postAppWrite(t, web, appID, "kite_list_storage_trash", "", gin.H{"actionId": foreign.ID}); reply.Status != "failed" || reply.Code != "action_not_found" {
		t.Fatalf("foreign trash: %+v", reply)
	}
	if reply := postAppWrite(t, web, appID, "kite_list_storage_trash", "", gin.H{"actionId": id}); reply.Status != "done" {
		t.Fatalf("own trash list: %+v", reply)
	}

	// Storage cleanup is limited to the owner's action files; bad selections create no ticket.
	ticketCount := func() int {
		t.Helper()
		var n int
		mcpCheck.NoError(t, app.sqlDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM storage_cleanup_tickets WHERE owner=?", actor).Scan(&n))
		return n
	}
	before := ticketCount()
	for i, tc := range []struct {
		name string
		args gin.H
		code string
	}{
		{"suggestion", gin.H{"suggestionId": "empty_trash"}, "invalid_arguments"},
		{"custom", gin.H{"items": []any{gin.H{"kind": "custom", "actionId": id, "path": "x"}}}, "invalid_arguments"},
		{"trash-kind", gin.H{"items": []any{gin.H{"kind": "trash", "actionId": id, "path": "任务单/B.md"}}}, "invalid_arguments"},
		{"empty-action", gin.H{"items": []any{gin.H{"kind": "action_file", "actionId": "", "path": "任务单/B.md"}}}, "invalid_arguments"},
		{"foreign-action", gin.H{"items": []any{gin.H{"kind": "action_file", "actionId": foreign.ID, "path": "报告/x.md"}}}, "action_not_found"},
	} {
		reply := postAppWrite(t, web, appID, "kite_preview_storage_cleanup", "pre-"+strconv.Itoa(i), tc.args)
		if reply.Status != "failed" || reply.Code != tc.code {
			t.Fatalf("%s: %+v", tc.name, reply)
		}
	}
	if got := ticketCount(); got != before {
		t.Fatalf("rejected previews created %d tickets", got-before)
	}
	if reply := postAppWrite(t, web, appID, "kite_restore_storage_items", "restore-custom", gin.H{"items": []any{gin.H{"kind": "custom", "actionId": id, "path": "x"}}}); reply.Status != "failed" || reply.Code != "invalid_arguments" {
		t.Fatalf("restore custom: %+v", reply)
	}
	if got := ticketCount(); got != before {
		t.Fatalf("rejected restore created tickets: %d", got-before)
	}
	preview := postAppWrite(t, web, appID, "kite_preview_storage_cleanup", "preview-ok", gin.H{
		"items": []any{gin.H{"kind": "action_file", "actionId": id, "path": "任务单/B.md"}}, "mode": "trash",
	})
	if preview.Status != "done" {
		t.Fatalf("valid preview: %+v", preview)
	}
	previewOut := appInsightDone[map[string]any](t, preview, "preview cleanup")
	ticketID, _ := previewOut["decisionId"].(string)
	if ticketID == "" {
		t.Fatalf("preview decisionId missing: %+v", previewOut)
	}
	cleanup := postAppWrite(t, web, appID, "kite_get_storage_cleanup", "", gin.H{"id": ticketID})
	if cleanup.Status != "done" {
		t.Fatalf("get own cleanup: %+v", cleanup)
	}
	// A ticket mixing "my files" content is hidden as not_found.
	mixedID := "sc_b5mix" + token
	itemsJSON := fmt.Sprintf(`[{"kind":"action_file","id":%q,"actionId":%q,"path":"任务单/B.md","version":1,"bytes":1,"state":"active","refs":[]},{"kind":"custom","id":"node-x","path":"/我的文件/x","version":1,"bytes":1,"state":"active","refs":[]}]`, id, id)
	_, err = app.sqlDB().ExecContext(ctx, `INSERT INTO storage_cleanup_tickets (id,owner,actor_kind,actor_id,mode,selections,items,items_hash,refs,external_refs_unknown,state,decision_id,expires_at,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 1 DAY),UTC_TIMESTAMP(6),UTC_TIMESTAMP(6))`,
		mixedID, actor, "credential", "agent", "trash", "[]", string(itemsJSON), "hash", "[]", false, "previewed", mixedID)
	mcpCheck.NoError(t, err)
	mixed := postAppWrite(t, web, appID, "kite_get_storage_cleanup", "", gin.H{"id": mixedID})
	if mixed.Status != "failed" || mixed.Code != "not_found" {
		t.Fatalf("mixed cleanup ticket: %+v", mixed)
	}
	emptyID := "sc_b5empty" + token
	_, err = app.sqlDB().ExecContext(ctx, `INSERT INTO storage_cleanup_tickets (id,owner,actor_kind,actor_id,mode,selections,items,items_hash,refs,external_refs_unknown,state,decision_id,expires_at,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 1 DAY),UTC_TIMESTAMP(6),UTC_TIMESTAMP(6))`,
		emptyID, actor, "credential", "agent", "trash", "[]", "[]", "hash", "[]", false, "previewed", emptyID)
	mcpCheck.NoError(t, err)
	if empty := postAppWrite(t, web, appID, "kite_get_storage_cleanup", "", gin.H{"id": emptyID}); empty.Status != "failed" || empty.Code != "not_found" {
		t.Fatalf("empty cleanup ticket: %+v", empty)
	}

	// A third-party put_doc that needs no own card gets an app card with the file list.
	thirdID := installWriteTestApp(t, app, router, token, "b5files3", "third_party", "action_files_manage")
	chooseWritePermission(t, router, token, thirdID, gin.H{"action_files_manage": "allow"})
	tpPut := postAppWrite(t, web, thirdID, sessiontools.PutActionDoc, "tp-put", gin.H{"actionId": id, "path": "任务单/D.md", "content": "# D\n"})
	if tpPut.Status != "needs_confirmation" || !strings.HasPrefix(tpPut.CallID, approvalIDPrefix) {
		t.Fatalf("third-party put: %+v", tpPut)
	}
	tpAP := appCardFaceOfVariant(t, app, tpPut.CallID)
	if tpAP.Kind != approvalAppAction || tpAP.Payload.Variant != appActionFilePut || tpAP.Payload.App == nil || !tpAP.Payload.App.ThirdParty {
		t.Fatalf("third-party put card: %+v", tpAP)
	}
	if files := bridgeFactsOf(tpAP, approvalFactFileList); len(files) != 1 || files[0].Params["paths"] != "任务单/D.md" {
		t.Fatalf("third-party put facts: %+v", tpAP.Payload.Facts)
	}
	if _, found, err := app.dossier.GetDoc(ctx, actor, id, "任务单/D.md", 0); err != nil || found {
		t.Fatalf("third-party put wrote before approval: %v %v", found, err)
	}
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, tpPut.CallID, "approval.approve"))
	if _, found, err := app.dossier.GetDoc(ctx, actor, id, "任务单/D.md", 0); err != nil || !found {
		t.Fatalf("third-party put after approval: %v %v", found, err)
	}
}

func TestListActionDocVersions(t *testing.T) {
	app, router, _ := setupMCP(t)
	ctx := t.Context()
	token := bridgeToken(t, "v")
	actor := "user-" + token
	web := relaytestHTTP(router, token)
	head, err := app.createActionDraft(ctx, actor, userActor, createDraftInput{Codename: "版本历史", Goal: "# 目标\n版本"})
	mcpCheck.NoError(t, err)
	id := head.ID
	const path = "报告/版本.md"
	const writer = "secret-writer-id"
	base := time.Now().UTC().Add(-time.Hour)
	for i := 1; i <= 5; i++ {
		_, err := app.dossier.PutDoc(ctx, ActionDocPut{Owner: actor, TaskID: id, Path: path, Kind: docKindReport,
			Content: []byte(fmt.Sprintf("v%d%s", i, strings.Repeat("x", i))), WriterKind: dossierActorSession, WriterID: writer, Now: base.Add(time.Duration(i) * time.Minute)})
		mcpCheck.NoError(t, err)
	}
	agent := agentCredential{ID: "ver-" + token, Owner: actor, Scopes: agentScopes}
	call := func(args map[string]any) (actionDocVersionsPage, string) {
		t.Helper()
		raw, err := json.Marshal(args)
		mcpCheck.NoError(t, err)
		out, err := app.agentToolCall(ctx, agent, sessiontools.ListActionDocVersions, raw)
		if err != nil {
			return actionDocVersionsPage{}, err.Error()
		}
		page, ok := out.(actionDocVersionsPage)
		if !ok {
			t.Fatalf("versions result type %T", out)
		}
		return page, ""
	}
	seen := []int{}
	before := 0
	for {
		args := map[string]any{"actionId": id, "path": path, "limit": 2}
		if before > 0 {
			args["before"] = before
		}
		page, code := call(args)
		if code != "" {
			t.Fatalf("versions page: %s", code)
		}
		if page.Path != path {
			t.Fatalf("page path = %q", page.Path)
		}
		for _, v := range page.Versions {
			seen = append(seen, v.Version)
		}
		before = page.NextBefore
		if before == 0 {
			break
		}
	}
	if want := []int{5, 4, 3, 2, 1}; len(seen) != len(want) {
		t.Fatalf("versions = %v, want %v", seen, want)
	} else {
		for i := range want {
			if seen[i] != want[i] {
				t.Fatalf("versions = %v, want %v", seen, want)
			}
		}
	}
	all, code := call(map[string]any{"actionId": id, "path": path})
	if code != "" || len(all.Versions) != 5 || all.NextBefore != 0 || all.Versions[0].Version != 5 || all.Versions[0].Size == 0 || all.Versions[0].Kind != docKindReport || all.Versions[0].WriterKind != dossierActorSession {
		t.Fatalf("default page: %+v %s", all, code)
	}
	rawPage, _ := json.Marshal(all)
	if strings.Contains(string(rawPage), "writerId") || strings.Contains(string(rawPage), writer) {
		t.Fatalf("versions leaked writer id: %s", rawPage)
	}
	generated, code := call(map[string]any{"actionId": id, "path": generatedActionPlanPath})
	if code != "" || len(generated.Versions) != 1 || generated.Versions[0].Version != 1 || generated.Versions[0].WriterKind != "generated" {
		t.Fatalf("generated plan versions: %+v %s", generated, code)
	}
	if _, code := call(map[string]any{"actionId": id, "path": "报告/没有.md"}); code != "doc_not_found" {
		t.Fatalf("missing doc code = %q", code)
	}
	if _, code := call(map[string]any{"actionId": id, "path": path, "limit": 101}); code != "invalid_arguments" {
		t.Fatalf("limit 101 code = %q", code)
	}
	foreign, err := app.createActionDraft(ctx, "user-other-"+token, userActor, createDraftInput{Codename: "别人版本", Goal: "# 目标\n别人"})
	mcpCheck.NoError(t, err)
	if _, code := call(map[string]any{"actionId": foreign.ID, "path": path}); code != "action_not_found" {
		t.Fatalf("foreign action code = %q", code)
	}
	// The app bridge shares the same service and shape.
	appID := installWriteTestApp(t, app, router, token, "b5vers", "official", "action_files_manage")
	chooseWritePermission(t, router, token, appID, gin.H{"action_files_manage": "allow"})
	appPage := appInsightDone[actionDocVersionsPage](t, postAppWrite(t, web, appID, sessiontools.ListActionDocVersions, "", gin.H{"actionId": id, "path": path, "limit": 2}), "app versions")
	if len(appPage.Versions) != 2 || appPage.Versions[0].Version != 5 || appPage.Versions[1].Version != 4 || appPage.Path != path {
		t.Fatalf("app versions: %+v", appPage)
	}
}
