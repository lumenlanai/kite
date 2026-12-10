package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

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
	raw, err := os.ReadFile(daemonCapabilityFixture)
	var agents []wire.AgentInfo
	if err != nil || json.Unmarshal(raw, &agents) != nil || len(agents) == 0 {
		t.Fatalf("daemon capability fixture: %v", err)
	}
	for i := range agents {
		if agents[i].Name == "deepseek" {
			agents[i].Installed = true
			agents[i].Readiness = new(true)
		}
	}
	ready := false
	agents[0].Readiness = &ready
	agents[0].ModelLabels = map[string]string{"catalog-only-value": "Display name"}
	app := newTestApp()
	useTestWebAuthn(app, stubWebAuthn{})
	count := &capabilityReadinessReads{AgentReadinessStore: app.agentReadiness.store}
	app.agentReadiness.store = count
	if err := count.Put(t.Context(), wire.AgentReadiness{
		Version: 1, CheckID: "rd_projection", MachineID: machine, Agent: "deepseek",
		CheckedAt: time.Now().UnixMilli(), ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	conn := openCapabilityDaemon(t, app, machine, agents, "agent.conv.page.v1", "agent.readiness.v1")
	if err := app.shares.SaveGrant(t.Context(), ShareGrant{
		ID: "capability-share", MachineID: machine, SharerAccount: owner, GranteeAccount: viewer, Status: ShareStatusActive,
		Scope: MachineScope{Agents: []string{"claude", "codex", "opencode", "qwen-code"}},
	}); err != nil {
		t.Fatal(err)
	}
	previous := count.calls.Load()
	app.buildFleetSnapshotFor(owner)
	if got := count.calls.Load() - previous; got != 1 {
		t.Fatalf("readiness reads for one fleet snapshot = %d, want 1", got)
	}
	router := gin.New()
	app.RegisterRoutes(router)
	type row struct {
		Agents          json.RawMessage
		SupportedAgents []json.RawMessage
	}
	decode := func(body []byte) row {
		t.Helper()
		var result struct{ Machines []row }
		if json.Unmarshal(body, &result) != nil || len(result.Machines) != 1 {
			t.Fatalf("fleet payload: %s", body)
		}
		return result.Machines[0]
	}
	for _, actor := range []string{owner, viewer} {
		t.Run(actor, func(t *testing.T) {
			web := decode(fleetFrameOf(t, app, actor))
			response := httptest.NewRecorder()
			request := httptest.NewRequest("GET", "/v1/fleet", nil)
			request.Header.Set("Authorization", "Bearer "+actor)
			router.ServeHTTP(response, request)
			http := decode(response.Body.Bytes())
			if !bytes.Equal(web.Agents, http.Agents) || !bytes.Contains(web.Agents, []byte("\"readiness\":false")) ||
				bytes.Contains(web.Agents, []byte("\"modelLabels\"")) || actor == viewer && len(web.SupportedAgents) > 0 {
				t.Fatalf("fleet facts differ or expose a private catalog: %s / %s", web.Agents, http.Agents)
			}
			if actor == owner && !slices.ContainsFunc(web.SupportedAgents, func(row json.RawMessage) bool {
				return bytes.Contains(row, []byte("\"keySupport\""))
			}) {
				t.Fatal("owner catalog is missing the key-support row")
			}
			identity := agentCredential{Owner: actor}
			machines, err := app.agentToolCall(t.Context(), identity, "kite_list_machines", json.RawMessage("{}"))
			if err != nil {
				t.Fatal(err)
			}
			machineRows, _ := json.Marshal(machines)
			if got := decode(append(append([]byte("{\"machines\":"), machineRows...), '}')); !bytes.Equal(web.Agents, got.Agents) {
				t.Fatalf("machine listing agents differ from fleet: %s / %s", web.Agents, got.Agents)
			}
			options, err := app.agentToolCall(t.Context(), identity, sessiontools.ListActionOptions, json.RawMessage("{\"machineId\":\""+machine+"\"}"))
			if err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(options.(map[string]any)["agents"].(map[string][]AgentInfo)[machine])
			if !bytes.Equal(web.Agents, data) {
				t.Fatalf("action options agents differ from fleet: %s / %s", web.Agents, data)
			}
		})
	}
	agents[0].Readiness = nil
	agents = slices.DeleteFunc(agents, func(info wire.AgentInfo) bool { return info.Name == "deepseek" })
	update := mustFrame(t, wire.TypeAgentsUpdated, wire.AgentsUpdated{Agents: agents})
	if !dispatchDaemonFixtureFrame(t, app, machine, conn, update) {
		t.Fatal("current connection update rejected")
	}
	next := decode(fleetFrameOf(t, app, owner))
	if bytes.Contains(next.Agents, []byte("\"readiness\"")) || slices.ContainsFunc(next.SupportedAgents, func(row json.RawMessage) bool {
		return bytes.Contains(row, []byte("\"keySupport\""))
	}) {
		t.Fatal("withdrawn readiness or key support was retained")
	}
}
