package relay

import (
	"encoding/json"
	"testing"
)

func TestFeaturesReportsContainerSessionAgents(t *testing.T) {
	router := coreLifecycleRouter(newTestApp(), Identity{Actor: "userA", Kind: credentialWeb})
	response := lifecycleRequest(router, "GET", "/v1/features", nil)
	var features struct {
		ContainerAgents []containerAgentCapability
		Bots            *bool `json:"bots"`
	}
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &features) != nil || len(features.ContainerAgents) != 2 ||
		features.Bots == nil || !*features.Bots {
		t.Fatalf("features: %s", response.Body.String())
	}
	t.Setenv("KITE_BOTS_ENABLED", "false")
	off := lifecycleRequest(router, "GET", "/v1/features", nil)
	features.Bots = nil
	if json.Unmarshal(off.Body.Bytes(), &features) != nil || features.Bots == nil || *features.Bots {
		t.Fatalf("features with automations off: %s", off.Body.String())
	}
	for _, row := range features.ContainerAgents {
		if row.SessionAgent != map[string]string{"deepseek-harness": "deepseek", "opencode": "opencode"}[row.Agent] || row.SessionAgent == "" || row.PersistsAgentAccounts != (row.Agent == "opencode") {
			t.Fatalf("container capability: %+v", row)
		}
	}
}
