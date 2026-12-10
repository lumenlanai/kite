package relay

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestModelCatalogGenerationAcrossEndpoints(t *testing.T) {
	check := require.New(t)
	const owner, machine, agent = "alice", "m-catalog", "claude"
	raw, err := os.ReadFile(daemonCapabilityFixture)
	check.NoError(err)
	var rows []wire.AgentInfo
	check.NoError(json.Unmarshal(raw, &rows))
	check.NotEmpty(rows)
	info := rows[0]
	check.Equal(agent, info.Name)
	app := newTestApp()
	useTestWebAuthn(app, stubWebAuthn{})
	conn := seedOwnedMachine(app, owner, machine, "")
	conn.ttyModelCap = true
	router := gin.New()
	app.RegisterRoutes(router)
	request := func(method, path string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+owner)
		router.ServeHTTP(recorder, req)
		return recorder
	}
	type catalog struct {
		Models      []string
		ModelLabels map[string]string
	}
	checkCatalog := func(want catalog) {
		t.Helper()
		var options struct{ ModelOptions []catalog }
		check.NoError(json.Unmarshal(request("GET", "/v1/model-options").Body.Bytes(), &options))
		check.Equal([]catalog{want}, options.ModelOptions)
		var fleet struct {
			Machines []struct{ SupportedAgents []catalog }
		}
		check.NoError(json.Unmarshal(request("GET", "/v1/fleet").Body.Bytes(), &fleet))
		check.Equal(want, fleet.Machines[0].SupportedAgents[0])
		out, callErr := app.agentToolCall(t.Context(), agentCredential{Owner: owner}, sessiontools.ListActionOptions, json.RawMessage("{\"machineId\":\""+machine+"\"}"))
		check.NoError(callErr)
		toolRows, _ := json.Marshal(out)
		check.NoError(json.Unmarshal(toolRows, &options))
		check.Equal([]catalog{want}, options.ModelOptions)
	}
	report := func() {
		t.Helper()
		check.True(dispatchDaemonFixtureFrame(t, app, machine, conn, mustFrame(t, wire.TypeAgentsUpdated, wire.AgentsUpdated{Agents: []wire.AgentInfo{info}})))
	}
	info.Models, info.ModelLabels = []string{"claude-sonnet-4-5"}, nil
	report()
	checkCatalog(catalog{[]string{"claude-sonnet-4-5"}, map[string]string{"claude-sonnet-4-5": "Sonnet 4.5"}})
	info.Models, info.ModelLabels = []string{"claude-opus-5-5"}, map[string]string{"claude-opus-5-5": "CLI Opus", "claude-sonnet-4-5": "Old name"}
	report()
	want := catalog{[]string{"claude-opus-5-5"}, map[string]string{"claude-opus-5-5": "CLI Opus"}}
	checkCatalog(want)

	collectDaemonFrames(conn)
	reply := make(chan *httptest.ResponseRecorder, 1)
	go func() { reply <- request("POST", "/v1/machines/"+machine+"/agents/"+agent+"/run-options") }()
	select {
	case msg := <-conn.send:
		var input wire.AgentRunOptionsRequest
		check.Equal(wire.TypeAgentRunOptionsRequest, msg.json.Type)
		check.NoError(msg.json.Decode(&input))
		dispatchDaemonFixtureFrame(t, app, machine, conn, mustFrame(t, wire.TypeAgentRunOptionsResponse, wire.AgentRunOptionsResponse{
			ReqID: input.ReqID, Agent: agent, Status: wire.AgentRunOptionsOK, Models: info.Models, ModelLabels: info.ModelLabels,
		}))
	case <-time.After(time.Second):
		t.Fatal("run-options did not reach daemon")
	}
	select {
	case response := <-reply:
		var got catalog
		check.NoError(json.Unmarshal(response.Body.Bytes(), &got))
		check.Equal(want, got)
	case <-time.After(time.Second):
		t.Fatal("run-options reply did not reach its caller")
	}
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{
		SessionID: "s-historical-model", MachineID: machine, Agent: agent, Vendor: "claude-code", StartedBy: owner,
		RuntimeOptions: &wire.RuntimeOptions{Model: "claude-sonnet-4-5-20250929", Source: "startup", At: time.Now()},
	})
	check.Contains(request("GET", "/v1/fleet").Body.String(), "\"modelLabel\":\"Sonnet 4.5\"")

	const dshMachine, dshModel = "m-readiness-catalog", "deepseek-flash"
	dsh := seedOwnedMachine(app, owner, dshMachine, "")
	dsh.dshACPCap = true
	app.registry.ApplyReportedAgents(dshMachine, []AgentInfo{
		{Name: "deepseek", Vendor: "deepseek-harness", Installed: true, Readiness: new(true)},
	}, MachineScope{})
	check.NoError(app.agentReadiness.store.Put(t.Context(), wire.AgentReadiness{
		Version: 1, CheckID: "rd_model_catalog", MachineID: dshMachine, Agent: "deepseek",
		CheckedAt: time.Now().UnixMilli(), ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		Items:   []wire.ReadinessItem{{ID: wire.ReadinessCatalogItem, State: wire.ReadinessOK}},
		Catalog: &wire.ReadinessCatalog{Models: []wire.ReadinessModel{{ID: dshModel, Label: "Readiness label"}}},
	}))
	check.Contains(request("GET", "/v1/model-options").Body.String(), "\"deepseek-flash\":\"Readiness label\"")
}
