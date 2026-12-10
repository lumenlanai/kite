package relay

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestFeaturesReportsContainerSessionAgents(t *testing.T) {
	app, router := newTestApp(), gin.New()
	router.GET("/v1/features", app.getFeatures)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest("GET", "/v1/features", nil))
	var features struct{ ContainerAgents []containerAgentCapability }
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &features) != nil || len(features.ContainerAgents) != 2 {
		t.Fatalf("features: %s", response.Body.String())
	}
	for _, row := range features.ContainerAgents {
		if row.SessionAgent != map[string]string{"deepseek-harness": "deepseek", "opencode": "opencode"}[row.Agent] || row.SessionAgent == "" || row.PersistsAgentAccounts != (row.Agent == "opencode") {
			t.Fatalf("container capability: %+v", row)
		}
	}
}
