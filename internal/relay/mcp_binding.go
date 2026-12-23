package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"

	"github.com/lumenlanai/kite/internal/relay/opsredact"
	"github.com/lumenlanai/kite/kit/keylock"
)

const mcpOAuthFlowTTL = 10 * time.Minute

type mcpRuntime struct {
	store                                      mcpStore
	vault                                      connectVault
	upstream                                   *mcpUpstream
	bindingLocks, registrationLocks, decisions keylock.Keyed
	quota                                      mcpQuota
	resources                                  func() hostResources
	overview                                   opsOverviewCache
}

func (a *App) initMCP() {
	dialer := installedProvider[ext.MCPUpstreamDialer](a.plugins, nil)
	outbound := newMCPOutbound(a.cfg.mcpOutboundPolicy, a.cfg.mcpPrivateElsewhere, dialer)
	outbound.app = a
	external := installedProvider[ext.OAuthVault](a.plugins, nil) != nil
	a.mcp = &mcpRuntime{
		store:     mcpStore{db: a.sqlDB(), externalItems: external},
		quota:     mcpQuota{db: a.sqlDB()},
		resources: readHostResources,
		upstream:  &mcpUpstream{outbound: outbound},
	}
	a.mcp.vault = a.newConnectVault()
}

func (a *App) mcpEnabled() bool {
	return a.mcp != nil && a.mcp.store.db != nil && !a.cfg.mcpServicesOff
}

func (a *App) opsEnabled() bool {
	return a.mcpEnabled() && !a.cfg.opsOff
}

func mcpNow() int64 { return time.Now().UnixMilli() }

func (a *App) sealMCP(aad, plaintext string) ([]byte, error) {
	if a.box == nil {
		return nil, mcpFailure("mcp_vault_unavailable", "")
	}
	sealed, err := a.box.SealBound(aad, plaintext)
	if errors.Is(err, ErrSecretBoxDisabled) {
		return nil, mcpFailure("mcp_vault_unavailable", "")
	}
	return sealed, err
}

func (a *App) openMCP(ct []byte, aad string) (string, bool, bool) {
	if a.box == nil || len(ct) == 0 {
		return "", false, false
	}
	plain, legacy, ok := a.box.OpenBound(ct, aad)
	return plain, ok, legacy
}

func bindingMCPAAD(service, member string) string { return "mcp|" + service + "|" + member }

func validMCPToken(token string) bool {
	return token != "" && len(token) <= 16<<10 && !strings.ContainsFunc(token, func(r rune) bool {
		return r <= 0x20 || r >= 0x7f
	})
}

func mcpBindingAccess(s mcpService, b mcpBinding, now int64) string {
	switch {
	case b.State == "revoked":
		return "revoked"
	case s.AuthKind == "none":
		return "available"
	case b.State == "" || (b.State == "pending" && now-b.UpdatedAt >= mcpOAuthFlowTTL.Milliseconds()):
		return "unbound"
	default:
		return b.State
	}
}

func (a *App) mcpReadBinding(ctx context.Context, service, member string) (mcpBinding, error) {
	b, err := a.mcp.store.getBinding(ctx, service, member)
	if errors.Is(err, sql.ErrNoRows) {
		return mcpBinding{ServiceID: service, Member: member}, nil
	}
	if err != nil {
		return b, err
	}
	if b.State == "pending" && mcpNow()-b.UpdatedAt >= mcpOAuthFlowTTL.Milliseconds() {
		err = a.mcp.store.deleteBinding(ctx, a.mcp.store.db, b, []string{"pending"})
		if err == nil {
			a.mcp.upstream.dropSession(service, member)
		}
		if err == nil || errors.Is(err, errBindingStateChanged) {
			next, err := a.mcp.store.getBinding(ctx, service, member)
			if errors.Is(err, sql.ErrNoRows) {
				return mcpBinding{ServiceID: service, Member: member}, nil
			}
			return next, err
		}
	}
	return b, err
}

func (a *App) translateBindingConflict(ctx context.Context, before mcpBinding, err error) error {
	if !errors.Is(err, errBindingStateChanged) && !mcpDuplicate(err) {
		return err
	}
	current, readErr := a.mcpReadBinding(ctx, before.ServiceID, before.Member)
	if readErr != nil {
		return readErr
	}
	switch current.State {
	case "revoked":
		return mcpFailure("mcp_access_revoked", "")
	case "expired":
		return mcpFailure("mcp_binding_expired", "")
	default:
		return mcpFailure("mcp_binding_required", "")
	}
}

func (a *App) writeMCPCredential(ctx context.Context, service mcpService, b mcpBinding, credential mcpCredential, expiry int64, ref string, from []string) error {
	var ct []byte
	if ref == "" {
		raw, err := json.Marshal(credential)
		if err != nil {
			return err
		}
		ct, err = a.sealMCP(bindingMCPAAD(b.ServiceID, b.Member), string(raw))
		if err != nil {
			return err
		}
	}
	expires := sql.NullInt64{Int64: expiry, Valid: expiry != 0}
	err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		if err := a.mcp.store.lockServiceVersion(ctx, tx, service); err != nil {
			return err
		}
		if b.Stored == "" {
			now := mcpNow()
			fresh := mcpBinding{ServiceID: b.ServiceID, Member: b.Member, SecretCT: ct, ExpiresAt: expires,
				State: "authorized", CredentialRef: ref, CreatedAt: now, UpdatedAt: now}
			return a.mcp.store.insertBinding(ctx, tx, fresh)
		}
		return a.mcp.store.transitionBindingCredential(ctx, tx, b, from, "authorized", ct, expires, ref)
	})
	if err != nil {
		return a.translateBindingConflict(ctx, b, err)
	}
	a.mcp.upstream.dropSession(b.ServiceID, b.Member)
	return nil
}

func (a *App) bindToken(ctx context.Context, s mcpService, member, token, ref string) error {
	if s.AuthKind != "token" || (token == "") == (ref == "") || token != "" && !validMCPToken(token) {
		return mcpFailure("mcp_input_invalid", "token")
	}
	if s.AddonInstallID != "" {
		return a.connectPastedToken(ctx, s, member, token, ref)
	}
	b, err := a.mcpReadBinding(ctx, s.ID, member)
	if err != nil {
		return err
	}
	if b.State == "revoked" {
		return mcpFailure("mcp_access_revoked", "")
	}
	if b.State == "pending" {
		return mcpFailure("mcp_binding_required", "")
	}
	credential := mcpCredential{AccessToken: token}
	if ref != "" {
		if len(ref) > 255 || strings.TrimSpace(ref) != ref {
			return mcpFailure("mcp_input_invalid", "credentialRef")
		}
		credential, err = a.useMCPCredential(ctx, member, ref, s.ID)
		if errors.Is(err, ext.ErrMCPCredentialGone) {
			return mcpFailure("mcp_credential_not_found", "credentialRef")
		}
		if err != nil {
			return err
		}
	}
	defer credential.Ops.Close()
	probeCtx := withMCPEgressActor(ctx, member, "check")
	_, err = a.mcp.upstream.initialize(probeCtx, s, credential)
	if err != nil {
		if mcpUpstreamStatus(err, http.StatusUnauthorized) || mcpUpstreamStatus(err, http.StatusForbidden) {
			return mcpFailure("mcp_binding_invalid", "token")
		}
		if s.EgressMachineID != "" {
			code, state := egressErrorCode(err, false)
			var rejected mcpError
			if errors.As(err, &rejected) {
				return rejected
			}
			return mcpError{code: code, machineState: state}
		}
		return mcpInspectFailure(err)
	}
	if err := a.writeMCPCredential(ctx, s, b, credential, 0, ref, []string{"authorized", "expired"}); err != nil {
		return err
	}
	a.mcpBindingChanged(ctx, s, member)
	return nil
}

func (a *App) probeAddonBinding(ctx context.Context, service mcpService, member string, credential mcpCredential) error {
	install, err := a.addons.getInstall(ctx, service.AddonInstallID)
	if err != nil {
		return err
	}
	if install.State == "revoked" {
		return addonProblem{Code: "plugin_revoked", AvailableVersion: install.AvailableVersion.String}
	}
	manifest, err := install.manifest()
	if err != nil {
		return err
	}
	for _, server := range manifest.Servers {
		if server.URL == "" {
			continue
		}
		prepared, outgoing, err := a.addonRemoteService(ctx, install, service, manifest, server, member, credential)
		if err != nil {
			return err
		}
		if _, err := a.mcp.upstream.initialize(ctx, prepared, outgoing); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) startOAuthBinding(ctx context.Context, s mcpService, member string) (MCPBindingStart, error) {
	var view MCPBindingStart
	if len(s.Auth.EgressPendingHosts) != 0 {
		return view, mcpFailure("mcp_machine_egress_denied", "egressHosts")
	}
	if err := a.checkMCPEgress(ctx, s, false); err != nil {
		return view, err
	}
	if s.AuthKind != "oauth" || a.cfg.WebAppBaseURL == "" {
		return view, mcpFailure("mcp_input_invalid", "auth.kind")
	}
	release, err := a.mcp.bindingLocks.LockCtx(ctx, s.ID+"|"+member)
	if err != nil {
		return view, err
	}
	defer release()
	b, err := a.mcpReadBinding(ctx, s.ID, member)
	if err != nil {
		return view, err
	}
	if b.State == "revoked" {
		return view, mcpFailure("mcp_access_revoked", "")
	}
	if mcpClientSecretRequired(s) {
		return view, mcpFailure("mcp_input_invalid", "oauthClientSecret")
	}
	now := mcpNow()
	existing, err := a.mcp.store.pendingOAuthFlow(ctx, s.ID, member)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return view, err
	}
	if existing.ExpiresAt > now {
		verifier, ok, legacy := a.openMCP(existing.VerifierCT, bindingMCPAAD(s.ID, member))
		if !ok || legacy {
			return view, mcpFailure("mcp_oauth_flow_expired", "")
		}
		link, err := a.authorizeURL(s, existing.State, verifier)
		return MCPBindingStart{Kind: "oauth", AuthorizeURL: link}, err
	}
	state, err := mcpOAuthRandom()
	if err != nil {
		return view, err
	}
	verifier, err := mcpOAuthRandom()
	if err != nil {
		return view, err
	}
	encrypted, err := a.sealMCP(bindingMCPAAD(s.ID, member), verifier)
	if err != nil {
		return view, err
	}
	link, err := a.authorizeURL(s, state, verifier)
	if err != nil {
		return view, err
	}
	flow := mcpOAuthFlow{State: state, ServiceID: s.ID, Member: member, VerifierCT: encrypted, ExpiresAt: now + mcpOAuthFlowTTL.Milliseconds()}
	err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		if err := a.mcp.store.lockServiceVersion(ctx, tx, s); err != nil {
			return err
		}
		switch b.State {
		case "":
			fresh := mcpBinding{ServiceID: s.ID, Member: member, State: "pending", CreatedAt: now, UpdatedAt: now}
			if err := a.mcp.store.insertBinding(ctx, tx, fresh); err != nil {
				return err
			}
		case "expired", "pending":
			if err := a.mcp.store.transitionBinding(ctx, tx, b, []string{b.State}, "pending", nil, sql.NullInt64{}); err != nil {
				return err
			}
		case "authorized":
			current, err := a.mcp.store.bindingForUpdate(ctx, tx, s.ID, member)
			if err != nil {
				return err
			}
			if current.State != b.State || current.UpdatedAt != b.UpdatedAt {
				return errBindingStateChanged
			}
		}
		return a.mcp.store.putOAuthFlow(ctx, tx, flow, now)
	})
	if err != nil {
		return view, a.translateBindingConflict(ctx, b, err)
	}
	if b.State != "authorized" {
		a.mcp.upstream.dropSession(s.ID, member)
		a.notifyMCPChanged(ctx, []string{member})
	}
	return MCPBindingStart{Kind: "oauth", AuthorizeURL: link}, nil
}

func (a *App) finishMCPOAuth(ctx context.Context, actor string, input MCPOAuthInput) (mcpService, error) {
	if input.State == "" || len(input.State) > 64 || input.Code == "" || len(input.Code) > 16<<10 {
		return mcpService{}, mcpFailure("mcp_input_invalid", "state")
	}
	flow, err := a.mcp.store.takeOAuthFlow(ctx, input.State, actor)
	if errors.Is(err, sql.ErrNoRows) {
		return mcpService{}, mcpFailure("mcp_oauth_flow_expired", "")
	}
	if err != nil {
		return mcpService{}, err
	}
	s, err := a.mcpVisibleService(ctx, actor, flow.ServiceID)
	if err != nil {
		return s, err
	}
	b, err := a.mcpReadBinding(ctx, s.ID, actor)
	if err != nil {
		return s, err
	}
	if b.State == "revoked" {
		return s, mcpFailure("mcp_access_revoked", "")
	}
	if flow.ExpiresAt <= mcpNow() || b.State == "" || s.AuthKind != "oauth" {
		return s, mcpFailure("mcp_oauth_flow_expired", "")
	}
	verifier, ok, legacy := a.openMCP(flow.VerifierCT, bindingMCPAAD(s.ID, actor))
	if !ok || legacy {
		return s, mcpFailure("mcp_oauth_flow_expired", "")
	}
	credential, expiry, err := a.completeOAuth(withMCPEgressActor(ctx, actor, "oauth"), s, input.Code, verifier)
	if err != nil {
		return s, mcpInspectFailure(err)
	}
	if _, err := a.mcpVisibleService(ctx, actor, s.ID); err != nil {
		return s, err
	}
	if err := a.writeMCPCredential(ctx, s, b, credential, expiry, "", []string{"pending", "authorized", "expired"}); err != nil {
		return s, err
	}
	a.mcpBindingChanged(ctx, s, actor)
	return s, nil
}

// markExpired records that a credential no longer works. For a referenced item
// only this connection's read of it is marked; the item and others stay usable.
func (a *App) markExpired(ctx context.Context, b mcpBinding) error {
	if b.ItemID != "" {
		if err := a.mcp.store.rejectHeld(ctx, b); err != nil {
			return err
		}
		a.mcp.upstream.dropSession(b.ServiceID, b.Member)
		a.notifyMCPChanged(ctx, []string{b.Member})
		return mcpFailure("mcp_binding_expired", "")
	}
	err := a.mcp.store.transitionBinding(ctx, a.mcp.store.db, b, []string{"authorized"}, "expired", nil, sql.NullInt64{})
	if err != nil {
		return a.translateBindingConflict(ctx, b, err)
	}
	a.mcp.upstream.dropSession(b.ServiceID, b.Member)
	a.notifyMCPChanged(ctx, []string{b.Member})
	return mcpFailure("mcp_binding_expired", "")
}

func (a *App) credentialFor(ctx context.Context, s mcpService, member string, rejectVersion int64) (mcpCredential, mcpBinding, error) {
	if s.AuthKind == "none" {
		return mcpCredential{}, mcpBinding{}, nil
	}
	b, err := a.mcpReadBinding(ctx, s.ID, member)
	if err != nil {
		return mcpCredential{}, b, err
	}
	if a.opsEnabled() && s.CatalogID != "" && s.Scope != "user" && b.State != "revoked" {
		if variant := a.opsEdition(); variant != nil {
			shared, err := variant.HasSharedCredential(ctx, s.ID)
			if err != nil {
				return mcpCredential{}, b, err
			}
			if shared {
				credential, err := variant.SharedCredential(ctx, s.ID)
				return mcpCredential{Ops: credential}, mcpBinding{}, err
			}
		}
	}
	if s.AuthKind != "oauth" || !mcpRefreshNeeded(b, rejectVersion) {
		c, err := a.openAuthorizedMCP(ctx, b)
		return c, b, err
	}
	release, err := a.mcp.bindingLocks.LockCtx(ctx, s.ID+"|"+member)
	if err != nil {
		return mcpCredential{}, b, err
	}
	defer release()
	b, err = a.mcpReadBinding(ctx, s.ID, member)
	if err != nil {
		return mcpCredential{}, b, err
	}
	c, err := a.openAuthorizedMCP(ctx, b)
	if err != nil || !mcpRefreshNeeded(b, rejectVersion) {
		return c, b, err
	}
	fresh, expiry, err := a.refreshOAuth(ctx, s, c)
	if err != nil {
		var upstream *mcpUpstreamError
		if errors.As(err, &upstream) && (upstream.status == http.StatusUnauthorized ||
			upstream.status == http.StatusBadRequest && upstream.oauthCode == "invalid_grant") {
			return mcpCredential{}, b, a.markExpired(ctx, b)
		}
		return mcpCredential{}, b, mcpNetworkFailure(err)
	}
	if err = a.writeMCPCredential(ctx, s, b, fresh, expiry, "", []string{"authorized"}); err != nil {
		return mcpCredential{}, b, err
	}
	b, err = a.mcpReadBinding(ctx, s.ID, member)
	if err != nil {
		return mcpCredential{}, b, err
	}
	c, err = a.openAuthorizedMCP(ctx, b)
	return c, b, err
}

func mcpRefreshNeeded(b mcpBinding, rejectVersion int64) bool {
	return b.State == "authorized" && (rejectVersion != 0 && b.UpdatedAt == rejectVersion ||
		b.ExpiresAt.Valid && b.ExpiresAt.Int64 <= mcpNow()+60_000)
}

func (a *App) openAuthorizedMCP(ctx context.Context, b mcpBinding) (mcpCredential, error) {
	var c mcpCredential
	switch b.State {
	case "revoked":
		return c, mcpFailure("mcp_access_revoked", "")
	case "expired":
		return c, mcpFailure("mcp_binding_expired", "")
	case "authorized":
	default:
		return c, mcpFailure("mcp_binding_required", "")
	}
	if b.CredentialRef != "" {
		cred, err := a.useMCPCredential(ctx, b.Member, b.CredentialRef, b.ServiceID)
		if errors.Is(err, ext.ErrMCPCredentialGone) {
			err = a.markExpired(ctx, b)
			if use, ok := ext.OpsCredentialUseOf(ctx); ok && use.Spec.Type != "" && mcpFailureCode(err) == "mcp_binding_expired" {
				err = mcpFailure("mcp_credential_gone", "")
			}
		}
		cred.method = b.MethodID
		return cred, err
	}
	// compat: T-27 (scripts/guards/transitions.md) — the old column wins.
	if len(b.SecretCT) == 0 && b.ItemID != "" {
		return a.openHeldCredential(ctx, b)
	}
	text, ok, legacy := a.openMCP(b.SecretCT, bindingMCPAAD(b.ServiceID, b.Member))
	if ok && !legacy {
		data := []byte(text)
		defer clear(data)
		if decoded, decodedOK, err := decodeStoredMCPCredential(data); decodedOK || err != nil {
			decoded.method = b.MethodID
			return decoded, err
		}
	}
	return mcpCredential{}, a.markExpired(ctx, b)
}

// openHeldCredential reads the referenced item. The caller has checked State.
func (a *App) openHeldCredential(ctx context.Context, b mcpBinding) (mcpCredential, error) {
	held, err := a.mcp.vault.Use(ctx, b)
	if err != nil {
		return mcpCredential{}, err
	}
	defer held.clear()
	if held.OAuth != nil {
		return mcpCredential{AccessToken: string(held.OAuth.AccessToken), method: b.MethodID}, nil
	}
	credential, err := ext.NewOpsCredential(held.Fields)
	if err != nil {
		return mcpCredential{}, mcpFailure("vault_key_unavailable", "")
	}
	return mcpCredential{Ops: credential, method: b.MethodID}, nil
}

func decodeStoredMCPCredential(data []byte) (mcpCredential, bool, error) {
	var envelope struct {
		Version int               `json:"v"`
		Fields  map[string]string `json:"fields"`
		Token   string            `json:"token"`
		mcpCredential
	}
	if json.Unmarshal(data, &envelope) != nil {
		return mcpCredential{}, false, nil
	}
	switch envelope.Version {
	case 0:
		if envelope.AccessToken == "" {
			envelope.AccessToken = envelope.Token
		}
		return envelope.mcpCredential, validMCPToken(envelope.AccessToken), nil
	case 2:
		if len(envelope.Fields) == 0 {
			return mcpCredential{}, false, nil
		}
		fields := make(map[string][]byte, len(envelope.Fields))
		defer func() {
			for _, value := range fields {
				clear(value)
			}
		}()
		for key, value := range envelope.Fields {
			if !validMCPToken(value) {
				return mcpCredential{}, false, nil
			}
			fields[key] = []byte(value)
		}
		credential, err := ext.NewOpsCredential(fields)
		if err != nil {
			return mcpCredential{}, false, mcpFailure("mcp_vault_unreachable", "")
		}
		return mcpCredential{Ops: credential}, true, nil
	default:
		return mcpCredential{}, false, nil
	}
}

func (a *App) useMCPCredential(ctx context.Context, member, ref, service string) (mcpCredential, error) {
	vault := a.mcpCredentialVault()
	if vault == nil {
		return mcpCredential{}, mcpFailure("mcp_vault_unreachable", "")
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	secret, err := vault.UseMCPCredential(callCtx, member, ref, service)
	defer clear(secret)
	if errors.Is(err, ext.ErrMCPCredentialGone) {
		return mcpCredential{}, ext.ErrMCPCredentialGone
	}
	if errors.Is(err, ext.ErrOpsCredentialUnusable) {
		return mcpCredential{}, ext.ErrOpsCredentialUnusable
	}
	var needsYou ext.OpsNeedsYou
	if errors.As(err, &needsYou) {
		return mcpCredential{}, needsYou
	}
	if errors.Is(err, ext.ErrOpsNeedsPresence) {
		return mcpCredential{}, mcpFailure("ops_needs_presence", "")
	}
	if err == nil && json.Valid(secret) {
		if credential, ok, _ := decodeStoredMCPCredential(secret); ok && credential.Ops != nil {
			return credential, nil
		}
	}
	if use, ops := ext.OpsCredentialUseOf(ctx); ops && use.Spec.Type != "" {
		return mcpCredential{}, mcpFailure("mcp_vault_unreachable", "")
	}
	if err != nil || !validMCPToken(string(secret)) {
		return mcpCredential{}, mcpFailure("mcp_vault_unreachable", "")
	}
	return mcpCredential{AccessToken: string(secret)}, nil
}

func (a *App) revokeAccess(ctx context.Context, id, member, by string) error {
	if err := a.mcp.store.upsertRevoked(ctx, id, member, by); err != nil {
		return err
	}
	a.mcp.upstream.dropSession(id, member)
	a.notifyMCPChanged(ctx, []string{member})
	return nil
}

func (a *App) restoreAccess(ctx context.Context, id, member string) error {
	if err := a.mcp.store.deleteRevoked(ctx, id, member); err != nil {
		return err
	}
	a.mcp.upstream.dropSession(id, member)
	a.notifyMCPChanged(ctx, []string{member})
	return nil
}

func (a *App) disconnectMCP(ctx context.Context, service, member string) error {
	b, err := a.mcpReadBinding(ctx, service, member)
	if err != nil {
		return err
	}
	if b.Stored == "" {
		return nil
	}
	if b.State == "revoked" {
		return mcpFailure("mcp_access_revoked", "")
	}
	err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		err := a.mcp.store.deleteBinding(ctx, tx, b, []string{"pending", "authorized", "expired"})
		if err != nil {
			return err
		}
		return a.mcp.store.deleteMemberOAuthFlow(ctx, tx, service, member)
	})
	if err != nil {
		return a.translateBindingConflict(ctx, b, err)
	}
	a.mcp.upstream.dropSession(service, member)
	a.notifyMCPChanged(ctx, []string{member})
	return nil
}

func (a *App) mcpBindingChanged(ctx context.Context, s mcpService, member string) {
	if s.AddonInstallID != "" {
		if install, err := a.addons.getInstall(ctx, s.AddonInstallID); err == nil && install.InstalledBy == member {
			if err := a.queueBoundRemoteAddon(ctx, install, s); err != nil {
				a.log.Warn("unable to prepare the bound plugin", zap.String("install", install.ID), zap.Error(err))
			}
		}
	} else if s.CatalogNeedsBinding {
		_ = a.refreshServiceCatalog(ctx, s, member)
	}
	a.notifyMCPChanged(ctx, []string{member})
}

func mcpClientSecretRequired(s mcpService) bool {
	return s.AuthKind == "oauth" && s.Auth.ClientAuthMethod != "none" && len(s.ClientSecretCT) == 0
}

func redactCredential(v any, credential mcpCredential) any {
	return opsredact.Redact(v, false, credential.redactionFields()...)
}
