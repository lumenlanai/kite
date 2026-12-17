package relay

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

// Repeated requests with one idempotency key yield one install decision.
func TestOpsConnectCardsStayOnePerRequest(t *testing.T) {
	app, router, daemon := setupMCP(t)
	serveOfficialCredentialFixture(t, app)
	key := "install-" + uuid.NewString()
	input := addonInstallInput{Name: "mosaic", IdempotencyKey: key, Reason: "Connect for the deployment"}
	call := func() wire.PluginInstallResult {
		reply := mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_install_plugin", input)
		mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
		var result wire.PluginInstallResult
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &result))
		mcpCheck.Equal(t, "needs_confirmation", result.Status)
		mcpCheck.Len(t, result.DecisionIDs, 1)
		return result
	}
	first := call()
	mcpCheck.Equal(t, first.DecisionIDs, call().DecisionIDs)

	var workers sync.WaitGroup
	results := make([]wire.PluginInstallResult, 8)
	errs := make([]error, len(results))
	for i := range results {
		workers.Go(func() {
			results[i], errs[i] = app.openAddonInstall(t.Context(),
				mcpCaller{member: "user-alice", session: "s-mcp-fixture", attended: true}, input)
		})
	}
	workers.Wait()
	for i := range results {
		mcpCheck.NoError(t, errs[i])
		mcpCheck.Equal(t, first.CallID, results[i].CallID)
		mcpCheck.Equal(t, first.DecisionIDs, results[i].DecisionIDs)
	}
	input.IdempotencyKey += "-other"
	other := call()
	mcpCheck.NotEqual(t, first.CallID, other.CallID)
	mcpCheck.NotEqual(t, first.DecisionIDs, other.DecisionIDs)
	answer := "/v1/decisions/" + other.DecisionIDs[0] + "/answer"
	reject := map[string]string{"answer": "reject"}
	mcpCheck.Equal(t, http.StatusNotFound, relaytestHTTP(router, "bob").Request(http.MethodPost, answer, reject).Code)
	mcpCheck.Equal(t, http.StatusOK, relaytestHTTP(router, "alice").Request(http.MethodPost, answer, reject).Code)
	mcpCheck.Equal(t, http.StatusConflict, relaytestHTTP(router, "alice").Request(http.MethodPost, answer, reject).Code)
}
