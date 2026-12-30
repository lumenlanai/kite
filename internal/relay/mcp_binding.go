package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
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
	dependencyLocks                            keylock.Keyed
	renewLocks                                 keylock.Keyed
	sweepMu                                    sync.Mutex // the two indexes below
	renewFailures                              map[string]int
	lastUsed                                   map[string]time.Time
	quota                                      mcpQuota
	resources                                  func() hostResources
	overview                                   opsOverviewCache
	catalog                                    opsCatalogCache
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

func (a *App) sealCredential(b mcpBinding, credential mcpCredential) ([]byte, error) {
	raw, err := json.Marshal(credential)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	return a.sealMCP(bindingMCPAAD(b.ServiceID, b.Member), string(raw))
}

// writeMCPCredential stores a credential on the row itself. after runs in the
// same transaction.
func (a *App) writeMCPCredential(ctx context.Context, service mcpService, b mcpBinding, credential mcpCredential, expiry int64, ref string, from []string, after ...func(*sql.Tx) error) error {
	var ct []byte
	if ref == "" {
		var err error
		if ct, err = a.sealCredential(b, credential); err != nil {
			return err
		}
	}
	expires := sql.NullInt64{Int64: expiry, Valid: expiry != 0}
	err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		// Changing the service's settings meanwhile does not matter here.
		if err := lockServiceRow(ctx, tx, service.ID); err != nil {
			return err
		}
		var err error
		if b.Stored == "" {
			now := mcpNow()
			fresh := mcpBinding{ServiceID: b.ServiceID, Member: b.Member, SecretCT: ct, ExpiresAt: expires,
				State: "authorized", CredentialRef: ref, CreatedAt: now, UpdatedAt: now}
			err = a.mcp.store.insertBinding(ctx, tx, fresh)
		} else {
			err = a.mcp.store.transitionBindingCredential(ctx, tx, b, from, "authorized", ct, expires, ref)
		}
		for _, step := range after {
			if err == nil {
				err = step(tx)
			}
		}
		return err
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
	credential := mcpCredential{AccessToken: token}
	if ref != "" {
		if len(ref) > 255 || strings.TrimSpace(ref) != ref {
			return mcpFailure("mcp_input_invalid", "credentialRef")
		}
		credential, err = a.useMCPCredential(a.opsCredentialContext(ctx, s, newOpsID(time.Now())), member, ref, s.ID)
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

// startOAuthBinding signs in to a self-hosted service. Its grant stays on the
// binding row; no row is written until the callback succeeds.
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
	existing, err := a.mcp.store.memberFlow(ctx, s.ID, member)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return view, err
	}
	aad := bindingMCPAAD(s.ID, member)
	if existing.Outcome == "" && existing.ExpiresAt > now && existing.ClientID == s.Auth.ClientID {
		if verifier, ok, legacy := a.openMCP(existing.VerifierCT, aad); ok && !legacy {
			link, err := a.authorizeURL(s, existing.State, verifier)
			return MCPBindingStart{Kind: "oauth", AuthorizeURL: link}, err
		}
	}
	flow := connectFlow{ServiceID: s.ID, Member: member, ID: "fl_" + newOpsID(time.Now())[3:], Issuer: s.Auth.Issuer,
		ClientID: s.Auth.ClientID, RedirectURI: a.mcpCallbackURL(), ExpiresAt: now + mcpOAuthFlowTTL.Milliseconds()}
	if flow.State, err = mcpOAuthRandom(); err != nil {
		return view, err
	}
	verifier, err := mcpOAuthRandom()
	if err != nil {
		return view, err
	}
	if flow.VerifierCT, err = a.sealMCP(aad, verifier); err != nil {
		return view, err
	}
	link, err := a.authorizeURL(s, flow.State, verifier)
	if err != nil {
		return view, err
	}
	err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		if err := a.mcp.store.lockServiceVersion(ctx, tx, s); err != nil {
			return err
		}
		return replaceFlow(ctx, tx, flow)
	})
	if err != nil {
		return view, a.translateBindingConflict(ctx, b, err)
	}
	a.notifyMCPChanged(ctx, []string{member})
	return MCPBindingStart{Kind: "oauth", AuthorizeURL: link}, nil
}

// exchangeServiceFlow finishes a self-hosted service's callback. A token that is
// not stored in the end is given up.
func (a *App) exchangeServiceFlow(ctx context.Context, s mcpService, flow connectFlow, params url.Values, answer oauthAnswer) (oauthAnswer, error) {
	fail := func(err error) (oauthAnswer, error) {
		answer.Outcome = flowFailed
		return answer, errors.Join(err, a.failFlow(ctx, flow, flowFailed, mcpFailureCode(err)))
	}
	client, err := a.serviceOAuthClient(s)
	if err != nil {
		return fail(err)
	}
	defer clear(client.Secret)
	redirect := flow.RedirectURI
	if redirect == "" { // a flow started before the upgrade
		redirect = a.mcpCallbackURL()
	}
	params.Set("redirect_uri", redirect)
	grant, err := a.requestToken(ctx, s, client, params)
	if err != nil {
		return fail(mcpInspectFailure(err))
	}
	handle := &grantHandle{service: s, member: flow.Member, issuer: flow.Issuer, client: client,
		access: []byte(grant.Access), refresh: []byte(grant.Refresh)}
	defer clear(handle.access)
	defer clear(handle.refresh)
	giveUp := func(err error) (oauthAnswer, error) {
		answer, err := fail(err)
		a.releaseGrant(ctx, handle)
		return answer, err
	}
	if _, err := a.mcpVisibleService(ctx, flow.Member, s.ID); err != nil {
		return giveUp(err)
	}
	release, err := a.mcp.bindingLocks.LockCtx(ctx, s.ID+"|"+flow.Member)
	if err != nil {
		return giveUp(err)
	}
	// Read under the lock: the connection may have been renewed meanwhile.
	current, err := a.mcpReadBinding(ctx, s.ID, flow.Member)
	if err != nil {
		release()
		return giveUp(err)
	}
	credential := mcpCredential{AccessToken: grant.Access, RefreshToken: grant.Refresh}
	err = a.writeMCPCredential(ctx, s, current, credential, grant.AccessExpires, "", []string{"pending", "authorized", "expired"}, func(tx *sql.Tx) error {
		current, err := flowForUpdate(ctx, tx, flow.State)
		if err != nil {
			return err
		}
		if current.Outcome != flowExchanging {
			return mcpFailure("mcp_oauth_flow_expired", "")
		}
		if err := setBindingIssuer(ctx, tx, s.ID, flow.Member, flow.Issuer, client.ClientID); err != nil {
			return err
		}
		return finishFlow(ctx, tx, flow.State, flowDone, "")
	})
	release()
	if err != nil {
		return giveUp(err)
	}
	answer.Outcome = flowDone
	a.auditConnect("mcp.binding.oauth", flow.Member, s.ID, map[string]any{"issuer": flow.Issuer})
	a.mcpBindingChanged(ctx, s, flow.Member)
	return answer, nil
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
	// A custody reference and its end date are kept: a renewal made in the
	// custody application brings the connection back.
	var expires sql.NullInt64
	if b.CredentialRef != "" {
		expires = b.ExpiresAt
	}
	err := a.mcp.store.transitionBindingCredential(ctx, a.mcp.store.db, b, []string{"authorized"}, "expired", nil, expires, b.CredentialRef)
	if err != nil {
		return a.translateBindingConflict(ctx, b, err)
	}
	a.mcp.upstream.dropSession(b.ServiceID, b.Member)
	a.notifyMCPChanged(ctx, []string{b.Member})
	return mcpFailure("mcp_binding_expired", "")
}

func (a *App) credentialFor(ctx context.Context, s mcpService, member string, rejectVersion int64) (mcpCredential, mcpBinding, error) {
	start := time.Now()
	c, b, err := a.resolveCredential(ctx, s, member, rejectVersion)
	// A shared credential and a service that needs none have no connection.
	if b.ServiceID != "" {
		a.observeCredentialUse(b, start, err)
	}
	return c, b, err
}

func (a *App) resolveCredential(ctx context.Context, s mcpService, member string, rejectVersion int64) (mcpCredential, mcpBinding, error) {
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
	if signedIn(s, b) {
		return a.grantCredential(ctx, s, b, rejectVersion)
	}
	c, err := a.openAuthorizedMCP(ctx, b)
	return c, b, err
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
		ctx = a.releaseContext(ctx, b)
		start := time.Now()
		cred, err := a.useMCPCredential(ctx, b.Member, b.CredentialRef, b.ServiceID)
		a.observeCredential(credentialPhaseRelease, b, start, err)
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
		start := time.Now()
		c, err := a.openHeldCredential(ctx, b)
		a.observeCredential(credentialPhaseRelease, b, start, err)
		return c, err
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

// releaseContext is where every read of a custody key passes: the shape comes
// from the method the connection was made with, the call id from the caller.
func (a *App) releaseContext(ctx context.Context, b mcpBinding) context.Context {
	use, _ := ext.OpsCredentialUseOf(ctx)
	if use.CallID == "" {
		// Callers name the call; custody refuses a read without one.
		return ctx
	}
	service, err := a.mcp.store.getService(ctx, b.ServiceID)
	if err != nil {
		return ctx
	}
	return a.secretCredentialContext(ctx, service, b.MethodID, use.CallID)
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

func (a *App) restoreAccess(ctx context.Context, id, member string) error {
	if err := a.mcp.store.deleteRevoked(ctx, id, member); err != nil {
		return err
	}
	a.mcp.upstream.dropSession(id, member)
	a.notifyMCPChanged(ctx, []string{member})
	return nil
}

func (a *App) mcpBindingChanged(ctx context.Context, s mcpService, member string) {
	if s.AddonInstallID != "" && a.notifyChannels != nil {
		a.notifyChannels.ClearBackoff(member, s.AddonInstallID)
	}
	if s.AddonInstallID != "" {
		if install, err := a.addons.getInstall(ctx, s.AddonInstallID); err == nil && install.InstalledBy == member {
			if err := a.queueBoundRemoteAddon(ctx, install, s); err != nil {
				a.log.Warn("unable to prepare the bound plugin", zap.String("install", install.ID), zap.Error(err))
			}
		}
		a.settleConnectCards(ctx, member, "", s.ID)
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
