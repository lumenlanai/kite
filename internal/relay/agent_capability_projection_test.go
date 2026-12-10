package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type capabilityReadinessReads struct {
	ext.AgentReadinessStore
	calls atomic.Int32
}

func (r *capabilityReadinessReads) Get(ctx context.Context, machine, agent string) (wire.AgentReadiness, bool, error) {
	r.calls.Add(1)
	return r.AgentReadinessStore.Get(ctx, machine, agent)
}

func TestAgentCapabilityProjectionAcrossFleetAndTools(t *testing.T) {
	const machine, owner, viewer = "m-capability-projection", "userA", "userB"
	agents := loadCapabilityFixture(t)
	for i := range agents {
		if agents[i].Name == "deepseek" {
			agents[i].Installed, agents[i].Readiness = true, new(true)
		}
	}
	agents[0].Readiness = new(false)
	agents[0].ModelLabels = map[string]string{"catalog-only-value": "Display name"}
	app := newTestApp()
	count := &capabilityReadinessReads{AgentReadinessStore: app.agentReadiness.store}
	app.agentReadiness.store = count
	mcpCheck.NoError(t, count.Put(t.Context(), wire.AgentReadiness{
		Version: 1, CheckID: "rd_projection", MachineID: machine, Agent: "deepseek",
		CheckedAt: time.Now().UnixMilli(), ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}))
	conn := openCapabilityDaemon(t, app, machine, agents, wire.CapConvPageV1)
	mcpCheck.NoError(t, app.shares.SaveGrant(t.Context(), ShareGrant{
		ID: "capability-share", MachineID: machine, SharerAccount: owner, GranteeAccount: viewer, Status: ShareStatusActive,
		Scope: MachineScope{Agents: []string{"claude", "codex", "opencode", "qwen-code"}},
	}))
	previous := count.calls.Load()
	app.buildFleetSnapshotFor(owner)
	mcpCheck.Equal(t, int32(1), count.calls.Load()-previous, "one readiness read per fleet snapshot")
	type row struct {
		Agents, SupportedAgents json.RawMessage
	}
	decode := func(body []byte) row {
		t.Helper()
		var result struct{ Machines []row }
		mcpCheck.NoError(t, json.Unmarshal(body, &result))
		mcpCheck.Equal(t, 1, len(result.Machines))
		return result.Machines[0]
	}
	for _, actor := range []string{owner, viewer} {
		t.Run(actor, func(t *testing.T) {
			web := decode(fleetFrameOf(t, app, actor))
			mcpCheck.Contains(t, string(web.Agents), `"readiness":false`)
			mcpCheck.False(t, bytes.Contains(web.Agents, []byte(`"modelLabels"`)))
			if actor == viewer {
				mcpCheck.True(t, len(web.SupportedAgents) == 0 || string(web.SupportedAgents) == "[]")
			} else {
				mcpCheck.Contains(t, string(web.SupportedAgents), `"keySupport"`)
			}
			http := lifecycleRequest(coreLifecycleRouter(app, Identity{Actor: actor, Kind: credentialWeb}), "GET", "/v1/fleet", nil)
			mcpCheck.Equal(t, web.Agents, decode(http.Body.Bytes()).Agents)
			identity := agentCredential{Owner: actor, Scopes: []string{"machines.read"}}
			machines, err := app.agentToolCall(t.Context(), identity, "kite_list_machines", json.RawMessage("{}"))
			mcpCheck.NoError(t, err)
			machineRows, err := json.Marshal(machines)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, web.Agents, decode(machineRows).Agents)
			options, err := app.agentToolCall(t.Context(), identity, sessiontools.ListActionOptions, json.RawMessage(`{"machineId":"`+machine+`"}`))
			mcpCheck.NoError(t, err)
			data, err := json.Marshal(options.(map[string]any)["agents"].(map[string][]AgentInfo)[machine])
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, web.Agents, json.RawMessage(data))
		})
	}
	agents[0].Readiness = nil
	agents = slices.DeleteFunc(agents, func(info wire.AgentInfo) bool { return info.Name == "deepseek" })
	update := mustFrame(t, wire.TypeAgentsUpdated, wire.AgentsUpdated{Agents: agents})
	mcpCheck.True(t, dispatchDaemonFixtureFrame(t, app, machine, conn, update))
	next := decode(fleetFrameOf(t, app, owner))
	mcpCheck.False(t, bytes.Contains(next.Agents, []byte(`"readiness"`)))
	mcpCheck.False(t, bytes.Contains(next.SupportedAgents, []byte(`"keySupport"`)))
}
