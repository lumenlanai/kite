package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

// Renewing access tokens. A connection has one renewal at a time, under its own
// lock: cancel, disconnect and reconnect do not wait for it.

const (
	renewAhead        = 5 * time.Minute
	renewRetryAfter   = 30 * time.Second
	renewWriteTimeout = 5 * time.Second
	// A call with no deadline of its own needs the token for this long.
	renewDefaultNeed = time.Minute
)

// grantStamp says which token was read; a different one means somebody else
// renewed or the connection changed.
type grantStamp struct {
	epoch, version int64
	item           string
}

type liveGrant struct {
	stamp                       grantStamp
	access, refresh             []byte
	accessExpires, grantExpires int64
}

func (g liveGrant) clear() {
	clear(g.access)
	clear(g.refresh)
}

// signedIn reports whether the connection holds a token that can be renewed:
// a vault entry, or one still in the old column (compat: T-27).
func signedIn(s mcpService, b mcpBinding) bool {
	if b.AuthKind == "oauth" && b.ItemID != "" {
		return true
	}
	return b.ItemID == "" && b.CredentialRef == "" && len(b.SecretCT) != 0 && s.Auth.TokenURL != ""
}

func (a *App) readGrant(ctx context.Context, b mcpBinding) (liveGrant, error) {
	g := liveGrant{stamp: grantStamp{epoch: b.AuthEpoch, item: b.ItemID}}
	if b.AuthKind == "oauth" && b.ItemID != "" {
		held, err := a.mcp.vault.Use(ctx, b)
		if err != nil {
			return g, err
		}
		if held.OAuth == nil {
			held.clear()
			return g, mcpFailure("vault_key_unavailable", "")
		}
		clear(held.OAuth.ClientSecret)
		g.stamp.version = held.Generation
		g.access, g.refresh = held.OAuth.AccessToken, held.OAuth.RefreshToken
		g.accessExpires, g.grantExpires = held.OAuth.AccessExpiresAt, held.OAuth.GrantExpiresAt
		return g, nil
	}
	g.stamp.version = b.UpdatedAt
	text, ok, legacy := a.openMCP(b.SecretCT, bindingMCPAAD(b.ServiceID, b.Member))
	if ok && !legacy {
		data := []byte(text)
		defer clear(data)
		if c, decoded, err := decodeStoredMCPCredential(data); decoded || err != nil {
			c.Ops.Close()
			g.access, g.refresh, g.accessExpires = []byte(c.AccessToken), []byte(c.RefreshToken), b.ExpiresAt.Int64
			return g, err
		}
	}
	return g, a.markExpired(ctx, b)
}

func callNeed(ctx context.Context) int64 {
	need := renewDefaultNeed
	if deadline, ok := ctx.Deadline(); ok {
		need = min(time.Until(deadline)+30*time.Second, renewAhead)
	}
	return need.Milliseconds()
}

// grantCredential returns a signed-in connection's access token: used as it is
// while it outlasts the call, renewed behind it when it soon will not, and
// renewed first once it has ended or was just refused.
func (a *App) grantCredential(ctx context.Context, s mcpService, b mcpBinding, rejectVersion int64) (mcpCredential, mcpBinding, error) {
	if b.State != "authorized" {
		c, err := a.openAuthorizedMCP(ctx, b)
		return c, b, err
	}
	g, err := a.readGrant(ctx, b)
	if err != nil {
		return mcpCredential{}, b, err
	}
	defer g.clear()
	now := mcpNow()
	refused := rejectVersion != 0 && b.UpdatedAt == rejectVersion
	ends := g.accessExpires != 0
	switch {
	case refused || ends && g.accessExpires-now <= callNeed(ctx):
		if err := a.renewGrant(ctx, s, b.Member, g.stamp, refused); err != nil {
			// An unanswered or unsent renewal leaves a token that still works.
			if refused || ends && g.accessExpires <= now || mcpFailureCode(err) == "mcp_binding_expired" {
				return mcpCredential{}, b, err
			}
		}
		if b, err = a.mcpReadBinding(ctx, s.ID, b.Member); err != nil {
			return mcpCredential{}, b, err
		}
	case ends && g.accessExpires-now <= renewAhead.Milliseconds():
		member := b.Member
		go func() {
			if err := a.renewBinding(a.backgroundParent(), s, member); err != nil {
				a.log.Info("unable to renew an account ahead of time", zap.String("serviceId", s.ID), zap.String("code", mcpFailureCode(err)))
			}
		}()
	}
	c, err := a.openAuthorizedMCP(ctx, b)
	return c, b, err
}

// renewBinding renews the member's signed-in connection to service now, unless
// a renewal already in progress does it first. A connection that is not signed
// in, or not usable, is left alone. It returns nil when there is a new token or
// nothing to do; mcp_binding_expired when the connection needs signing in
// again; connect_refresh_unavailable while backing off; otherwise why the
// server could not be reached, with the old token unchanged. Once a request is
// sent, canceling ctx does not stop the result being written.
func (a *App) renewBinding(ctx context.Context, s mcpService, member string) error {
	b, err := a.mcpReadBinding(ctx, s.ID, member)
	if err != nil || b.State != "authorized" || !signedIn(s, b) {
		return err
	}
	g, err := a.readGrant(ctx, b)
	if err != nil {
		return err
	}
	defer g.clear()
	return a.renewGrant(ctx, s, member, g.stamp, false)
}

func (a *App) renewGrant(ctx context.Context, s mcpService, member string, seen grantStamp, refused bool) error {
	release, err := a.mcp.renewLocks.LockCtx(ctx, s.ID+"|"+member)
	if err != nil {
		return err
	}
	defer release()
	ctx = context.WithoutCancel(ctx)
	b, err := a.mcpReadBinding(ctx, s.ID, member)
	if err != nil || b.State != "authorized" || !signedIn(s, b) {
		return err
	}
	g, err := a.readGrant(ctx, b)
	if err != nil {
		return err
	}
	defer g.clear()
	now := mcpNow()
	ended := g.accessExpires != 0 && g.accessExpires <= now
	switch {
	case g.stamp != seen:
		return nil
	case b.RefreshAttempts > 0 && !ended && !refused:
		return nil // unanswered once: the old token serves until it ends
	case b.RenewAfter > now && b.RenewAfter-now <= renewRetryAfter.Milliseconds():
		// A longer wait is the sweep's own pace and does not hold a call off.
		return mcpError{code: "connect_refresh_unavailable", retryAfterSec: int((b.RenewAfter-now)/1000) + 1}
	case len(g.refresh) == 0:
		if ended || refused {
			return a.markExpired(ctx, b)
		}
		return nil
	}
	if err := a.admitRenewal(ctx, s, b); err != nil {
		return err
	}
	client, err := a.boundClient(ctx, s, b)
	if err != nil {
		return err
	}
	defer clear(client.Secret)
	start := time.Now()
	next, err := a.requestToken(withMCPEgressActor(ctx, member, "oauth"), s, client, refreshParams(g.refresh))
	a.observeCredential(credentialPhaseRefresh, b, start, err)
	if err != nil {
		return a.renewFailed(ctx, s, b, ended, err)
	}
	if next.Refresh == "" {
		next.Refresh = string(g.refresh)
	}
	if next.GrantExpires == 0 {
		next.GrantExpires = g.grantExpires
	}
	return a.storeRenewal(ctx, s, b, g, client, next)
}

// admitRenewal refuses to renew for a recipient the member did not agree to.
func (a *App) admitRenewal(ctx context.Context, s mcpService, b mcpBinding) error {
	if s.AddonInstallID == "" {
		return nil
	}
	install, err := a.addons.getInstall(ctx, s.AddonInstallID)
	if err != nil {
		return err
	}
	manifest, err := install.manifest()
	if err != nil {
		return err
	}
	return a.admitRecipient(ctx, install, manifest, b)
}

// boundClient is the app a connection's token was issued to, with the endpoints
// recorded when it was.
func (a *App) boundClient(ctx context.Context, s mcpService, b mcpBinding) (oauthClient, error) {
	if b.AuthKind != "oauth" || s.AddonInstallID == "" {
		return a.serviceOAuthClient(s)
	}
	var none oauthClient
	required := mcpFailure("connect_app_required", "")
	agreed := agreedRecipient(b.Recipient).OAuth
	install, err := a.addons.getInstall(ctx, s.AddonInstallID)
	if err != nil {
		return none, err
	}
	manifest, err := install.manifest()
	if err != nil {
		return none, err
	}
	method, ok := oauthMethod(manifest, b.MethodID)
	if !ok || agreed == nil {
		return none, required
	}
	app, err := a.clientAppFor(ctx, b.Issuer, install, method)
	switch {
	case err == nil && app.ClientID == b.ClientID && app.TokenEndpoint == agreed.TokenEndpoint &&
		(!method.OAuth.Discover || app.RevocationEndpoint == agreed.RevocationURL):
		c := oauthClient{ClientID: app.ClientID, TokenURL: agreed.TokenEndpoint, Resource: agreed.Resource, Secret: app.ClientSecret,
			AuthMethod: clientAuthMethod(method.OAuth.ClientAuth, app.ClientSecret), Revocation: method.OAuth.Revocation, Generation: app.Generation}
		if method.OAuth.Discover {
			c.Revocation = agreed.revocation()
		}
		return c, nil
	case err != nil && mcpFailureCode(err) != "connect_app_required":
		return none, err
	}
	clear(app.ClientSecret)
	// A registration made automatically lives with the service.
	if !method.OAuth.Discover || s.Auth.ClientID != b.ClientID || s.Auth.Issuer != b.Issuer {
		return none, required
	}
	c, err := a.serviceOAuthClient(s)
	c.TokenURL, c.Resource, c.Revocation = agreed.TokenEndpoint, agreed.Resource, agreed.revocation()
	return c, err
}

// renewFailed applies the three ways a renewal can go wrong.
func (a *App) renewFailed(ctx context.Context, s mcpService, b mcpBinding, ended bool, cause error) error {
	outcome := renewOutcome(cause)
	if outcome == renewNotSent {
		if err := a.mcp.store.deferRenewal(ctx, b, b.RefreshAttempts, mcpNow()+renewRetryAfter.Milliseconds()); err != nil {
			return err
		}
		if ended {
			return mcpError{code: "connect_refresh_unavailable", retryAfterSec: int(renewRetryAfter.Seconds())}
		}
		return mcpNetworkFailure(cause)
	}
	release, err := a.mcp.bindingLocks.LockCtx(ctx, s.ID+"|"+b.Member)
	if err != nil {
		return err
	}
	defer release()
	// After an unanswered renewal this was the one retry.
	retried := b.RefreshAttempts > 0
	if outcome == renewUnanswered && !retried {
		err = a.mcp.store.deferRenewal(ctx, b, 1, 0)
		if err == nil {
			a.auditConnect(AuditMCPBindingRefreshFailed, b.Member, s.ID, map[string]any{"outcome": "unanswered"})
			err = mcpNetworkFailure(cause)
		}
		return err
	}
	reason, attempts := "rejected", 0
	if retried {
		reason, attempts = "renew_unknown", 2
	}
	if err := a.mcp.store.expireGrant(ctx, b, attempts); err != nil {
		if errors.Is(err, errBindingStateChanged) {
			return nil // the connection changed meanwhile; the caller reads it again
		}
		return err
	}
	a.mcp.upstream.dropSession(s.ID, b.Member)
	a.auditConnect(AuditMCPBindingRefreshFailed, b.Member, s.ID, map[string]any{"outcome": reason})
	a.notifyMCPChanged(ctx, []string{b.Member})
	return mcpFailure("mcp_binding_expired", "")
}

// storeRenewal writes the new token if the connection is still the one that was
// renewed; otherwise the token is given up.
func (a *App) storeRenewal(parent context.Context, s mcpService, b mcpBinding, g liveGrant, client oauthClient, next oauthGrant) error {
	ctx, cancel := context.WithTimeout(parent, renewWriteTimeout)
	defer cancel()
	handle := &grantHandle{service: s, member: b.Member, issuer: b.Issuer, account: b.Account, client: client,
		access: []byte(next.Access), refresh: []byte(next.Refresh)}
	defer clear(handle.access)
	defer clear(handle.refresh)
	// Not written for another reason: the connection may still stand, which only
	// a recorded issuer can tell.
	failed := func(err error) error {
		if handle.issuer != "" {
			a.releaseGrant(parent, handle)
		}
		return err
	}
	expires := next.deadline()
	var staged stagedSecret
	var sealed []byte
	var err error
	if g.stamp.item != "" {
		staged, err = a.mcp.vault.Stage(ctx, vaultKey{Scope: "member", ScopeID: b.Member, Subject: s.ID}, vaultMaterial{ExpiresAt: expires,
			OAuth: &ext.OAuthMaterial{AccessToken: handle.access, RefreshToken: handle.refresh,
				AccessExpiresAt: next.AccessExpires, GrantExpiresAt: next.GrantExpires}}, g.stamp.version)
	} else {
		// The old column keeps the access token's end on the row.
		expires = next.AccessExpires
		sealed, err = a.sealCredential(b, mcpCredential{AccessToken: next.Access, RefreshToken: next.Refresh})
	}
	if err != nil {
		return failed(err)
	}
	release, err := a.mcp.bindingLocks.LockCtx(ctx, s.ID+"|"+b.Member)
	if err != nil {
		return failed(err)
	}
	err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		if err := lockServiceRow(ctx, tx, s.ID); err != nil {
			return err
		}
		row, err := a.mcp.store.bindingForUpdate(ctx, tx, s.ID, b.Member)
		if err != nil {
			return err
		}
		if row.Stored != "authorized" || row.AuthEpoch != b.AuthEpoch || row.ItemID != b.ItemID || row.Recipient != b.Recipient ||
			g.stamp.item == "" && row.UpdatedAt != b.UpdatedAt {
			return errBindingStateChanged
		}
		if err := writeRenewed(ctx, tx, s.ID, b.Member, sealed, expires, next.GrantExpires); err != nil {
			return err
		}
		if staged.Commit != nil {
			return staged.Commit(tx)
		}
		return nil
	})
	release()
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errBindingStateChanged), errors.Is(err, sql.ErrNoRows), mcpFailureCode(err) == "conflict":
		a.releaseGrant(parent, handle)
		return nil
	}
	return failed(err)
}
