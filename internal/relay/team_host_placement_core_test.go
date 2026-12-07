package relay

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

type teamPlacementFixturePolicy struct {
	singleUserPolicy
	relaytest.MCPPlugin
}

func (teamPlacementFixturePolicy) SessionMachineAllowed(caller ext.AgentCaller, owner, _ string) bool {
	return caller.Owner == owner
}

func (teamPlacementFixturePolicy) ResolveTeamDispatch(_ context.Context, _ string, req ext.DispatchRequest) (ext.DispatchEffective, error) {
	return ext.DispatchEffective{
		Agent: "deepseek", Model: "deepseek/unit-model", Tier: req.Tier, Source: "tier",
		TierFallback: &wire.TierFallback{Tier: req.Tier, Reason: "model_unavailable", Used: wire.TierFallbackUsed{Route: "deepseek", Model: "unit-model"}},
	}, nil
}

type teamFallbackTarget struct {
	coreContainerTargets
	note *wire.TierFallback
}

func (f *teamFallbackTarget) RememberTeamStartNote(_, _, _ string, note *wire.TierFallback) {
	f.note = note
}

func (f *teamFallbackTarget) TakeTeamStartNote(_, _ string) *wire.TierFallback {
	note := f.note
	f.note = nil
	return note
}

func TestTeamWorkspaceDispatchProjectsFallback(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	const owner, id, machine = "team-placement-owner", "dc_placement", "m_team_placement"
	core := newTestApp()
	core.cfg.DSHContainersEnabled, core.caps.TeamPolicy = true, true
	core.plugins = append(core.plugins, teamPlacementFixturePolicy{})
	core.containerSessions = &containerSessionEngine{host: core, dispatchPolicy: teamPlacementFixturePolicy{}}
	core.InstallWorkspaceRuntime(pg.db, &relaytest.ContainerProvider{}, ext.TeamWorkspaceRuntime{
		GatewayReady: true, Admission: func(context.Context, ext.ContainerRecord) error { return nil },
		Place: func(context.Context, ext.ContainerRecord) error { return nil },
	})
	core.containerTargets = &teamFallbackTarget{coreContainerTargets: coreContainerTargets{core.Records()}}
	now := time.Now().UnixMilli()
	row := ext.ContainerRecord{ID: id, Owner: owner, Name: "fixture", Channel: "team", State: "starting", Agent: "deepseek-harness",
		Provider: "docker", Spec: "1c2g", Purpose: "interactive", MachineID: sql.NullString{String: machine, Valid: true}, CreatedAtMS: now, UpdatedAtMS: now}
	if err := core.TeamWorkspaceForTest().Service.store.create(ctx, row); err != nil {
		t.Fatal(err)
	}
	defer relaytest.CleanupSQL(t, pg.db, "DELETE FROM dsh_containers WHERE id=?", id)
	core.registry.Connect(machine, "team-workspace", "/workspace", nil, MachineScope{})
	core.registry.setContainerProjection(machine, row.ID, row.Channel)
	if teamMachine, _ := core.registry.Get(machine); teamMachine.DeviceKind != wire.DeviceKindTeamWorkspace {
		t.Errorf("team workspace kind = %q", teamMachine.DeviceKind)
	}
	core.registry.Connect("cloud-kind-fixture", "cloud-workspace", "/workspace", nil, MachineScope{})
	core.registry.setContainerProjection("cloud-kind-fixture", "cloud-container-fixture", "platform")
	if cloudMachine, _ := core.registry.Get("cloud-kind-fixture"); cloudMachine.DeviceKind != "container" {
		t.Errorf("cloud computer kind = %q", cloudMachine.DeviceKind)
	}
	if _, err := core.TeamWorkspaceForTest().Service.transition(ctx, owner, id, "ready_idle"); err != nil {
		t.Fatal(err)
	}
	if _, err := issueOwnedMachineToken(core.authn, row.MachineID.String, owner, MachineScope{}); err != nil {
		t.Fatal(err)
	}
	web := fakeWebConn(owner, false)
	core.hub.addWeb(web)
	frame := relaytest.Frame(t, wire.TypeSessionStart, gin.H{"containerId": id, "requestId": "team-fallback-fixture", "tier": "heavy"})
	var start webSessionStart
	if err := frame.Decode(&start); err != nil || start.Tier != "heavy" {
		t.Fatalf("decode workspace tier: %q %v", start.Tier, err)
	}
	waiting, err := core.prepareWebContainerStart(owner, "", "", web, &start)
	if waiting || err != nil || start.Model != "deepseek/unit-model" {
		t.Fatalf("team websocket start selection: %+v waiting=%t err=%v", start, waiting, err)
	}
	const sid = "s_team_fallback_fixture"
	core.handleDaemonFrame(row.MachineID.String, relaytest.Frame(t, wire.TypeSessionStarted, wire.SessionStarted{
		SessionID: sid, RequestID: start.RequestID, Agent: ext.TeamDispatchAgent, Vendor: ext.TeamDispatchAgent, Workspace: "/workspace", Model: start.Model, StartedBy: owner,
	}))
	session, found := core.sessions.Get(sid)
	if !found || session.TaskID == "" {
		t.Fatalf("workspace session was not registered with a task: %+v", session)
	}
	var fallback *wire.TierFallback
	for len(web.send) > 0 {
		message := <-web.send
		var started wire.SessionStarted
		if message.json.Type == wire.TypeSessionStarted && message.json.Decode(&started) == nil && started.SessionID == sid {
			fallback = started.TierFallback
		}
	}
	if fallback == nil || fallback.Tier != "heavy" || fallback.Reason != "model_unavailable" ||
		fallback.Used.Route != "deepseek" || fallback.Used.Model != "unit-model" {
		t.Fatalf("web did not get actual fallback: %+v", fallback)
	}
}
