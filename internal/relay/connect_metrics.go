package relay

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// Measurements of how account credentials are used, taken before deciding
// whether releases should ever be reused. No label names anyone.

const (
	credentialPhaseTotal   = "total"
	credentialPhaseRelease = "release"
	credentialPhaseRefresh = "refresh"
	credentialPhaseSeal    = "seal"

	credentialGapBindings = 8192
)

// custodyOf says where a connection's credential is kept.
func (a *App) custodyOf(b mcpBinding) string {
	if a.mcpCredentialVault() != nil && len(b.SecretCT) == 0 && (b.CredentialRef != "" || b.ItemID != "") {
		return "vault"
	}
	return "local"
}

func credentialOutcome(err error) string {
	if err == nil {
		return "ok"
	}
	if errors.Is(err, ext.ErrMCPCredentialGone) || mcpUpstreamStatus(err, http.StatusNotFound) {
		return "gone"
	}
	if mcpUpstreamStatus(err, http.StatusTooManyRequests) {
		return "rate_limited"
	}
	switch mcpFailureCode(err) {
	case "mcp_credential_gone", "mcp_binding_expired", "vault_item_not_found":
		return "gone"
	case "mcp_rate_limited":
		return "rate_limited"
	case "mcp_vault_unreachable", "mcp_endpoint_unreachable", "connect_refresh_unavailable", "mcp_machine_unavailable", "mcp_machine_interrupted":
		return "unreachable"
	}
	var network net.Error
	if errors.As(err, &network) || errors.Is(err, context.DeadlineExceeded) {
		return "unreachable"
	}
	return "other"
}

func (a *App) observeCredential(phase string, b mcpBinding, start time.Time, err error) {
	if a.metrics != nil {
		a.metrics.credentialUse.WithLabelValues(phase, a.custodyOf(b), credentialOutcome(err)).Observe(time.Since(start).Seconds())
	}
}

// observeCredentialUse records a whole use and the time since the same
// connection was last used.
func (a *App) observeCredentialUse(b mcpBinding, start time.Time, err error) {
	a.observeCredential(credentialPhaseTotal, b, start, err)
	if a.metrics == nil || err != nil {
		return
	}
	if gap, ok := a.mcp.sinceLastUse(b.ServiceID+"|"+b.Member, start); ok {
		a.metrics.credentialUseGap.Observe(gap.Seconds())
	}
}

func (m *mcpRuntime) sinceLastUse(key string, now time.Time) (time.Duration, bool) {
	m.sweepMu.Lock()
	defer m.sweepMu.Unlock()
	previous, seen := m.lastUsed[key]
	// Forgetting everything only drops one sample per connection.
	if m.lastUsed == nil || !seen && len(m.lastUsed) >= credentialGapBindings {
		m.lastUsed = make(map[string]time.Time)
	}
	m.lastUsed[key] = now
	return now.Sub(previous), seen
}
