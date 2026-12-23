package relay

import (
	"context"
	"database/sql"
	"errors"

	"go.uber.org/zap"
)

// Ending connections. Disconnecting, an administrator's revocation and
// uninstalling all delete locally first and then ask the server to drop the
// authorization; every place that gives up a token decides that the same way.

// grantHandle is what is needed to revoke a token after its rows are gone.
type grantHandle struct {
	service                 mcpService
	member, issuer, account string
	client                  oauthClient
	access, refresh         []byte
	ref                     string // the entry, empty for the old column
	unusable                bool   // the token or the app could not be read
}

func (h *grantHandle) clear() {
	if h != nil {
		clear(h.access)
		clear(h.refresh)
		clear(h.client.Secret)
	}
}

// holdGrant reads a connection's token before it is deleted. Nil when the
// connection is not a signed-in account.
func (a *App) holdGrant(ctx context.Context, s mcpService, b mcpBinding) *grantHandle {
	if b.AuthKind != "oauth" && !(b.ItemID == "" && len(b.SecretCT) != 0 && s.Auth.TokenURL != "") {
		return nil
	}
	h := &grantHandle{service: s, member: b.Member, issuer: b.Issuer, account: b.Account, ref: b.ItemID}
	if b.ItemID != "" {
		held, err := a.mcp.vault.Use(ctx, b)
		if err != nil || held.OAuth == nil {
			held.clear()
			h.unusable = true
			return h
		}
		clear(held.OAuth.ClientSecret)
		h.access, h.refresh = held.OAuth.AccessToken, held.OAuth.RefreshToken
	} else {
		text, ok, legacy := a.openMCP(b.SecretCT, bindingMCPAAD(b.ServiceID, b.Member))
		c, decoded, err := decodeStoredMCPCredential([]byte(text))
		if !ok || legacy || !decoded || err != nil || c.RefreshToken == "" {
			c.Ops.Close()
			return nil
		}
		h.access, h.refresh = []byte(c.AccessToken), []byte(c.RefreshToken)
	}
	client, err := a.boundClient(ctx, s, b)
	if err != nil {
		h.unusable = true
		return h
	}
	h.client = client
	return h
}

// releaseGrant revokes a token given up, unless a connection still standing may
// share its authorization.
func (a *App) releaseGrant(ctx context.Context, h *grantHandle) string {
	if h == nil {
		return remoteRevokedUnsupported
	}
	if h.issuer != "" {
		shared, err := a.mcp.store.grantShared(ctx, h.member, h.issuer, h.client.ClientID, h.account)
		if err != nil {
			return remoteRevokedFailed
		}
		if shared {
			return remoteRevokedKept
		}
	}
	if h.unusable {
		return remoteRevokedFailed
	}
	return a.revokeToken(ctx, h.service, h.client, h.access, h.refresh)
}

// dropCustody removes the entry from an edition's custody; the built-in vault's
// row already went with the connection.
func (a *App) dropCustody(ctx context.Context, service, member, ref string) {
	if ref == "" {
		return
	}
	if err := a.mcp.vault.Drop(ctx, vaultKey{Scope: "member", ScopeID: member, Subject: service}, ref); err != nil {
		a.log.Warn("unable to remove a stored authorization", zap.String("serviceId", service))
	}
}

// endBinding removes a connection under its lock and then releases its token.
// write does the deleting in the transaction.
func (a *App) endBinding(ctx context.Context, serviceID, member string, write func(*sql.Tx, mcpBinding) error) (string, error) {
	s, err := a.mcp.store.getService(ctx, serviceID)
	if errors.Is(err, sql.ErrNoRows) {
		s, err = mcpService{ID: serviceID}, nil
	}
	if err != nil {
		return "", err
	}
	for range 3 {
		b, err := a.mcpReadBinding(ctx, serviceID, member)
		if err != nil {
			return "", err
		}
		// Read the token outside the lock: custody may be across the network.
		var h *grantHandle
		if b.Stored != "" {
			h = a.holdGrant(ctx, s, b)
		}
		release, err := a.mcp.bindingLocks.LockCtx(ctx, serviceID+"|"+member)
		if err != nil {
			h.clear()
			return "", err
		}
		current, err := a.mcpReadBinding(ctx, serviceID, member)
		if err == nil && (current.Stored != b.Stored || current.UpdatedAt != b.UpdatedAt) {
			release()
			h.clear()
			continue
		}
		if err == nil {
			err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error { return write(tx, b) })
		}
		release()
		if err != nil {
			h.clear()
			return "", a.translateBindingConflict(ctx, b, err)
		}
		a.mcp.upstream.dropSession(serviceID, member)
		a.notifyMCPChanged(ctx, []string{member})
		after := context.WithoutCancel(ctx)
		revoked := a.releaseGrant(after, h)
		if b.AuthKind == "oauth" {
			a.dropCustody(after, serviceID, member, b.ItemID)
		}
		h.clear()
		return revoked, nil
	}
	return "", mcpFailure("conflict", "")
}

// disconnect removes the member's connection and any authorization in progress.
func (a *App) disconnect(ctx context.Context, service, member string) (string, error) {
	return a.endBinding(ctx, service, member, func(tx *sql.Tx, b mcpBinding) error {
		if b.State == "revoked" {
			return mcpFailure("mcp_access_revoked", "")
		}
		if _, err := cancelFlows(ctx, tx, service, member, "", flowEndedByDisconnect); err != nil {
			return err
		}
		if b.Stored == "" {
			return nil
		}
		if err := deleteGrantItem(ctx, tx, service, member); err != nil {
			return err
		}
		return a.mcp.store.deleteBinding(ctx, tx, b, []string{"pending", "authorized", "expired"})
	})
}

func (a *App) disconnectMCP(ctx context.Context, service, member string) error {
	_, err := a.disconnect(ctx, service, member)
	return err
}

func (a *App) revokeAccess(ctx context.Context, id, member, by string) error {
	revoked, err := a.endBinding(ctx, id, member, func(tx *sql.Tx, _ mcpBinding) error {
		if err := a.mcp.store.upsertRevoked(ctx, tx, id, member, by); err != nil {
			return err
		}
		if _, err := cancelFlows(ctx, tx, id, member, "", flowEndedByDisconnect); err != nil {
			return err
		}
		return deleteGrantItem(ctx, tx, id, member)
	})
	if err == nil {
		a.auditConnect("mcp.binding.revoke", by, id, map[string]any{"member": member, "remoteRevoked": revoked})
	}
	return err
}

// holdServiceGrants reads every member's token before a service is removed.
func (a *App) holdServiceGrants(ctx context.Context, s mcpService) ([]*grantHandle, error) {
	bindings, err := a.mcp.store.serviceBindings(ctx, s.ID)
	if err != nil {
		return nil, err
	}
	var out []*grantHandle
	for _, b := range bindings {
		if h := a.holdGrant(ctx, s, b); h != nil {
			out = append(out, h)
		}
	}
	return out, nil
}

// releaseServiceGrants runs after the removal committed, within one time limit
// for all members.
func (a *App) releaseServiceGrants(ctx context.Context, held []*grantHandle) {
	ctx, cancel := context.WithTimeout(ctx, oauthRevokeTimeout)
	defer cancel()
	for _, h := range held {
		a.releaseGrant(ctx, h)
		a.dropCustody(ctx, h.service.ID, h.member, h.ref)
		h.clear()
	}
}
