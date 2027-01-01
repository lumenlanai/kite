package relay

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

// opsVaultPlugin 是装了密钥保管应用的部署。
type opsVaultPlugin struct {
	cardPlugin
	ext.MCPCredentialVault
}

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
	t.Run("uninstall closes the pending account card", func(t *testing.T) { testUninstallClosesAddonConnectCards(t, app, router) })
}

// Uninstalling a plugin closes the account connection card it opened, so no
// dead card is left in the waiting list.
func testUninstallClosesAddonConnectCards(t *testing.T, app *App, router *gin.Engine) {
	key := "uninstall-connect-" + uuid.NewString()
	result, err := installByName(t, app, "mosaic", key)
	mcpCheck.NoError(t, err)
	installID := result.Plugin.InstallID
	oldInstall, err := app.addons.getInstall(t.Context(), installID)
	mcpCheck.NoError(t, err)
	cards, err := app.decisions.ListDecisions(t.Context(), "user-alice", true, 500)
	mcpCheck.NoError(t, err)
	var connectID, serviceID string
	for _, card := range cards {
		var view connectCardContext
		if isOpsDecision(card.ID) && json.Unmarshal([]byte(card.Context), &view) == nil &&
			view.Kind == "connect" && view.InstallID == installID {
			connectID, serviceID = card.ID, view.ServiceID
			break
		}
	}
	if connectID == "" || serviceID == "" {
		t.Fatal("connection card was not opened")
	}
	// 装了密钥保管应用时，「去连接」卡要在它的输入框里才办得完，投影标 webEntry:false；直接填令牌时不标。
	webEntry := func() any {
		t.Helper()
		var inbox struct{ Decisions []map[string]any }
		body := relaytestHTTP(router, "alice").Request(http.MethodGet, "/v1/decisions?kind=all", nil).Body.Bytes()
		mcpCheck.NoError(t, json.Unmarshal(body, &inbox))
		for _, card := range inbox.Decisions {
			if card["id"] == connectID {
				return card["webEntry"]
			}
		}
		t.Fatalf("card %s not listed", connectID)
		return nil
	}
	mcpCheck.True(t, webEntry() == nil)
	installed := app.plugins
	app.plugins = append([]ext.RelayPlugin{opsVaultPlugin{cardPlugin: cardPlugin{fakeConfirm: &fakeConfirm{}}}}, installed...)
	mcpCheck.Equal(t, false, webEntry())
	app.plugins = installed
	mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", installID, "web"))
	pending, err := app.decisions.ListDecisions(t.Context(), "user-alice", true, 500)
	mcpCheck.NoError(t, err)
	for _, card := range pending {
		mcpCheck.NotEqual(t, connectID, card.ID)
	}
	closed, found, err := app.decisions.GetDecision(t.Context(), "user-alice", connectID)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	mcpCheck.Equal(t, decisionAnswered, closed.Status)
	mcpCheck.Equal(t, connectAnswerCanceled, connectCardAnswer(closed))
	// A reinstall with the same idempotency key has the same service and a new
	// install id; a stale uninstall must not close the new install's card.
	reinstalled, err := installByName(t, app, "mosaic", key)
	mcpCheck.NoError(t, err)
	newID := reinstalled.Plugin.InstallID
	mcpCheck.NotEqual(t, installID, newID)
	cards, err = app.decisions.ListDecisions(t.Context(), "user-alice", true, 500)
	mcpCheck.NoError(t, err)
	newCard := ""
	for _, card := range cards {
		var view connectCardContext
		if isOpsDecision(card.ID) && json.Unmarshal([]byte(card.Context), &view) == nil &&
			view.Kind == "connect" && view.InstallID == newID {
			newCard = card.ID
			mcpCheck.Equal(t, serviceID, view.ServiceID)
			break
		}
	}
	if newCard == "" {
		t.Fatal("reinstalled plugin connection card was not opened")
	}
	app.withdrawAddonConnectCards(t.Context(), oldInstall, mcpService{ID: serviceID})
	kept, found, err := app.decisions.GetDecision(t.Context(), "user-alice", newCard)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	mcpCheck.Equal(t, decisionPending, kept.Status)
	mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", newID, "web"))
}
