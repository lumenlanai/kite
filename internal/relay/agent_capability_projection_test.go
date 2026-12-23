package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"runtime/debug"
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
	type row struct{ Agents, SupportedAgents json.RawMessage }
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
	// The same tool says which core release this relay is built on, without guessing.
	product := buildVersion
	buildVersion = "v0.54.9"
	t.Cleanup(func() { buildVersion = product })
	const core = "github.com/lumenlanai/kite"
	origin := seedOwnedMachine(app, owner, "m-list-origin", "")
	cloud := func(version string) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Path: core + "cloud"}, Deps: []*debug.Module{{Path: core, Version: version}}}
	}
	for name, tc := range map[string]struct {
		info *debug.BuildInfo
		want string
	}{
		"dependency": {cloud("v0.49.18"),
			`{"version":"v0.54.9","coreVersion":"v0.49.18","coreReleaseUrl":"https://github.com/lumenlanai/kite/releases/tag/v0.49.18"}`},
		"open source": {&debug.BuildInfo{Main: debug.Module{Path: core}},
			`{"version":"v0.54.9","coreVersion":"v0.54.9","coreReleaseUrl":"https://github.com/lumenlanai/kite/releases/tag/v0.54.9"}`},
		"untagged core": {cloud("v0.49.18-0.20261222010203-abcdef012345"), `{"version":"v0.54.9","coreVersion":""}`},
	} {
		app.readBuildInfo = func() (*debug.BuildInfo, bool) { return tc.info, true }
		listed, err := app.agentToolCall(t.Context(), agentCredential{Owner: owner, Scopes: []string{"machines.read"}}, "kite_list_machines", json.RawMessage("{}"))
		mcpCheck.NoError(t, err)
		body, err := json.Marshal(listed.(map[string]any)["kite"])
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, tc.want, string(body), name)
		// Conversations on a computer ask over remote.list and must get the same answer.
		app.handleDaemonFrame("m-list-origin", mustFrame(t, wire.TypeRemoteListRequest, wire.RemoteListRequest{ReqID: name}))
		reply := groupAwaitFrame(t, origin, wire.TypeRemoteListResponse)
		mcpCheck.Contains(t, string(reply.Payload), `"kite":`+tc.want)
	}
}
