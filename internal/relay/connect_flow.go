package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"

	"github.com/lumenlanai/kite/internal/relay/addon"
)

// Signing in to an account for a plugin: start, cancel and the callback.

// authorization is everything a new flow is bound to.
type authorization struct {
	client    oauthClient
	issuer    string
	authorize string
	scope     string   // what the request asks for
	required  []string // the manifest's scopes, all of which must be granted
	params    map[string]string
	recipient connectRecipient
	// The answer has to name the issuer.
	issRequired bool
}

func oauthMethod(manifest *addon.Manifest, id string) (addon.ConnectMethod, bool) {
	methods := manifest.ConnectMethods()
	i := slices.IndexFunc(methods, func(m addon.ConnectMethod) bool { return m.ID == id && m.Type == "oauth" && m.OAuth != nil })
	if i < 0 {
		return addon.ConnectMethod{}, false
	}
	return methods[i], true
}

// oauthAvailable reports whether this deployment can keep a grant. An edition
// that keeps keys elsewhere has to keep grants too; nothing falls back.
func (a *App) oauthAvailable() bool {
	return a.cfg.WebAppBaseURL != "" && (a.mcpCredentialVault() == nil || installedProvider[ext.OAuthVault](a.plugins, nil) != nil)
}

func (a *App) declaredAuthorization(ctx context.Context, t connectTarget) (authorization, error) {
	o := t.method.OAuth
	app, err := a.clientAppFor(ctx, o.Issuer, t.install, t.method)
	if err != nil {
		return authorization{}, err
	}
	plan := authorization{issuer: o.Issuer, authorize: o.AuthorizationEndpoint, params: o.AuthorizeParams, issRequired: o.IssParameter,
		recipient: recipientOf(t.install, t.manifest, t.method),
		client: oauthClient{ClientID: app.ClientID, TokenURL: app.TokenEndpoint, Secret: app.ClientSecret,
			AuthMethod: clientAuthMethod(o.ClientAuth, app.ClientSecret), Revocation: o.Revocation, Generation: app.Generation}}
	plan.required = oauthScopes(t.method)
	plan.scope = strings.Join(plan.required, " ")
	return plan, nil
}

// discoveredAuthorization asks the remote service who authorizes it, and uses
// an app registered by hand or registers one.
func (a *App) discoveredAuthorization(ctx context.Context, t connectTarget) (authorization, error) {
	var plan authorization
	s, err := a.discoverService(ctx, t)
	if err != nil {
		return plan, err
	}
	issuer, redirect := s.Auth.Issuer, a.issuerCallbackURL(s.Auth.Issuer)
	release, err := a.mcp.registrationLocks.LockCtx(ctx, issuer)
	if err != nil {
		return plan, err
	}
	defer release()
	app, err := a.clientAppFor(ctx, issuer, t.install, t.method)
	switch {
	case err == nil && (app.TokenEndpoint != s.Auth.TokenURL || s.Auth.RevocationURL != "" && app.RevocationEndpoint != s.Auth.RevocationURL):
		// The secret goes only to the endpoints it was registered with.
		clear(app.ClientSecret)
		return plan, mcpFailure("connect_app_required", "")
	case err == nil:
		plan.client = oauthClient{ClientID: app.ClientID, Secret: app.ClientSecret, Generation: app.Generation,
			AuthMethod: clientAuthMethod("", app.ClientSecret)}
		s.Auth.RevocationURL = app.RevocationEndpoint
	case mcpFailureCode(err) != "connect_app_required":
		return plan, err
	default:
		// Read under the lock: another member may just have registered one.
		current, err := a.mcp.store.getService(ctx, s.ID)
		if err != nil {
			return plan, err
		}
		if plan.client, err = a.dynamicClient(ctx, &s, current, redirect); err != nil {
			return plan, err
		}
	}
	plan.client.TokenURL, plan.client.Resource = s.Auth.TokenURL, s.Auth.Resource
	if s.Auth.RevocationURL != "" {
		plan.client.Revocation = &addon.ConnectRevocation{Type: "rfc7009", URL: s.Auth.RevocationURL}
	}
	plan.issuer, plan.authorize, plan.scope = issuer, s.Auth.AuthorizationURL, s.Auth.OAuthScope
	if plan.required = oauthScopes(t.method); len(plan.required) != 0 {
		plan.scope = strings.Join(plan.required, " ")
	}
	plan.issRequired = s.Auth.IssParameter || t.method.OAuth.IssParameter
	plan.recipient = recipientOf(t.install, t.manifest, t.method)
	return plan, nil
}

// discoverService reads who authorizes the plugin's remote service.
func (a *App) discoverService(ctx context.Context, t connectTarget) (mcpService, error) {
	s := t.service
	for _, name := range slices.Sorted(maps.Keys(t.manifest.Servers)) {
		if server := t.manifest.Servers[name]; server.URL != "" {
			s.Endpoint, s.addonHeaders, s.addonHosts = server.URL, server.Headers, t.manifest.Hosts
			break
		}
	}
	s.ClientSecretCT = nil
	_, err := a.mcp.upstream.initialize(ctx, s, mcpCredential{})
	err = a.discoverOAuth(ctx, &s, resourceMetadataURL(err))
	return s, err
}

// dynamicClient reuses the service's registration for the same callback, or
// makes one, and records what discovery found. current is the service as stored.
func (a *App) dynamicClient(ctx context.Context, s *mcpService, current mcpService, redirect string) (oauthClient, error) {
	hash, stored := opsDigest([]byte(s.Auth.Issuer), []byte(redirect)), current.Auth
	if stored.RegistrationHash == hash && stored.ClientID != "" {
		s.Auth.ClientID, s.Auth.ClientAuthMethod, s.ClientSecretCT = stored.ClientID, stored.ClientAuthMethod, current.ClientSecretCT
	} else {
		// An edition that keeps keys elsewhere has nowhere to put the secret.
		if s.Auth.RegistrationURL != "" && s.Auth.ClientAuthMethod != "none" && a.mcpCredentialVault() != nil {
			return oauthClient{}, mcpFailure("connect_method_unavailable", "")
		}
		s.Auth.ClientID = ""
		if err := a.registerDynamicClient(ctx, s, redirect); err != nil {
			// Without registration on either side, someone has to register one.
			if code := mcpFailureCode(err); code == "mcp_input_invalid" || code == "mcp_auth_kind_unsupported" {
				err = mcpFailure("connect_app_required", "")
			}
			return oauthClient{}, err
		}
	}
	if len(s.ClientSecretCT) != 0 && a.mcpCredentialVault() != nil {
		return oauthClient{}, mcpFailure("connect_method_unavailable", "")
	}
	s.Auth.RegistrationHash = hash
	auth, err := json.Marshal(s.Auth)
	if err != nil {
		return oauthClient{}, err
	}
	if err := a.mcp.store.saveServiceAuth(ctx, s.ID, auth, s.ClientSecretCT); err != nil {
		return oauthClient{}, err
	}
	return a.serviceOAuthClient(*s)
}

func (a *App) authorizationLink(plan authorization, state, verifier, redirect string) (string, error) {
	auth, err := url.Parse(plan.authorize)
	if err != nil || !mcpHTTPURL(auth) {
		return "", mcpFailure("mcp_auth_url_invalid", "")
	}
	query := auth.Query()
	for key, value := range plan.params {
		query.Set(key, value)
	}
	query.Set("response_type", "code")
	query.Set("client_id", plan.client.ClientID)
	query.Set("redirect_uri", redirect)
	query.Set("state", state)
	query.Set("code_challenge_method", "S256")
	query.Set("code_challenge", pkceChallenge(verifier))
	if plan.client.Resource != "" {
		query.Set("resource", plan.client.Resource)
	}
	if plan.scope != "" {
		query.Set("scope", plan.scope)
	}
	auth.RawQuery = query.Encode()
	return auth.String(), nil
}

// startConnection returns the address the member signs in at. A waiting flow
// with nothing changed keeps its address; anything else is replaced.
func (a *App) startConnection(ctx context.Context, t connectTarget) (string, error) {
	if !a.oauthAvailable() {
		return "", mcpFailure("connect_method_unavailable", "")
	}
	current, err := a.mcpReadBinding(ctx, t.service.ID, t.actor)
	if err != nil {
		return "", err
	}
	if current.State == "revoked" {
		return "", mcpFailure("mcp_access_revoked", "")
	}
	ctx = withMCPEgressActor(ctx, t.actor, "oauth")
	var plan authorization
	if t.method.OAuth.Discover {
		plan, err = a.discoveredAuthorization(ctx, t)
	} else {
		plan, err = a.declaredAuthorization(ctx, t)
	}
	if err != nil {
		return "", err
	}
	defer clear(plan.client.Secret)
	agreed := plan.recipient.signedInAt(plan.issuer, plan.client)
	agreed.OAuth.IssRequired = plan.issRequired
	recipient, err := json.Marshal(agreed)
	if err != nil {
		return "", err
	}
	release, err := a.mcp.bindingLocks.LockCtx(ctx, t.service.ID+"|"+t.actor)
	if err != nil {
		return "", err
	}
	defer release()
	flow := connectFlow{ServiceID: t.service.ID, Member: t.actor, ID: "fl_" + newOpsID(time.Now())[3:], MethodID: t.method.ID,
		Issuer: plan.issuer, ClientID: plan.client.ClientID, AppGeneration: plan.client.Generation,
		RedirectURI: a.issuerCallbackURL(plan.issuer), Recipient: string(recipient), Scopes: strings.Join(plan.required, " "),
		ExpiresAt: mcpNow() + mcpOAuthFlowTTL.Milliseconds()}
	aad := bindingMCPAAD(t.service.ID, t.actor)
	existing, err := a.mcp.store.memberFlow(ctx, t.service.ID, t.actor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if existing.Outcome == "" && existing.ExpiresAt > mcpNow() && existing.MethodID == flow.MethodID && existing.Recipient == flow.Recipient &&
		existing.ClientID == flow.ClientID && existing.AppGeneration == flow.AppGeneration && existing.RedirectURI == flow.RedirectURI {
		if verifier, ok, legacy := a.openMCP(existing.VerifierCT, aad); ok && !legacy {
			return a.authorizationLink(plan, existing.State, verifier, flow.RedirectURI)
		}
	}
	if flow.State, err = mcpOAuthRandom(); err != nil {
		return "", err
	}
	verifier, err := mcpOAuthRandom()
	if err != nil {
		return "", err
	}
	if flow.VerifierCT, err = a.sealMCP(aad, verifier); err != nil {
		return "", err
	}
	link, err := a.authorizationLink(plan, flow.State, verifier, flow.RedirectURI)
	if err != nil {
		return "", err
	}
	err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		if err := lockAddonService(ctx, tx, t.service.ID, t.install.ID); err != nil {
			return err
		}
		row, err := a.mcp.store.bindingForUpdate(ctx, tx, t.service.ID, t.actor)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if row.Stored == "revoked" {
			return mcpFailure("mcp_access_revoked", "")
		}
		return replaceFlow(ctx, tx, flow)
	})
	if err != nil {
		return "", err
	}
	a.notifyMCPChanged(ctx, []string{t.actor})
	return link, nil
}

// cancelConnection ends the flow the member is looking at. Another number
// changes nothing.
func (a *App) cancelConnection(ctx context.Context, service mcpService, actor, flowID string) error {
	release, err := a.mcp.bindingLocks.LockCtx(ctx, service.ID+"|"+actor)
	if err != nil {
		return err
	}
	defer release()
	changed, err := cancelFlows(ctx, a.mcp.store.db, service.ID, actor, flowID, "")
	if err == nil && changed {
		a.auditConnect(AuditMCPBindingCancel, actor, service.ID, map[string]any{"by": "member"})
		a.notifyMCPChanged(ctx, []string{actor})
	}
	return err
}

// oauthAnswer is how a callback ended.
type oauthAnswer struct {
	ServiceID string `json:"serviceId"`
	InstallID string `json:"installId,omitempty"`
	Outcome   string `json:"outcome"`
}

// issuerAnswered reports whether the answer comes from the server the flow was
// sent to, before anything is done with it.
func issuerAnswered(s mcpService, flow connectFlow, in MCPOAuthInput) bool {
	expected, required := "", s.Auth.IssParameter
	if s.AddonInstallID != "" {
		expected = issuerKey(flow.Issuer)
		// What the server declared when the member was sent there.
		agreed := agreedRecipient(flow.Recipient).OAuth
		required = agreed != nil && agreed.IssRequired
	}
	return in.IssuerKey == expected && (in.Iss == "" || flow.Issuer == "" || in.Iss == flow.Issuer) && (in.Iss != "" || !required)
}

// completeOAuth handles a callback: claim the flow, exchange the code without
// holding a lock, then write only if the flow is still this one.
func (a *App) completeOAuth(ctx context.Context, actor string, in MCPOAuthInput) (oauthAnswer, error) {
	var answer oauthAnswer
	if in.State == "" || len(in.State) > 64 || (in.Code == "") == (in.Error == "") || len(in.Code) > 16<<10 || !utf8.ValidString(in.Error) {
		return answer, mcpFailure("mcp_input_invalid", "state")
	}
	expired := mcpFailure("mcp_oauth_flow_expired", "")
	flow, err := a.mcp.store.flowByState(ctx, in.State)
	if errors.Is(err, sql.ErrNoRows) || err == nil && flow.Member != actor {
		return answer, expired
	}
	if err != nil {
		return answer, err
	}
	s, err := a.mcpVisibleService(ctx, actor, flow.ServiceID)
	if err != nil {
		return answer, err
	}
	answer.ServiceID, answer.InstallID = s.ID, s.AddonInstallID
	b, err := a.mcpReadBinding(ctx, s.ID, actor)
	if err != nil {
		return answer, err
	}
	if b.State == "revoked" {
		return answer, mcpFailure("mcp_access_revoked", "")
	}
	if !issuerAnswered(s, flow, in) {
		return answer, mcpFailure("connect_issuer_mismatch", "")
	}
	if !flow.open() {
		answer.Outcome = flow.Outcome
		return answer, nil
	}
	if flow.ExpiresAt <= mcpNow() {
		return answer, expired
	}
	if answer.Outcome = flow.Outcome; answer.Outcome == flowExchanging {
		return answer, nil
	}
	release, err := a.mcp.bindingLocks.LockCtx(ctx, s.ID+"|"+actor)
	if err != nil {
		return answer, err
	}
	if in.Error != "" {
		answer.Outcome = flowFailed
		if in.Error == "access_denied" {
			answer.Outcome = flowCanceled
		}
		err = finishFlow(ctx, a.mcp.store.db, flow.State, answer.Outcome, "")
		release()
		if err == nil {
			a.auditConnect(AuditMCPBindingCancel, actor, s.ID, map[string]any{"by": "server", "outcome": answer.Outcome})
			a.notifyMCPChanged(ctx, []string{actor})
		}
	} else {
		err = a.mcp.store.claimFlow(ctx, flow.State)
		release()
		if err == nil {
			// The code is spent once sent, whether or not the page stays open.
			return a.exchangeFlow(withMCPEgressActor(context.WithoutCancel(ctx), actor, "oauth"), s, flow, b, in.Code, answer)
		}
	}
	if errors.Is(err, errBindingStateChanged) { // another callback or a cancel got there first
		current, readErr := a.mcp.store.flowByState(ctx, flow.State)
		if errors.Is(readErr, sql.ErrNoRows) {
			return answer, expired
		}
		answer.Outcome = current.Outcome
		return answer, readErr
	}
	return answer, err
}

// failFlow records why an exchange did not produce a connection. A flow that was
// replaced meanwhile answers as expired.
func (a *App) failFlow(ctx context.Context, flow connectFlow, outcome, code string) error {
	err := finishFlow(ctx, a.mcp.store.db, flow.State, outcome, code)
	if errors.Is(err, errBindingStateChanged) { // canceled or replaced meanwhile
		_, err = a.mcp.store.flowByState(ctx, flow.State)
		if errors.Is(err, sql.ErrNoRows) {
			return mcpFailure("mcp_oauth_flow_expired", "")
		}
		return err
	}
	a.notifyMCPChanged(ctx, []string{flow.Member})
	return err
}

func (a *App) exchangeFlow(ctx context.Context, s mcpService, flow connectFlow, before mcpBinding, code string, answer oauthAnswer) (oauthAnswer, error) {
	verifier, ok, legacy := a.openMCP(flow.VerifierCT, bindingMCPAAD(s.ID, flow.Member))
	if !ok || legacy {
		return answer, errors.Join(mcpFailure("mcp_oauth_flow_expired", ""), a.failFlow(ctx, flow, flowFailed, "mcp_oauth_flow_expired"))
	}
	params := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}}
	if s.AddonInstallID == "" {
		return a.exchangeServiceFlow(ctx, s, flow, params, answer)
	}
	t, err := a.connectTargetFor(ctx, flow.Member, s, "")
	if t.manifest == nil {
		return answer, errors.Join(err, a.failFlow(ctx, flow, flowFailed, "plugin_unavailable"))
	}
	method, ok := oauthMethod(t.manifest, flow.MethodID)
	if !ok || !consented(flow.Recipient, recipientOf(t.install, t.manifest, method)) {
		answer.Outcome = flowFailed
		return answer, a.failFlow(ctx, flow, flowFailed, "connect_app_required")
	}
	t.method = method
	// The app must still be the one the member was sent to.
	client, err := a.boundClient(ctx, s, mcpBinding{AuthKind: "oauth", MethodID: flow.MethodID, Issuer: flow.Issuer, ClientID: flow.ClientID, Recipient: flow.Recipient})
	if err != nil || client.Generation != flow.AppGeneration {
		answer.Outcome = flowFailed
		return answer, a.failFlow(ctx, flow, flowFailed, "connect_app_required")
	}
	defer clear(client.Secret)
	params.Set("redirect_uri", flow.RedirectURI)
	grant, err := a.requestToken(ctx, s, client, params)
	if err != nil {
		answer.Outcome = flowFailed
		return answer, a.failFlow(ctx, flow, flowFailed, mcpNetworkCode(err))
	}
	granted := strings.FieldsFunc(grant.Scope, func(r rune) bool { return r == ' ' || r == ',' })
	if grant.Scope == "" {
		granted = strings.Fields(flow.Scopes)
	}
	handle := &grantHandle{service: s, member: flow.Member, issuer: flow.Issuer, client: client,
		access: []byte(grant.Access), refresh: []byte(grant.Refresh)}
	defer clear(handle.access)
	defer clear(handle.refresh)
	handle.account = a.oauthAccount(ctx, t, grant.Access)
	if slices.ContainsFunc(strings.Fields(flow.Scopes), func(scope string) bool { return !slices.Contains(granted, scope) }) {
		answer.Outcome = flowScopeShort
		err := a.failFlow(ctx, flow, flowScopeShort, "connect_scope_short")
		a.releaseGrant(ctx, handle)
		return answer, err
	}
	return a.storeGrant(ctx, t, flow, before, grant, strings.Join(granted, " "), handle, answer)
}

func grantMaterial(t connectTarget, g oauthGrant, account string) vaultMaterial {
	site, _ := t.manifest.ConnectSite()
	labels := vaultLabels{Type: methodLabel(t.method)}
	labels.Site.ZH, labels.Site.EN = site.Name.ZH, site.Name.EN
	name := account
	if name == "" {
		name = addOnLabel(site.Name)
	}
	return vaultMaterial{ExpiresAt: g.deadline(), Item: &vaultItemMeta{Name: mcpTrimRunes(name, vaultNameRunes), Labels: labels},
		OAuth: &ext.OAuthMaterial{AccessToken: []byte(g.Access), RefreshToken: []byte(g.Refresh),
			AccessExpiresAt: g.AccessExpires, GrantExpiresAt: g.GrantExpires}}
}

// storeGrant writes the entry, the connection and the flow's end together. A
// flow that was replaced or canceled meanwhile writes nothing.
func (a *App) storeGrant(ctx context.Context, t connectTarget, flow connectFlow, before mcpBinding, grant oauthGrant, scopes string, handle *grantHandle, answer oauthAnswer) (oauthAnswer, error) {
	key := vaultKey{Scope: "member", ScopeID: flow.Member, Subject: t.service.ID}
	var expect int64
	// An edition's custody keeps one reference per subject and replaces its value.
	if a.mcpCredentialVault() != nil && before.AuthKind == "oauth" && before.ItemID != "" {
		held, err := a.mcp.vault.Use(ctx, before)
		if err == nil {
			expect = held.Generation
			held.clear()
		}
	}
	material := grantMaterial(t, grant, handle.account)
	// Outside the lock: an edition's custody is written over the network.
	staged, err := a.mcp.vault.Stage(ctx, key, material, expect)
	// Whatever is not stored in the end is given up.
	giveUp := func(code string, err error) (oauthAnswer, error) {
		answer.Outcome = flowFailed
		err = errors.Join(err, a.failFlow(ctx, flow, flowFailed, code))
		// An edition's custody was written already; a connection may still use
		// the same reference.
		if b, readErr := a.mcpReadBinding(ctx, t.service.ID, flow.Member); staged.Ref != "" && readErr == nil && b.ItemID != staged.Ref {
			err = errors.Join(err, a.mcp.vault.Drop(ctx, key, staged.Ref))
		}
		a.releaseGrant(ctx, handle)
		return answer, err
	}
	if err != nil {
		return giveUp(mcpFailureCode(err), err)
	}
	recipient := flow.Recipient
	write := grantBinding{Issuer: flow.Issuer, ClientID: flow.ClientID, Scopes: scopes, GrantExpires: grant.GrantExpires,
		vaultBinding: vaultBinding{ServiceID: t.service.ID, Member: flow.Member, MethodID: flow.MethodID, ItemID: staged.Ref,
			Recipient: recipient, Account: handle.account,
			ExpiresAt: sql.NullInt64{Int64: grant.deadline(), Valid: grant.deadline() != 0}}}
	release, err := a.mcp.bindingLocks.LockCtx(ctx, t.service.ID+"|"+flow.Member)
	if err != nil {
		return giveUp("internal_error", err)
	}
	var current connectFlow
	err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		if err := lockAddonService(ctx, tx, t.service.ID, t.install.ID); err != nil {
			return err
		}
		row, err := a.mcp.store.bindingForUpdate(ctx, tx, t.service.ID, flow.Member)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if current, err = flowForUpdate(ctx, tx, flow.State); err != nil {
			return err
		}
		if current.ID != flow.ID || current.Outcome != flowExchanging || row.Stored == "revoked" {
			return errBindingStateChanged
		}
		if err := connectGrant(ctx, tx, write); err != nil {
			return err
		}
		if err := finishFlow(ctx, tx, flow.State, flowDone, ""); err != nil {
			return err
		}
		return staged.Commit(tx)
	})
	release()
	if errors.Is(err, errBindingStateChanged) || errors.Is(err, sql.ErrNoRows) {
		if staged.Ref != before.ItemID {
			err = a.mcp.vault.Drop(ctx, key, staged.Ref)
		}
		a.releaseGrant(ctx, handle)
		if answer.Outcome = current.Outcome; answer.Outcome == "" || answer.Outcome == flowExchanging {
			return answer, errors.Join(mcpFailure("mcp_oauth_flow_expired", ""), err)
		}
		return answer, nil
	}
	if err != nil {
		return giveUp("internal_error", err)
	}
	answer.Outcome = flowDone
	a.mcp.upstream.dropSession(t.service.ID, flow.Member)
	a.auditConnect("mcp.binding.oauth", flow.Member, t.service.ID, map[string]any{"methodId": flow.MethodID, "issuer": flow.Issuer,
		"itemId": staged.Ref, "replaced": before.Account != "" && before.Account != handle.account})
	a.mcpBindingChanged(ctx, t.service, flow.Member)
	return answer, nil
}

// oauthAccount asks the service whose account was signed in. Not knowing is not
// a failure.
func (a *App) oauthAccount(ctx context.Context, t connectTarget, access string) string {
	probe := t.method.Account
	if probe == nil {
		return ""
	}
	address, err := url.Parse(probe.URL)
	if err != nil || !addonHTTPS(address) || !addonAllowsHost(t.method.Delivery.Hosts, address.Hostname()) {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, oauthTokenTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return ""
	}
	name, value := "Authorization", "Bearer "+access
	if header := t.method.Delivery.Header; header != nil {
		name, value = header.Name, header.Prefix+access
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set(name, value)
	service := t.service
	service.Endpoint = address.String()
	response, err := a.mcp.upstream.outbound.do(service.outboundFor(t.actor, "oauth"), request)
	if err != nil {
		return ""
	}
	defer func() { _ = response.Body.Close() }()
	var body any
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&body) != nil {
		return ""
	}
	return accountLabel(body, probe.Field, map[string][]byte{"token": []byte(access)})
}

// ---- HTTP ----

func (a *App) connectionRequest(c *gin.Context) (string, addonInstall, mcpService, *addon.Manifest, bool) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return "", addonInstall{}, mcpService{}, nil, false
	}
	install, service, manifest, err := a.getAddon(c.Request.Context(), actor, c.Param("id"), false)
	if err == nil && install.State == "revoked" {
		err = addonProblem{Code: "plugin_revoked", AvailableVersion: install.AvailableVersion.String}
	}
	if err != nil {
		writeMCPError(c, err)
		return "", addonInstall{}, mcpService{}, nil, false
	}
	return actor, install, service, manifest, true
}

func (a *App) postConnectionStart(c *gin.Context) {
	actor, install, service, manifest, ok := a.connectionRequest(c)
	if !ok {
		return
	}
	var in struct {
		MethodID string `json:"methodId"`
	}
	if decodeStrictJSONBody(c, 4<<10, &in) != nil {
		writeMCPError(c, mcpFailure("mcp_input_invalid", "methodId"))
		return
	}
	method, found := oauthMethod(manifest, in.MethodID)
	if !found {
		writeMCPError(c, mcpFailure("mcp_input_invalid", "methodId"))
		return
	}
	ctx := c.Request.Context()
	link, err := a.startConnection(ctx, connectTarget{actor: actor, install: install, service: service, manifest: manifest, method: method})
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"authorizeUrl": link, "plugin": a.addonView(ctx, actor, install, service, manifest)})
}

func (a *App) postConnectionCancel(c *gin.Context) {
	actor, install, service, manifest, ok := a.connectionRequest(c)
	if !ok {
		return
	}
	var in struct {
		FlowID string `json:"flowId"`
	}
	if decodeStrictJSONBody(c, 4<<10, &in) != nil || in.FlowID == "" {
		writeMCPError(c, mcpFailure("mcp_input_invalid", "flowId"))
		return
	}
	ctx := c.Request.Context()
	if err := a.cancelConnection(ctx, service, actor, in.FlowID); err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, a.addonView(ctx, actor, install, service, manifest))
}

func (a *App) deleteConnection(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	// Disconnecting stays possible for a withdrawn plugin.
	install, service, manifest, err := a.getAddon(ctx, actor, c.Param("id"), false)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	revoked, err := a.disconnect(ctx, service.ID, actor)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	a.auditConnect("mcp.binding.delete", actor, service.ID, map[string]any{"remoteRevoked": revoked})
	c.JSON(http.StatusOK, gin.H{"plugin": a.addonView(ctx, actor, install, service, manifest), "remoteRevoked": revoked})
}
