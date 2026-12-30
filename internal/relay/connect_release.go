package relay

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"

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
		if !ok || legacy || !decoded || err != nil || c.AccessToken == "" && c.RefreshToken == "" {
			c.Ops.Close()
			return nil
		}
		h.access, h.refresh = []byte(c.AccessToken), []byte(c.RefreshToken)
		h.issuer = cmp.Or(h.issuer, s.Auth.Issuer)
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
func (a *App) endBinding(ctx context.Context, serviceID, member string, write func(*sql.Tx, mcpService, mcpBinding) error) (string, error) {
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
			err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error { return write(tx, s, b) })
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
	revoked, err := a.endBinding(ctx, service, member, func(tx *sql.Tx, s mcpService, b mcpBinding) error {
		if b.State == "revoked" {
			return mcpFailure("mcp_access_revoked", "")
		}
		// Lock order: install -> service -> binding -> subscription -> legacy.
		installID := ""
		if s.AddonInstallID != "" {
			var locked string
			err := tx.QueryRowContext(ctx, "SELECT id FROM addon_installs WHERE id=? FOR UPDATE", s.AddonInstallID).Scan(&locked)
			switch {
			case err == nil:
				if err := lockAddonService(ctx, tx, s.ID, s.AddonInstallID); err == nil {
					installID = s.AddonInstallID
				} else if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			case errors.Is(err, sql.ErrNoRows):
				// The plugin was removed meanwhile; no channel row remains.
			default:
				return err
			}
		}
		current, err := a.mcp.store.bindingForUpdate(ctx, tx, s.ID, member)
		found := !errors.Is(err, sql.ErrNoRows)
		if found && err != nil {
			return err
		}
		if err == nil {
			if current.Stored == "revoked" {
				return mcpFailure("mcp_access_revoked", "")
			}
			if b.Stored != "" && (current.Stored != b.Stored || current.UpdatedAt != b.UpdatedAt) {
				return errBindingStateChanged
			}
		} else if b.Stored != "" {
			return errBindingStateChanged
		}
		if b.Stored != "" {
			erase := b
			if found {
				erase = current
			}
			if err := a.mcp.store.deleteBinding(ctx, tx, erase, []string{"pending", "authorized", "expired"}); err != nil {
				return err
			}
		}
		if _, err := cancelFlows(ctx, tx, service, member, "", flowEndedByDisconnect); err != nil || b.Stored == "" {
			if err != nil {
				return err
			}
			if installID != "" {
				if err := disableNotifyChannelInTx(ctx, tx, member, installID); err != nil {
					return err
				}
			}
			return nil
		}
		if err := deleteGrantItem(ctx, tx, service, member); err != nil {
			return err
		}
		if installID != "" {
			if err := disableNotifyChannelInTx(ctx, tx, member, installID); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && a.notifyChannels != nil {
		if s, serviceErr := a.mcp.store.getService(context.WithoutCancel(ctx), service); serviceErr == nil && s.AddonInstallID != "" {
			a.notifyChannels.ClearBackoff(member, s.AddonInstallID)
		}
	}
	return revoked, err
}

func disableNotifyChannelInTx(ctx context.Context, tx *sql.Tx, member, installID string) error {
	if _, err := tx.ExecContext(ctx,
		"UPDATE addon_notify_subscriptions SET enabled=0, updated_at_ms=GREATEST(updated_at_ms+1, ?) WHERE owner=? AND install_id=?",
		mcpNow(), member, installID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		"UPDATE notify_outbound_channel SET migrated_install_id='user:disconnected' WHERE owner=? AND migrated_install_id=?",
		member, installID)
	return err
}

func (a *App) disconnectMCP(ctx context.Context, service, member string) error {
	_, err := a.disconnect(ctx, service, member)
	return err
}

func (a *App) revokeAccess(ctx context.Context, id, member, by string) error {
	revoked, err := a.endBinding(ctx, id, member, func(tx *sql.Tx, _ mcpService, _ mcpBinding) error {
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

// errConnectionMoved means a token was read from a connection that has changed
// since: it is read again before anything is deleted.
var errConnectionMoved = errors.New("connection changed since its token was read")

func sameConnection(x, y mcpBinding) bool {
	return x.Member == y.Member && x.Stored == y.Stored && x.UpdatedAt == y.UpdatedAt && x.AuthEpoch == y.AuthEpoch &&
		x.ItemID == y.ItemID && x.ItemGen == y.ItemGen
}

// removeWithGrants reads every member's token and then runs remove, which has
// to call unmoved once it has locked the service. A connection made or renewed
// in between is read again, so its token is released too.
func (a *App) removeWithGrants(ctx context.Context, s mcpService, remove func(unmoved func(*sql.Tx) error) error) error {
	for range 3 {
		bindings, err := a.mcp.store.serviceBindings(ctx, s.ID)
		if err != nil {
			return err
		}
		var held []*grantHandle
		for _, b := range bindings {
			if h := a.holdGrant(ctx, s, b); h != nil {
				held = append(held, h)
			}
		}
		err = remove(func(tx *sql.Tx) error {
			current, err := a.mcp.store.lockServiceBindings(ctx, tx, s.ID)
			if err == nil && !slices.EqualFunc(bindings, current, sameConnection) {
				err = errConnectionMoved
			}
			return err
		})
		if err == nil {
			a.releaseServiceGrants(context.WithoutCancel(ctx), held)
			return nil
		}
		for _, h := range held {
			h.clear()
		}
		if !errors.Is(err, errConnectionMoved) {
			return err
		}
	}
	return mcpFailure("conflict", "")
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
