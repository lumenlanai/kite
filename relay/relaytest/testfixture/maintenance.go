package testfixture

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func CheckReleaseMaintenanceRoutes(t *testing.T, router http.Handler) {
	t.Helper()
	for _, probe := range [][2]string{{http.MethodOptions, "/v1/machines"}, {http.MethodGet, "/v1/machines"}, {http.MethodPost, "/v1/machines/enroll-code"}} {
		body := strings.NewReader("{")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(probe[0], probe[1], body))
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "30" || rec.Body.String() != `{"error":"relay release maintenance"}` || body.Len() != 1 {
			t.Fatalf("maintenance %v: status=%d headers=%v body=%q unread=%d", probe, rec.Code, rec.Header(), rec.Body.String(), body.Len())
		}
	}
	daemon := httptest.NewRecorder()
	router.ServeHTTP(daemon, httptest.NewRequest(http.MethodGet, "/v1/daemon/connect", nil))
	var rejection wire.AuthReject
	if daemon.Code != http.StatusUnauthorized || daemon.Header().Get("Retry-After") != "" || json.Unmarshal(daemon.Body.Bytes(), &rejection) != nil || rejection.Reason != wire.ReasonRotate {
		t.Fatalf("daemon did not reach authentication: %d %s", daemon.Code, daemon.Body.String())
	}
	ready := httptest.NewRecorder()
	router.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	var state struct{ OK, ReleaseMaintenance bool }
	if json.Unmarshal(ready.Body.Bytes(), &state) != nil || !state.ReleaseMaintenance || ready.Header().Get("Retry-After") != "" ||
		(state.OK && ready.Code != http.StatusOK) || (!state.OK && ready.Code != http.StatusServiceUnavailable) {
		t.Fatalf("readiness disagrees with maintenance gate: %d %s", ready.Code, ready.Body.String())
	}
}
