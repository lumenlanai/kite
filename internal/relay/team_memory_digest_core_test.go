package relay

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

type memoryDigestFixturePolicy struct {
	singleUserPolicy
	relaytest.MCPPlugin
	workspace  ext.TeamDigestWorkspace
	configured bool
}

func (p *memoryDigestFixturePolicy) TeamDigestWorkspace(context.Context, string) (ext.TeamDigestWorkspace, error) {
	return p.workspace, nil
}

func (p *memoryDigestFixturePolicy) ResolveTeamDispatch(_ context.Context, _ string, request ext.DispatchRequest) (ext.DispatchEffective, error) {
	if !p.configured && request.Tier != "" {
		return ext.DispatchEffective{}, errors.New(ext.ErrTierNotConfigured)
	}
	return ext.DispatchEffective{Model: "deepseek/default"}, nil
}

func TestTeamDigestCadenceAndTarget(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	const owner, machine = "r53-team-memory-owner", "m-team-digest"
	now := time.Now().UTC()
	core := newTestApp()
	core.SetBackgroundContext(ctx)
	core.caps.TeamPolicy = true
	policy := &memoryDigestFixturePolicy{workspace: ext.TeamDigestWorkspace{ID: "dc_memory_fixture", MachineID: machine, State: "stopped"}}
	core.plugins = append(core.plugins, policy)
	settings := MemorySettings{ContextEnabled: true, Cadence: MemoryCadenceDaily}
	mysqlMemories := NewMysqlMemoryRepo(pg)
	defer relaytest.CleanupSQL(t, pg.db, "DELETE FROM memory_settings WHERE owner=?", owner)
	for _, store := range []memoryRepo{mysqlMemories, newMemMemoryRepo()} {
		if _, err := store.PutSettings(ctx, owner, settings); err != nil {
			t.Fatal(err)
		}
		for _, team := range []bool{true, false} {
			candidates, err := store.ListDueForDigest(ctx, 10, team)
			if err != nil || team && (len(candidates) != 1 || candidates[0].Owner != owner) || !team && len(candidates) != 0 {
				t.Fatalf("digest candidates in team=%v: %+v, %v", team, candidates, err)
			}
		}
	}
	core.memories = mysqlMemories
	p := &relaytest.ContainerProvider{}
	row := ext.ContainerRecord{ID: policy.workspace.ID, Owner: owner, Name: "Memory Workspace", Channel: "team", MachineID: sql.NullString{String: machine, Valid: true}}
	if machine, agent, model, _, err := core.teamMemoryDigestTarget(ctx, owner); err != nil || machine != row.MachineID.String ||
		agent != ext.TeamDispatchAgent || model != "deepseek/default" {
		t.Fatalf("no tier was configured, but team defaults should select a model: %s %s %s %v", machine, agent, model, err)
	}
	policy.configured = true
	if machine, agent, model, _, err := core.teamMemoryDigestTarget(ctx, owner); err != nil || machine != row.MachineID.String ||
		agent != ext.TeamDispatchAgent || model != "deepseek/default" {
		t.Fatalf("default digest target: %s %s %s %v", machine, agent, model, err)
	}
	core.archiveRepo = newMemArchiveRepo()
	archive := ext.SessionArchive{AccountID: owner, MachineID: machine, SessionID: "s-team-digest",
		Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: now}
	dc := seedOwnedMachine(core, owner, machine, "")
	if !core.registry.setContainerMachineState(machine, row.ID, row.Name, "stopped", row.Channel) {
		t.Fatal("workspace registry did not bind the managed team channel")
	}
	core.registry.Disconnect(machine)
	candidate := MemoryDigestCandidate{Owner: owner, Cadence: MemoryCadenceDaily}
	if core.memoryCadenceShouldRun(ctx, candidate, now, nil) {
		t.Fatal("cadence attempted to start a stopped workspace")
	}
	persisted, err := core.memories.GetSettings(ctx, owner)
	if err != nil || persisted.LastRunStatus != "" || p.Creates() != 0 {
		t.Fatalf("offline cadence changed digest state or started a workspace: %+v, %v", persisted, err)
	}
	core.registry.Connect(machine, "host-"+machine, "~/work", []AgentInfo{{Name: ext.TeamDispatchAgent, Installed: true, State: AgentIdle}}, MachineScope{})
	waitForRun := func(trigger string) {
		t.Helper()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		timeout := time.NewTimer(5 * time.Second)
		defer timeout.Stop()
		for {
			state, err := core.memories.GetSettings(ctx, owner)
			if err == nil && state.LastRunStatus == "ok" && state.LastRunTrigger == trigger && state.DigestStartedAt == nil {
				return
			}
			select {
			case <-tick.C:
			case <-timeout.C:
				t.Fatalf("digest %s did not complete: %+v, %v", trigger, state, err)
			}
		}
	}
	archive.ID = "arch_team_daily"
	if err := core.archiveRepo.Save(ctx, archive); err != nil {
		t.Fatal(err)
	}
	if !core.memoryCadenceShouldRun(ctx, candidate, now, nil) {
		t.Fatal("online cadence did not accept the workspace")
	}
	// M6: core owns this cadence sweep; the input here requires a team workspace.
	core.sweepMemoryCadence(ctx, now.Add(25*time.Hour), make(chan struct{}, 1))
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for done := false; !done; {
		select {
		case message := <-dc.send:
			if message.json.Type != wire.TypeRemoteAgentRequest {
				continue
			}
			var request wire.RemoteAgentRequest
			if err := message.json.Decode(&request); err != nil {
				t.Fatal(err)
			}
			core.headlessLeadReqs.deliver(wire.RemoteAgentResponse{ReqID: request.ReqID, Status: wire.RemoteStatusOK, Result: `{"aliases":[],"habits":[]}`})
			done = true
		case <-timer.C:
			t.Fatal("no digest request reached the team workspace")
		}
	}
	waitForRun(MemoryCadenceDaily)
}
