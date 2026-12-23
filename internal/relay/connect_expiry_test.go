package relay

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// J10: what cannot be renewed is announced once per deadline before it ends,
// and every place agrees on it.
func TestConnectionExpiryAttention(t *testing.T) {
	app, router, daemon := setupMCP(t)
	forgetSignIns(t, app)
	provider := &signInProvider{account: "ann", scope: "read write"}
	s := &signInCase{t: t, app: app, router: router, provider: provider}
	for _, name := range []string{"expiring", "renewing"} {
		s.plugins = append(s.plugins, installThirdPartySignIn(t, app, router, name, signInPlugin))
		s.do("alice", http.MethodPut, s.path(len(s.plugins)-1, "/connection/app"),
			gin.H{"methodId": "signin", "clientId": "app-client"}, http.StatusOK)
	}
	app.mcp.upstream.outbound.client.Transport = provider
	daemon.mcpServicesCap = true
	connect := func(plugin, ttl, grantTTL int, noRefresh bool) {
		provider.with(func() { provider.ttl, provider.grantTTL, provider.noRefresh = ttl, grantTTL, noRefresh })
		s.connect(plugin)
		awaitAddonActive(t, app, s.plugins[plugin].InstallID)
		collectDaemonFrames(daemon) // its queue is short
	}
	const day = 24 * 60 * 60
	start := mcpNow()
	// announced runs one round days later and counts the view refreshes it sent.
	announced := func(days float64) (count int) {
		collectDaemonFrames(daemon)
		app.sweepConnections(t.Context(), start+int64(days*day*1000))
		for _, frame := range collectDaemonFrames(daemon) {
			if frame.Type == wire.TypeMCPServicesChanged {
				count++
			}
		}
		return count
	}

	// Without a refresh token the access token's end is the connection's.
	connect(0, 30*day, 0, true)
	mcpCheck.Equal(t, 0, announced(1))
	mcpCheck.Equal(t, 1, announced(24))
	mcpCheck.Equal(t, 0, announced(24.01), "each deadline is announced once")

	// A short token that renews itself has no deadline.
	connect(1, 3600, 0, false)
	mcpCheck.Equal(t, 0, announced(24.02))

	// A renewal that moves the end keeps it quiet; one that does not, is told.
	connect(1, 3600, 30*day, false)
	notified := func() (at int64) {
		mcpCheck.NoError(t, app.addons.db.QueryRowContext(t.Context(), "SELECT COALESCE(expiry_notified_ms,0) FROM mcp_bindings WHERE service_id=? AND member='user-alice'",
			s.plugins[1].ServiceID).Scan(&at))
		return at
	}
	_, before, _ := s.counts()
	provider.with(func() { provider.grantTTL = 60 * day })
	announced(24.03)
	_, after, _ := s.counts()
	mcpCheck.Equal(t, before+1, after)
	mcpCheck.Equal(t, int64(0), notified())
	provider.with(func() { provider.grantTTL = 0 })
	announced(55)
	_, after, _ = s.counts()
	mcpCheck.Equal(t, before+2, after)
	mcpCheck.True(t, notified() > start)

	// Rounds that fail put the next round off, not a call that needs the account.
	connect(1, 0, 30*day, false)
	provider.with(func() { provider.refuseCode, provider.ttl = "invalid_client", 3600 })
	_, before, _ = s.counts()
	for _, days := range []float64{24, 24.1, 24.2} {
		announced(days)
	}
	_, after, _ = s.counts()
	mcpCheck.Equal(t, before+3, after)
	provider.with(func() { provider.refuseCode = "" })
	service, err := app.mcp.store.getService(t.Context(), s.plugins[1].ServiceID)
	mcpCheck.NoError(t, err)
	token, err := s.token(t.Context(), service)
	mcpCheck.NoError(t, err)
	mcpCheck.NotEmpty(t, token)

	// Overview, list and release agree while it is ending. Those read the real
	// clock, so the deadline is seconds away.
	connect(0, 12, 0, true)
	for deadline := time.Now().Add(12 * time.Second); s.connection(0).Status != "expiring"; time.Sleep(100 * time.Millisecond) { // poll-ok: the clock
		mcpCheck.True(t, time.Now().Before(deadline), "never entered the notice period")
	}
	var overview wire.OpsOverview
	mcpCheck.NoError(t, json.Unmarshal([]byte(s.do("alice", http.MethodGet, "/v1/ops/overview", nil, http.StatusOK)), &overview))
	found := false
	for _, connection := range overview.Connections {
		if connection.ServiceID == s.plugins[0].ServiceID {
			found = true
			mcpCheck.Equal(t, "credential_expiring", connection.Health)
			mcpCheck.Equal(t, s.connection(0).ExpiresAt, connection.ExpiresAt)
		}
	}
	mcpCheck.True(t, found)
	mcpCheck.NotEmpty(t, s.called()) // still released
}
