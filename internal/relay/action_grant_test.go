package relay

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestGrantCoversOwnedMachinesAtDispatch(t *testing.T) {
	a := newTestApp()
	ctx := t.Context()
	const owner = "userA"
	taskID := seedCodenameTask(t, a, "后接入的电脑")
	task, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil || !found {
		t.Fatalf("read fixture action: %v", err)
	}
	if err := a.actionGrants.putDefaults(ctx, owner, 0, actionDefaults{
		Revision: 1, ApprovalMode: actionApprovalAuto, MaxConcurrent: 10, UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.applyActionDefaults(ctx, task, false); err != nil {
		t.Fatalf("apply defaults with no online machine: %v", err)
	}
	a.actionGrants.mu.Lock()
	persisted := a.actionGrants.grants[taskID]
	a.actionGrants.mu.Unlock()
	if persisted.Via != "defaults" || string(marshalList(persisted.Machines)) != "[]" {
		t.Fatalf("default ticket stored with scope %q via %q", marshalList(persisted.Machines), persisted.Via)
	}
	// 账号默认的票签下之后才接入的自有电脑：主持从会话内派成员，不发卡、直接起，且只派发一次。
	m2 := seedOwnedMachine(a, owner, "m2", "")
	var starts int
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		for msg := range m2.send {
			var start wire.SessionStart
			if msg.json.Type != wire.TypeSessionStart || msg.json.Decode(&start) != nil {
				continue
			}
			starts++
			started, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID, MachineID: "m2", Agent: start.Agent, Vendor: "claude-code", Workspace: start.Workspace, StartedBy: owner, TUI: true, AwaitReady: true})
			a.handleDaemonFrame("m2", started)
			ready, _ := wire.NewFrame(wire.TypeSessionReady, wire.SessionReady{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID})
			a.handleDaemonFrame("m2", ready)
			return
		}
	}()
	if _, err := a.dossier.PutDoc(ctx, ActionDocPut{Owner: owner, TaskID: taskID, Path: "任务单/P.md", Kind: "brief", Content: []byte("核对结果"), WriterKind: "session", Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.dossier.UpsertLane(ctx, ActionLane{Owner: owner, TaskID: taskID, LaneKey: "P", Title: "核对结果", BriefDoc: "任务单/P.md", Contract: &LaneContract{Covers: []LaneCover{{Kind: "support", LaneKey: "J", Reason: "独立核对J的成果"}}}, Status: laneStatusQueued, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	dispatch, _ := json.Marshal(map[string]any{"machineId": "m2", "workspace": "~/work", "agent": "claude", "goal": "在后接入的电脑上核对结果", "lane": "P"})
	out, err := a.agentToolCall(ctx, localSessionAgent(owner, "sLead"), sessiontools.Start, dispatch)
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatalf("no start reached the later owned computer: %v %v", out, err)
	}
	if receipt := decodeJournalResult(out); err != nil || receipt["status"] != "started" || receipt["decisionId"] != nil || starts != 1 {
		t.Fatalf("dispatch to a later owned computer: %v %v starts=%d", out, err, starts)
	}
	seedOwnedMachine(a, "other-owner", "m3", "")
	m4 := seedOwnedMachine(a, owner, "m4", "")
	g, found, err := a.actionGrants.get(ctx, task.ID)
	if err != nil || !found {
		t.Fatalf("read active grant: %v", err)
	}
	for _, row := range []struct {
		machine, want string
	}{
		{"m2", ""},
		{"m3", grantReasonMachine},
	} {
		got := grantCoversStart(g, row.machine, a.grantMachineOwned(owner, row.machine), dispatchEffective{}, dispatchRequest{})
		if got != row.want {
			t.Errorf("dispatch to %s reason = %q, want %q", row.machine, got, row.want)
		}
	}
	view := a.actionGrantViewOf(ctx, g)
	if !view.MachinesAll || !slices.ContainsFunc(view.Machines, func(m actionGrantMachineView) bool { return m.ID == "m2" && m.Online }) ||
		slices.ContainsFunc(view.Machines, func(m actionGrantMachineView) bool { return m.ID == "m3" }) {
		t.Fatalf("dynamic grant scope: %+v", view)
	}
	limited := agentCredential{Owner: owner, Machines: []string{"m1", "m4", "m3"}}
	a.hub.removeDaemon("m4", m4)
	spec, err := a.normalizeGrantSpec(owner, &limited, actionGrantSpec{})
	if err != nil || !slices.Equal(spec.Machines, []string{"m4"}) {
		t.Fatalf("restricted scope must include offline owned computers: %+v %v", spec, err)
	}
	listed := actionGrantSpec{Machines: []string{"m2"}}
	if err := checkGrantNarrower(g, listed); err != nil {
		t.Fatalf("could not narrow dynamic grant: %v", err)
	}
	if err := checkGrantNarrower(actionDispatchGrant{Machines: []string{"m2"}}, actionGrantSpec{}); err == nil || err.Error() != "grant_cannot_widen" {
		t.Fatalf("explicit grant widened: %v", err)
	}
	for _, row := range []struct {
		taskID, via string
		machinesAll bool
	}{
		{"tk_legacy_default", "defaults", true},
		{"tk_legacy_web", "web", true},
		{"tk_legacy_agent", "agent_confirm", false},
	} {
		old := actionDispatchGrant{ID: row.taskID, TaskID: row.taskID, Owner: owner, Machines: []string{"m1"}, Via: row.via}
		if err := a.actionGrants.insert(ctx, old); err != nil {
			t.Fatal(err)
		}
		read, found, err := a.actionGrants.get(ctx, row.taskID)
		if err != nil || !found || (len(read.Machines) == 0) != row.machinesAll {
			t.Fatalf("legacy %s: %+v %v", row.via, read, err)
		}
		a.actionGrants.mu.Lock()
		stored := a.actionGrants.grants[row.taskID]
		a.actionGrants.mu.Unlock()
		if !slices.Equal(stored.Machines, []string{"m1"}) {
			t.Fatalf("legacy %s was rewritten: %+v", row.via, stored)
		}
	}
	tidy := Session{ID: "ended-member", TaskID: taskID, MachineID: "m2", TaskRole: taskRoleMember}
	if !a.grantCoversTidy(task, g, tidy, a.grantMachineOwned(owner, tidy.MachineID)) {
		t.Fatal("newly attached owned machine did not cover tidying")
	}
	// 签票卡不抓快照：发卡之后才接入的电脑，同意后的票仍是「本账号自有的电脑」。
	signed := seedCodenameTask(t, a, "发卡后接入")
	dispatcher := agentCredential{ID: "grant-dispatcher", Owner: owner, Scopes: agentScopes, ExpiresAt: time.Now().Add(time.Hour)}
	if err := a.agentAuth.createCredential(ctx, dispatcher); err != nil {
		t.Fatal(err)
	}
	if err := a.actionGrants.setDispatcher(ctx, signed, owner, actionDispatcher{ByCredential: dispatcher.ID}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"actionId": signed, "agents": []string{"claude"}})
	card, err := a.agentToolCall(ctx, dispatcher, sessiontools.GrantActionDispatch, raw)
	cardID, _ := decodeJournalResult(card)["decisionId"].(string)
	if err != nil || cardID == "" {
		t.Fatalf("grant card: %v %v", card, err)
	}
	seedOwnedMachine(a, owner, "m5", "")
	if _, _, err := a.finishDecision(ctx, owner, cardID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
		t.Fatal(err)
	}
	if ap, _ := a.approvalOf(cardID); ap.Outcome == nil || ap.Outcome.Status != "applied" {
		t.Fatalf("grant outcome after a computer came online: %+v", ap.Outcome)
	}
	a.actionGrants.mu.Lock()
	stored := a.actionGrants.grants[signed]
	a.actionGrants.mu.Unlock()
	if string(marshalList(stored.Machines)) != "[]" {
		t.Fatalf("approved grant froze a snapshot: %s", marshalList(stored.Machines))
	}
}
