package relay

import (
	"slices"
	"testing"
	"time"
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
	seedOwnedMachine(a, owner, "m2", "")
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
}
