package relay

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/contracts"
	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/relaytest/testfixture"
)

func TestRetiredDelegateRoutesAre404(t *testing.T) {
	app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{}})
	useTestWebAuthn(app, stubWebAuthn{})
	router := gin.New()
	app.RegisterRoutes(router)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/v1/orchestrator/profile"},
		{http.MethodPut, "/v1/orchestrator/profile"},
		{http.MethodPost, "/v1/orchestrator/profile/preview"},
		{http.MethodGet, "/v1/orchestrator/accounts/discovery"},
		{http.MethodPost, "/v1/delegations"},
		{http.MethodGet, "/v1/delegate/capabilities"},
		{http.MethodGet, "/v1/delegate/fleet"},
		{http.MethodPost, "/v1/delegate/tasks"},
		{http.MethodGet, "/v1/delegate/tasks"},
		{http.MethodGet, "/v1/delegate/tasks/del_1"},
		{http.MethodGet, "/v1/delegate/tasks/del_1/result"},
		{http.MethodGet, "/v1/delegate/tasks/del_1/events"},
		{http.MethodGet, "/v1/delegate/events/stream"},
		{http.MethodPost, "/v1/delegate/tasks/del_1/cancel"},
		{http.MethodPost, "/v1/delegate/tasks/del_1/decision"},
		{http.MethodPost, "/v1/delegate/tasks/del_1/decisions/1/answer"},
		{http.MethodGet, "/v1/delegate/agents"},
		{http.MethodPost, "/v1/delegate/debug-asks/ask_1/enter"},
		{http.MethodPost, "/v1/delegate/shell"},
		{http.MethodGet, "/v1/delegate/shell/sh_1"},
		{http.MethodGet, "/v1/delegate/artifacts/ar_1"},
		{http.MethodGet, "/v1/delegate/artifacts/ar_1/content"},
		{http.MethodPut, "/v1/delegate/external-decisions/ref"},
		{http.MethodPost, "/v1/delegate/external-decisions/ref"},
		{http.MethodGet, "/v1/delegate/external-decisions/ref"},
		{http.MethodGet, "/v1/authz/delegate-shell"},
		{http.MethodPost, "/v1/authz/delegate-shell"},
		{http.MethodDelete, "/v1/authz/delegate-shell/app"},
	} {
		req := httptest.NewRequest(route.method, route.path, nil)
		req.Header.Set("Authorization", "Bearer alice")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s %s: got %d, want 404: %s", route.method, route.path, w.Code, w.Body.String())
		}
	}
	start := httptest.NewRequest(http.MethodPost, "/v1/action/projects/project-1/start", nil)
	start.Header.Set("Authorization", "Bearer alice")
	startResponse := httptest.NewRecorder()
	router.ServeHTTP(startResponse, start)
	if startResponse.Code != http.StatusConflict || !strings.Contains(startResponse.Body.String(), "managed_action_unavailable") {
		t.Fatalf("retired managed start: %d %s", startResponse.Code, startResponse.Body.String())
	}

	maintenance := NewAppWithDeps(&Config{ReleaseMaintenance: true}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{}})
	maintenanceRoutes := gin.New()
	maintenance.RegisterRoutes(maintenanceRoutes)
	checkReleaseMaintenanceRoutes(t, maintenance, maintenanceRoutes)

	t.Run("solo route contract", func(t *testing.T) {
		snapshot, err := contracts.Snapshots.ReadFile("relay-routes-solo.json")
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		if err := json.Unmarshal(snapshot, &want); err != nil {
			t.Fatal(err)
		}
		soloRouter := gin.New()
		solo := NewAppWithDeps(&Config{Edition: "solo"}, zap.NewNop(), AppDeps{
			Plugins: []ext.RelayPlugin{&soloPlugin{localLog: io.Discard}},
		})
		solo.RegisterRoutes(soloRouter)
		routes := soloRouter.Routes()
		got := make([]string, 0, len(routes))
		for _, route := range routes {
			got = append(got, route.Method+" "+route.Path)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			missing := slices.DeleteFunc(slices.Clone(want), func(route string) bool { return slices.Contains(got, route) })
			unexpected := slices.DeleteFunc(slices.Clone(got), func(route string) bool { return slices.Contains(want, route) })
			t.Errorf("Solo route contract: registered %d, expected %d, missing %q, unexpected %q", len(got), len(want), missing, unexpected)
		}
	})
}

func checkReleaseMaintenanceRoutes(t *testing.T, app *App, router *gin.Engine) {
	t.Helper()
	// With a code gate present the enroll handler reads the body before rejecting malformed JSON.
	if app.installCodes == nil {
		app.installCodes = &codeGate{}
	}
	testfixture.CheckReleaseMaintenanceRoutes(t, router)
}

func TestRetainedDelegationListAndUsageRedis(t *testing.T) {
	t.Setenv("KITE_RELAY_ACCOUNT_DELETION_ENABLE", "true")
	t.Setenv("KITE_RELAY_ACCOUNT_DELETION_REDIS_ADDR", "")
	if err := configureRelayPlugins(&Config{}, composeSolo(), os.Getenv); err != nil {
		t.Fatalf("deletion configuration: want error=%t, got %v", false, err)
	}
	t.Setenv("KITE_RELAY_USAGE_REDIS_ADDR", "")
	t.Setenv("KITE_RELAY_ACTION_USAGE_SUMMARY", "true")
	usage := App{cfg: &Config{Inf: loadInfConfig()}}
	if err := usage.infUSState.init(&usage); err == nil || !strings.Contains(err.Error(), "requires KITE_RELAY_USAGE_REDIS_ADDR") {
		t.Fatalf("usage Redis: %v", err)
	}
}
