package relay

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestModelCatalogGenerationAcrossEndpoints(t *testing.T) {
	const owner, machine, agent = "user-alice", "m-catalog", "claude"
	info := loadCapabilityFixture(t)[0]
	mcpCheck.Equal(t, agent, info.Name)
	app := newTestApp()
	conn := seedOwnedMachine(app, owner, machine, "")
	conn.ttyModelCap = true
	router := coreLifecycleRouter(app, Identity{Actor: owner, Kind: credentialWeb})
	request := func(method, path string) *httptest.ResponseRecorder {
		return lifecycleRequest(router, method, path, nil)
	}
	type catalog struct {
		Models       []string
		ModelLabels  map[string]string
		ModelEfforts map[string][]string
	}
	checkCatalog := func(want catalog) {
		t.Helper()
		var options struct{ ModelOptions []catalog }
		mcpCheck.NoError(t, json.Unmarshal(request("GET", "/v1/model-options").Body.Bytes(), &options))
		mcpCheck.Equal(t, []catalog{want}, options.ModelOptions)
		var fleet struct {
			Machines []struct{ SupportedAgents []catalog }
		}
		mcpCheck.NoError(t, json.Unmarshal(request("GET", "/v1/fleet").Body.Bytes(), &fleet))
		mcpCheck.Equal(t, 1, len(fleet.Machines))
		mcpCheck.True(t, len(fleet.Machines[0].SupportedAgents) > 0)
		mcpCheck.Equal(t, want, fleet.Machines[0].SupportedAgents[0])
		out, callErr := app.agentToolCall(t.Context(), agentCredential{Owner: owner, Scopes: []string{"machines.read"}}, sessiontools.ListActionOptions, json.RawMessage("{\"machineId\":\""+machine+"\"}"))
		mcpCheck.NoError(t, callErr)
		toolRows, _ := json.Marshal(out)
		mcpCheck.NoError(t, json.Unmarshal(toolRows, &options))
		mcpCheck.Equal(t, []catalog{want}, options.ModelOptions)
	}
	report := func() {
		t.Helper()
		update := mustFrame(t, wire.TypeAgentsUpdated, wire.AgentsUpdated{Agents: []wire.AgentInfo{info}})
		mcpCheck.True(t, dispatchDaemonFixtureFrame(t, app, machine, conn, update))
	}
	const sonnet = "claude-sonnet-4-5"
	info.Models, info.ModelLabels = []string{sonnet}, nil
	info.ModelEfforts = map[string][]string{sonnet: {"low", "high"}}
	report()
	checkCatalog(catalog{Models: []string{"anthropic/claude-sonnet-4-5"}, ModelLabels: map[string]string{"anthropic/claude-sonnet-4-5": "Sonnet 4.5"}, ModelEfforts: map[string][]string{"anthropic/claude-sonnet-4-5": {"low", "high"}}})
	info.Models, info.ModelLabels = []string{"claude-opus-5-5"}, map[string]string{"claude-opus-5-5": "CLI Opus", "claude-sonnet-4-5": "Old name"}
	report()
	want := catalog{Models: []string{"anthropic/claude-opus-5-5"}, ModelLabels: map[string]string{"anthropic/claude-opus-5-5": "CLI Opus"}}
	checkCatalog(want)

	collectDaemonFrames(conn)
	reply := make(chan *httptest.ResponseRecorder, 1)
	go func() { reply <- request("POST", "/v1/machines/"+machine+"/agents/"+agent+"/run-options") }()
	select {
	case msg := <-conn.send:
		var input wire.AgentRunOptionsRequest
		mcpCheck.Equal(t, wire.TypeAgentRunOptionsRequest, msg.json.Type)
		mcpCheck.NoError(t, msg.json.Decode(&input))
		dispatchDaemonFixtureFrame(t, app, machine, conn, mustFrame(t, wire.TypeAgentRunOptionsResponse, wire.AgentRunOptionsResponse{
			ReqID: input.ReqID, Agent: agent, Status: wire.AgentRunOptionsOK, Models: info.Models, ModelLabels: info.ModelLabels,
		}))
	case <-time.After(time.Second):
		t.Fatal("run-options did not reach daemon")
	}
	select {
	case response := <-reply:
		var got catalog
		mcpCheck.NoError(t, json.Unmarshal(response.Body.Bytes(), &got))
		mcpCheck.Equal(t, want, got)
	case <-time.After(time.Second):
		t.Fatal("run-options reply did not reach its caller")
	}
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{
		SessionID: "s-historical-model", MachineID: machine, Agent: agent, Vendor: "claude-code", StartedBy: owner,
		RuntimeOptions: &wire.RuntimeOptions{Model: "claude-sonnet-4-5-20250929", Source: "startup", At: time.Now()},
	})
	mcpCheck.Contains(t, request("GET", "/v1/fleet").Body.String(), "\"modelLabel\":\"Sonnet 4.5\"")

	const dshMachine, dshModel = "m-readiness-catalog", "deepseek-flash"
	seedOwnedMachine(app, owner, dshMachine, "").dshACPCap = true
	dshInfo := AgentInfo{Name: "deepseek", Vendor: "deepseek-harness", Installed: true, Readiness: new(true)}
	app.registry.ApplyReportedAgents(dshMachine, []AgentInfo{dshInfo}, MachineScope{})
	mcpCheck.NoError(t, app.agentReadiness.store.Put(t.Context(), wire.AgentReadiness{
		Version: 1, CheckID: "rd_model_catalog", MachineID: dshMachine, Agent: "deepseek",
		CheckedAt: time.Now().UnixMilli(), ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		Items:   []wire.ReadinessItem{{ID: wire.ReadinessCatalogItem, State: wire.ReadinessOK}},
		Catalog: &wire.ReadinessCatalog{Models: []wire.ReadinessModel{{ID: dshModel, Label: "Readiness label"}}},
	}))
	mcpCheck.Contains(t, request("GET", "/v1/model-options").Body.String(), "\"deepseek-flash\":\"Readiness label\"")
	for _, runtimeCode := range []string{wire.DSRErrorRuntimeUnsupported, wire.DSRErrorRuntimeInstalling} {
		mcpCheck.NoError(t, app.agentReadiness.store.Put(t.Context(), wire.AgentReadiness{
			Version: 1, CheckID: "rd_catalog_" + runtimeCode, MachineID: dshMachine, Agent: "deepseek",
			CheckedAt: time.Now().UnixMilli(), ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
			Items: []wire.ReadinessItem{
				{ID: wire.ReadinessRuntime, State: wire.ReadinessFailed, Code: runtimeCode},
				{ID: wire.ReadinessCatalogItem, State: wire.ReadinessFailed, Code: wire.DSRErrorCatalogUnavailable},
			},
		}))
		var options struct {
			ModelOptions []struct {
				MachineID string   `json:"machineId"`
				Agent     string   `json:"agent"`
				ReadState string   `json:"readState"`
				Reason    string   `json:"reason"`
				Models    []string `json:"models"`
			} `json:"modelOptions"`
		}
		mcpCheck.NoError(t, json.Unmarshal(request("GET", "/v1/model-options").Body.Bytes(), &options))
		rowFound := false
		for _, row := range options.ModelOptions {
			if row.MachineID != dshMachine || row.Agent != "deepseek" {
				continue
			}
			rowFound = true
			mcpCheck.Equal(t, "failed", row.ReadState)
			mcpCheck.Equal(t, runtimeCode, row.Reason)
			mcpCheck.Equal(t, 0, len(row.Models))
		}
		mcpCheck.True(t, rowFound)
		var fleet struct {
			Machines []struct {
				ID              string `json:"id"`
				SupportedAgents []struct {
					Name             string   `json:"name"`
					ModelsReadState  string   `json:"modelsReadState"`
					ModelsReadReason string   `json:"modelsReadReason"`
					Models           []string `json:"models"`
				} `json:"supportedAgents"`
			} `json:"machines"`
		}
		mcpCheck.NoError(t, json.Unmarshal(request("GET", "/v1/fleet").Body.Bytes(), &fleet))
		viewFound := false
		for _, machine := range fleet.Machines {
			if machine.ID != dshMachine {
				continue
			}
			for _, agent := range machine.SupportedAgents {
				if agent.Name != "deepseek" {
					continue
				}
				viewFound = true
				mcpCheck.Equal(t, "failed", agent.ModelsReadState)
				mcpCheck.Equal(t, runtimeCode, agent.ModelsReadReason)
				mcpCheck.Equal(t, 0, len(agent.Models))
			}
		}
		mcpCheck.True(t, viewFound)
	}
}
