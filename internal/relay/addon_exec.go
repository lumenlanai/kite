package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/lib/secrethpke"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

const addonCredentialInfo = "kite-addon-cred/v1"

// addonCredentialsMeta is the _meta key that carries credential fields.
const addonCredentialsMeta = "com.lumenlan.kite/credentials"

// addonBudgetMargin is kept back from the relay's wait so a host's answer
// arrives before the relay settles the call.
const addonBudgetMargin = 2 * time.Second

// addonBudget is how long a host may still take, from receipt, to start and
// answer a call; ok is false when that is shorter than the call's own timeout.
func addonBudget(ctx context.Context, timeoutMs int) (int, bool) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0, false
	}
	budget := min(int((time.Until(deadline)-addonBudgetMargin)/time.Millisecond), 60000)
	return budget, budget >= timeoutMs
}

// addonCredentialValues is the one place that reads a plugin's credential
// values, split by the manifest's secret flag. A single pasted token maps to
// the manifest's only field, whatever its name.
func addonCredentialValues(manifest *addon.Manifest, credential mcpCredential) (secret, plain map[string][]byte) {
	creds := manifest.CredentialSpec(credential.method)
	if creds == nil || len(creds.Fields) == 0 {
		return nil, nil
	}
	secret, plain = make(map[string][]byte), make(map[string][]byte)
	put := func(field addon.CredentialField, value []byte) {
		switch {
		case len(value) == 0:
		case field.Secret:
			secret[field.Key] = value
		default:
			plain[field.Key] = value
		}
	}
	if credential.Ops != nil {
		for _, field := range creds.Fields {
			put(field, credential.Ops.Bytes(field.Key))
		}
	} else if credential.AccessToken != "" && len(creds.Fields) == 1 {
		put(creds.Fields[0], []byte(credential.AccessToken))
	}
	return secret, plain
}

func addonCredentialStrings(values map[string][]byte) map[string]string {
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = string(value)
	}
	return out
}

type addonReconcileKey struct{}

// addonTimeLimitKey caps a tool's own timeout, in seconds, for a caller that
// has to answer sooner than the plugin declares.
type addonTimeLimitKey struct{}

type addonPendingKey struct {
	conn *wsConn
	id   string
}

type addonPendingCall struct {
	install, version, pkg string
	reply                 chan wire.AddonResult
}

type addonPendingCalls struct {
	mu      sync.Mutex
	calls   map[addonPendingKey]addonPendingCall
	changed chan struct{}
}

func (p *addonPendingCalls) add(key addonPendingKey, install, version, pkg string) <-chan wire.AddonResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.calls == nil {
		p.calls = make(map[addonPendingKey]addonPendingCall)
	}
	call := addonPendingCall{install: install, version: version, pkg: pkg, reply: make(chan wire.AddonResult, 1)}
	p.calls[key] = call
	return call.reply
}

func (p *addonPendingCalls) removeLocked(key addonPendingKey) {
	if call, ok := p.calls[key]; ok {
		delete(p.calls, key)
		close(call.reply)
		if p.changed != nil {
			close(p.changed)
			p.changed = nil
		}
	}
}

func (p *addonPendingCalls) remove(key addonPendingKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removeLocked(key)
}

func (p *addonPendingCalls) resolve(conn *wsConn, result wire.AddonResult) {
	key := addonPendingKey{conn: conn, id: result.ReqID}
	p.mu.Lock()
	defer p.mu.Unlock()
	if call, ok := p.calls[key]; ok {
		call.reply <- result
		p.removeLocked(key)
	}
}

func (p *addonPendingCalls) drop(conn *wsConn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key := range p.calls {
		if key.conn == conn {
			p.removeLocked(key)
		}
	}
}

func (p *addonPendingCalls) waitForPackage(ctx context.Context, install, version, pkg string) {
	timer := time.NewTimer(55 * time.Second)
	defer timer.Stop()
	for {
		p.mu.Lock()
		var pending bool
		for _, call := range p.calls {
			if call.install == install && call.version == version && (pkg == "" || strings.EqualFold(call.pkg, pkg)) {
				pending = true
				break
			}
		}
		if !pending {
			p.mu.Unlock()
			return
		}
		if p.changed == nil {
			p.changed = make(chan struct{})
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func addonCallInterrupted(risk string) error {
	if risk != "read" {
		return addonProblem{Code: "ops_outcome_unknown"}
	}
	return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
}

func (a *App) addonInvokeDaemon(ctx context.Context, install addonInstall, risk string, invoke wire.AddonInvoke, credentials []byte) (json.RawMessage, error) {
	conn, online := a.hub.DaemonConn(install.RunMachineID.String)
	if !online || conn.addonHost == nil {
		return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if len(credentials) > 0 {
		public, err := base64.StdEncoding.DecodeString(conn.addonHost.RecipientPK)
		if err != nil {
			return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
		}
		aad := []byte(invoke.ReqID + "|" + install.ID + "|" + conn.addonBootID)
		enc, ct, err := secrethpke.Seal(public, []byte(addonCredentialInfo), aad, credentials)
		if err != nil {
			return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
		}
		invoke.SealedCredentials = &wire.AddonSealedCredentials{
			Suite: secrethpke.SuiteID, Enc: base64.StdEncoding.EncodeToString(enc), Ct: base64.StdEncoding.EncodeToString(ct),
		}
	}
	key := addonPendingKey{conn: conn, id: invoke.ReqID}
	reply := a.addonInvokes.add(key, install.ID, install.Version, invoke.PackageSha256)
	defer a.addonInvokes.remove(key)
	current, err := a.addons.getInstall(ctx, install.ID)
	if err != nil || current.Version != install.Version || current.RunKind != install.RunKind ||
		current.RunMachineID != install.RunMachineID || !strings.EqualFold(localArtifactSHA(current), invoke.PackageSha256) {
		return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
	}
	if err := a.addonInvocationState(ctx, current); err != nil {
		return nil, err
	}
	budget, enough := addonBudget(ctx, invoke.TimeoutMs)
	if !enough {
		return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
	}
	invoke.BudgetMs = budget
	frame, err := wire.NewFrame(wire.TypeAddonInvoke, invoke)
	if err != nil || !a.hub.sendToDaemonConn(conn, frame) {
		return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
	}
	select {
	case result, received := <-reply:
		if !received {
			return nil, addonCallInterrupted(risk)
		}
		if result.Code == "package_missing" {
			install.State, install.Code = "broken", mcpNullableString("package_missing")
			if a.addons.updateInstall(ctx, install, install.UpdatedAtMS, nil) == nil {
				a.notifyMCPChanged(ctx, []string{install.InstalledBy})
			}
		}
		return addonResult(result, risk)
	case <-conn.closed:
		return nil, addonCallInterrupted(risk)
	case <-ctx.Done():
		return nil, addonCallInterrupted(risk)
	}
}

func addonResult(result wire.AddonResult, risk string) (json.RawMessage, error) {
	switch result.Code {
	case "":
		if json.Valid(result.Result) {
			return result.Result, nil
		}
		return nil, addonCallInterrupted(risk)
	case "ops_outcome_unknown":
		return nil, addonCallInterrupted(risk)
	case "plugin_unavailable":
		return nil, addonProblem{Code: result.Code, RetryAfterSec: max(result.RetryAfterSec, 1)}
	case "package_missing":
		return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	case "mcp_input_invalid", "ops_upstream_rejected":
		return nil, addonProblem{Code: result.Code}
	default:
		return nil, addonProblem{Code: "ops_upstream_rejected"}
	}
}

func addonAllowsHost(allowed []string, host string) bool {
	hostLabels := strings.Split(strings.ToLower(strings.TrimSuffix(host, ".")), ".")
	for _, pattern := range allowed {
		labels := strings.Split(pattern, ".")
		if len(labels) != len(hostLabels) {
			continue
		}
		if slices.EqualFunc(labels, hostLabels, func(label, actual string) bool {
			return label == actual || label == "*" && actual != ""
		}) {
			return true
		}
	}
	return false
}

func (a *App) addonToolRisk(ctx context.Context, service mcpService, tool mcpCatalogTool) mcpCatalogTool {
	install, err := a.addons.getInstall(ctx, service.AddonInstallID)
	if err != nil {
		tool.Risk, tool.ReadOnly = "unrated", false
		return tool
	}
	manifest, err := install.manifest()
	if err != nil {
		tool.Risk, tool.ReadOnly = "unrated", false
		return tool
	}
	definition, exists := manifest.Tools[tool.Name]
	switch {
	case !exists:
		tool.Risk, tool.ReadOnly = "unrated", false
	case definition.Risk == "delete":
		tool.Risk, tool.ReadOnly = "delete", false
	case definition.ConfirmWrite && definition.Risk == "write":
		tool.Risk, tool.ReadOnly, tool.WriteMode = "write", false, "ask"
	case definition.Risk == "write" && (tool.Risk == "" || tool.Risk == "unrated"):
		// A classified manifest write also applies to previously unclassified catalog rows.
		tool.Risk, tool.ReadOnly = "write", false
	case service.CreatedAt >= install.CreatedAtMS || service.CatalogID == "":
		tool.Risk, tool.ReadOnly = definition.Risk, definition.Risk == "read"
	}
	return tool
}

func (a *App) addonToolInternal(ctx context.Context, service mcpService, tool string) bool {
	install, err := a.addons.getInstall(ctx, service.AddonInstallID)
	if err != nil {
		return true
	}
	manifest, err := install.manifest()
	if err != nil || manifest.Tools[tool].Internal {
		return true
	}
	if a.addonOpsOverlay != nil {
		for _, entry := range a.addonOpsOverlay([]ext.OpsCatalogEntry{manifest.OpsEntry(install.Source, install.RunKind)}) {
			for _, definition := range entry.Tools {
				if definition.Name == tool && definition.Internal {
					return true
				}
			}
		}
	}
	return false
}

func (a *App) addonRemoteService(ctx context.Context, install addonInstall, service mcpService, manifest *addon.Manifest,
	server addon.Server, member string, credential mcpCredential) (mcpService, mcpCredential, error) {
	endpoint, err := url.Parse(server.URL)
	if err != nil || !addonHTTPS(endpoint) || !addonAllowsHost(manifest.Hosts, endpoint.Hostname()) {
		return service, mcpCredential{}, errMCPUpstreamDenied
	}
	service.Endpoint = server.URL
	service.addonHeaders, service.addonHosts = server.Headers, manifest.Hosts
	method, connects := bindingMethod(manifest, credential.method)
	// A credential sent on the plugin's behalf goes only to the declared hosts.
	if connects && method.Delivery.Mode == "proxy" && !addonAllowsHost(method.Delivery.Hosts, endpoint.Hostname()) {
		return service, mcpCredential{}, errMCPUpstreamDenied
	}
	if connects && method.Type == "oauth" {
		service.AuthKind = "token"
		service.Auth.TokenHeader, service.Auth.TokenPrefix = "Authorization", "Bearer "
		if header := method.Delivery.Header; header != nil {
			service.Auth.TokenHeader, service.Auth.TokenPrefix = header.Name, header.Prefix
		}
		return service, credential, nil
	}
	creds := manifest.CredentialSpec(credential.method)
	if creds == nil {
		return service, mcpCredential{}, nil
	}
	if creds.FirstParty != nil {
		if install.Source != "builtin" || a.firstParty == nil ||
			!slices.Contains(a.addonFirstPartyHosts, strings.ToLower(endpoint.Hostname())) ||
			endpoint.Port() != "" && endpoint.Port() != "443" {
			return service, mcpCredential{}, addonProblem{Code: "ops_permission_denied"}
		}
		ticket, err := a.firstParty.GetBackground(ctx, member, creds.FirstParty.Audience, creds.FirstParty.Scopes)
		if err != nil {
			return service, mcpCredential{}, err
		}
		if ticket.AccessToken == "" {
			return service, mcpCredential{}, addonProblem{Code: "ops_permission_denied"}
		}
		service.AuthKind = "token"
		service.Auth.TokenHeader, service.Auth.TokenPrefix = "Authorization", "Bearer "
		credential.AccessToken = ticket.AccessToken
	} else if creds.Header != nil {
		service.AuthKind = "token"
		service.Auth.TokenHeader, service.Auth.TokenPrefix = creds.Header.Name, creds.Header.Prefix
		secret, plain := addonCredentialValues(manifest, credential)
		value := secret[creds.Header.Field]
		if len(value) == 0 {
			value = plain[creds.Header.Field]
		}
		credential.AccessToken = string(value)
		if credential.AccessToken == "" {
			return service, mcpCredential{}, addonProblem{Code: "mcp_binding_required"}
		}
	}
	return service, credential, nil
}

// addonToolDefinition is the declared tool, or for one only observed on a
// server an unrated stand-in that names where to call it.
func addonToolDefinition(install addonInstall, manifest *addon.Manifest, name string) (addon.Tool, error) {
	definition, declared := manifest.Tools[name]
	if declared {
		return definition, nil
	}
	var catalog struct {
		ObservedServers map[string]string `json:"observedToolServers"`
	}
	if json.Unmarshal(install.ManifestJSON, &catalog) == nil {
		definition.Server = catalog.ObservedServers[name]
	}
	if definition.Server == "" && len(manifest.Servers) == 1 {
		for server := range manifest.Servers {
			definition.Server = server
		}
	}
	if _, exists := manifest.Servers[definition.Server]; !exists {
		return definition, addonProblem{Code: "ops_upstream_rejected"}
	}
	definition.Risk = "unrated"
	return definition, nil
}

// expireAddonKey records that the service no longer accepts a plugin
// connection's key. A key still in the old column (compat: T-27) is kept, so the
// vault page can list it and replace it.
func (a *App) expireAddonKey(ctx context.Context, b mcpBinding) error {
	if len(b.SecretCT) == 0 {
		return a.markExpired(ctx, b)
	}
	if err := a.mcp.store.transitionBinding(ctx, a.mcp.store.db, b, []string{"authorized"}, "expired", b.SecretCT, b.ExpiresAt); err != nil {
		return a.translateBindingConflict(ctx, b, err)
	}
	a.mcp.upstream.dropSession(b.ServiceID, b.Member)
	a.notifyMCPChanged(ctx, []string{b.Member})
	return mcpFailure("mcp_binding_expired", "")
}

// addonRemoteFailure names what a failed call to a plugin's remote server means.
func (a *App) addonRemoteFailure(ctx context.Context, binding mcpBinding, sent bool, risk string, err error) error {
	if binding.State == "authorized" && mcpUpstreamStatus(err, http.StatusUnauthorized) {
		return a.expireAddonKey(ctx, binding)
	}
	if mcpUpstreamStatus(err, http.StatusForbidden) || mcpUpstreamStatus(err, http.StatusUnauthorized) {
		return addonProblem{Code: "ops_permission_denied"}
	}
	if errors.Is(err, errMCPUpstreamDenied) {
		return err
	}
	var upstream *mcpUpstreamError
	if sent && (!errors.As(err, &upstream) || upstream.status >= http.StatusInternalServerError) {
		return addonCallInterrupted(risk)
	}
	return addonProblem{Code: "ops_upstream_rejected"}
}

func (a *App) executeAddonTool(ctx context.Context, call opsCall, service mcpService, tool mcpCatalogTool, args json.RawMessage,
	en bool, credential mcpCredential, binding mcpBinding, frozen json.RawMessage) (json.RawMessage, error) {
	install, err := a.addons.getInstall(ctx, service.AddonInstallID)
	if err != nil {
		return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if call.AddonVersion != "" && install.Version != call.AddonVersion {
		return nil, addonProblem{Code: "ops_preview_stale"}
	}
	if err := a.addonInvocationState(ctx, install); err != nil {
		return nil, err
	}
	manifest, err := install.manifest()
	if err != nil {
		return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	definition, err := addonToolDefinition(install, manifest, tool.Name)
	if err != nil {
		return nil, err
	}
	timeout := definition.TimeoutSec
	if timeout == 0 {
		timeout = addon.DefaultTimeoutSec
	}
	if limit, ok := ctx.Value(addonTimeLimitKey{}).(int); ok {
		timeout = min(timeout, limit)
	}
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	locale := "zh"
	if en {
		locale = "en"
	}
	meta := map[string]any{"com.lumenlan.kite/callId": call.ID, "com.lumenlan.kite/locale": locale}
	if len(frozen) != 0 {
		meta["com.lumenlan.kite/preview"] = frozen
	}
	if reconcile := ctx.Value(addonReconcileKey{}); reconcile != nil {
		meta["com.lumenlan.kite/reconcile"] = reconcile
	}
	server := manifest.Servers[definition.Server]
	if err := a.admitRecipient(ctx, install, manifest, binding); err != nil {
		return nil, err
	}
	// A token to be sent by the host is never handed to the plugin process.
	if method, ok := bindingMethod(manifest, credential.method); ok && server.URL == "" && method.Delivery.Mode == "proxy" {
		return nil, mcpFailure("connect_host_update_required", "")
	}
	var content json.RawMessage
	var cut bool
	if server.URL != "" {
		execCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
		defer cancel()
		service, credential, err = a.addonRemoteService(execCtx, install, service, manifest, server, call.Member, credential)
		if err != nil {
			return nil, err
		}
		// Session state is specific to this upstream and installed version.
		service.addonSessionKey = install.Version + "|" + definition.Server
		var sent bool
		err = a.mcp.upstream.withSession(execCtx, service, call.Member, binding.version(), credential, false, func(session mcpUpstreamSession) error {
			sent = true
			content, _, cut, err = a.mcp.upstream.rpc(execCtx, service, credential, session, "tools/call",
				map[string]any{"name": tool.Name, "arguments": args, "_meta": meta}, true)
			return err
		})
		if err != nil {
			return nil, a.addonRemoteFailure(ctx, binding, sent, definition.Risk, err)
		}
	} else {
		if install.RunKind != "machine" && install.RunKind != "cloud" {
			return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
		localCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout+10)*time.Second)
		defer cancel()
		// Secret fields travel sealed (or in the runner request body); the
		// rest go in _meta under the same key, and the host merges them.
		secretValues, plainValues := addonCredentialValues(manifest, credential)
		if len(plainValues) > 0 {
			meta[addonCredentialsMeta] = addonCredentialStrings(plainValues)
		}
		metaJSON, err := json.Marshal(meta)
		if err != nil {
			return nil, err
		}
		var secrets []byte
		if len(secretValues) > 0 {
			secrets, err = json.Marshal(addonCredentialStrings(secretValues))
			if err != nil {
				return nil, err
			}
			defer clear(secrets)
		}
		invoke := wire.AddonInvoke{
			ReqID: uuid.NewString(), InstallID: install.ID, Version: install.Version, PackageSha256: localArtifactSHA(install),
			Server: definition.Server, Tool: tool.Name, Arguments: args, Meta: metaJSON, TimeoutMs: timeout * 1000,
		}
		if install.RunKind == "machine" {
			content, err = a.addonInvokeDaemon(localCtx, install, definition.Risk, invoke, secrets)
		} else {
			key := addonPendingKey{id: invoke.ReqID}
			a.addonInvokes.add(key, install.ID, install.Version, invoke.PackageSha256)
			defer a.addonInvokes.remove(key)
			current, loadErr := a.addons.getInstall(localCtx, install.ID)
			if loadErr != nil || current.Version != install.Version || current.RunKind != "cloud" ||
				!strings.EqualFold(localArtifactSHA(current), invoke.PackageSha256) {
				return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
			}
			if err := a.addonInvocationState(localCtx, current); err != nil {
				return nil, err
			}
			budget, enough := addonBudget(localCtx, invoke.TimeoutMs)
			if !enough {
				return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
			}
			invoke.BudgetMs = budget
			reply, callErr := a.addonRunnerRequest(localCtx, install, &invoke, secrets)
			if callErr != nil {
				var problem addonProblem
				if errors.As(callErr, &problem) {
					return nil, callErr
				}
				return nil, addonCallInterrupted(definition.Risk)
			}
			content, err = addonResult(reply.Result, definition.Risk)
		}
		if err != nil {
			return nil, err
		}
	}
	safe, err := formatAddonResult(content, service.DisplayName, definition.Risk, en, cut, credential)
	var problem addonProblem
	if binding.State == "authorized" && errors.As(err, &problem) && problem.Code == "credential_rejected" {
		// The plugin's own answer is what the caller gets once it is recorded.
		var recorded mcpError
		if markErr := a.expireAddonKey(ctx, binding); !errors.As(markErr, &recorded) {
			return nil, markErr
		}
	}
	return safe, err
}

func formatAddonResult(content json.RawMessage, displayName, risk string, en, cut bool, credential mcpCredential) (json.RawMessage, error) {
	safe, err := frameResult(content, displayName, en, cut, credential)
	if err != nil {
		return nil, err
	}
	var result struct {
		IsError bool `json:"isError"`
		Detail  struct {
			Code, Field string
		} `json:"structuredContent"`
	}
	if json.Unmarshal(safe, &result) == nil && result.IsError {
		code := result.Detail.Code
		switch code {
		case "mcp_input_invalid", "not_found", "ops_permission_denied", "ops_upstream_rejected", "credential_rejected",
			"server_sold_out", "server_insufficient_balance", "server_quota_exceeded", "server_release_blocked",
			"server_billing_unknown", "ops_readback_mismatch", "ops_preview_stale", "server_quote_expired", "ops_outcome_unknown":
		default:
			code = "ops_upstream_rejected"
		}
		if code == "ops_outcome_unknown" && risk == "read" {
			code = "ops_upstream_rejected"
		}
		field := ""
		if code == "mcp_input_invalid" {
			field = mcpTrimRunes(result.Detail.Field, 128)
		}
		return safe, addonProblem{Code: code, Field: field}
	}
	return safe, nil
}

func (preview opsStoredPreview) addonFrozenPreview() json.RawMessage {
	if len(preview.VendorFields) != 0 {
		return preview.VendorFields
	}
	if preview.ServerQuote != nil {
		raw, _ := json.Marshal(map[string]*ext.OpsServerQuote{"serverQuote": preview.ServerQuote})
		return raw
	}
	return nil
}

func (a *App) addonOpsDefinition(ctx context.Context, service mcpService, tool string) (addonInstall, addon.Tool, error) {
	install, err := a.addons.getInstall(ctx, service.AddonInstallID)
	if err != nil {
		return install, addon.Tool{}, err
	}
	manifest, err := install.manifest()
	if err != nil {
		return install, addon.Tool{}, err
	}
	return install, manifest.Tools[tool], nil
}

func (a *App) retainAddonOpsArguments(ctx context.Context, call *opsCall, service mcpService, args json.RawMessage) error {
	if service.AddonInstallID == "" {
		return nil
	}
	install, definition, err := a.addonOpsDefinition(ctx, service, call.Tool)
	if err != nil {
		return err
	}
	if call.AddonVersion == "" {
		call.AddonVersion = install.Version
	}
	if definition.Reconcilable {
		call.ArgsCT, err = a.sealMCP("ops-call-args|"+call.ID, string(args))
	}
	return err
}

func (a *App) buildAddonOpsPreview(ctx context.Context, call opsCall, service mcpService, tool mcpCatalogTool,
	args json.RawMessage, reason string, active *opsCredentialExecution) (opsStoredPreview, error) {
	var preview opsStoredPreview
	install, err := a.addons.getInstall(ctx, service.AddonInstallID)
	if err != nil {
		return preview, err
	}
	manifest, err := install.manifest()
	if err != nil {
		return preview, err
	}
	definition := manifest.Tools[tool.Name]
	label := wire.LocalText(definition.Label)
	if label == (wire.LocalText{}) {
		label = wire.LocalText{ZH: tool.Name, EN: tool.Name}
	}
	preview.OpsPreview = wire.OpsPreview{Summary: label, Lines: []wire.LocalText{}, Reason: reason}
	if active == nil {
		ctx = a.opsCredentialContext(ctx, service, call.ID)
		credential, binding, err := a.credentialFor(ctx, service, call.Member, 0)
		if err != nil {
			return preview, err
		}
		defer credential.Ops.Close()
		active = &opsCredentialExecution{credential: credential, binding: binding}
	}
	var old opsStoredPreview
	_ = json.Unmarshal(call.Preview, &old)
	preview.QuoteRef, preview.ServerQuote = old.QuoteRef, old.ServerQuote
	bindingVersion := []byte(strconv.FormatInt(active.binding.version(), 10))
	if definition.PreviewTool == "" {
		preview.PreviewHash = ext.OpsPreviewHash(tool.Name, args, []byte(opsDigest([]byte(install.Version), bindingVersion, nil)))
		return preview, nil
	}
	var envelope struct {
		Content json.RawMessage `json:"structuredContent"`
	}
	backing := mcpCatalogTool{Name: definition.PreviewTool, Risk: "read", ReadOnly: true}
	body, err := a.executeAddonTool(ctx, call, service, backing, args, false, active.credential, active.binding, old.addonFrozenPreview())
	if err != nil {
		return preview, err
	}
	var result struct {
		wire.OpsPreview
		HashFields  json.RawMessage     `json:"hashFields"`
		ServerQuote *ext.OpsServerQuote `json:"serverQuote"`
	}
	if json.Unmarshal(body, &envelope) != nil || json.Unmarshal(envelope.Content, &result) != nil ||
		definition.Risk == "delete" && len(result.Deletes) == 0 ||
		definition.Risk == "cost" && result.Quote == nil {
		return preview, addonProblem{Code: "ops_upstream_rejected"}
	}
	preview.OpsPreview = result.OpsPreview
	if install.Source == "official" && (definition.Role == "quote_server" || definition.Role == "create_server") && result.ServerQuote != nil {
		preview.ServerQuote = result.ServerQuote
	}
	preview.Reason = redactCredential(reason, active.credential).(string)
	if preview.Summary == (wire.LocalText{}) {
		preview.Summary = label
	}
	preview.VendorFields = envelope.Content
	fields := result.HashFields
	if len(fields) == 0 {
		fields = envelope.Content
	}
	preview.PreviewHash = ext.OpsPreviewHash(tool.Name, args, []byte(opsDigest([]byte(install.Version), bindingVersion, fields)))
	return preview, nil
}

func (a *App) reconcileAddonCall(ctx context.Context, svc mcpService, call opsCall) {
	install, err := a.addons.getInstall(ctx, svc.AddonInstallID)
	if err != nil || call.AddonVersion == "" || install.Version != call.AddonVersion {
		return
	}
	manifest, err := install.manifest()
	if err != nil || !manifest.Tools[call.Tool].Reconcilable || manifest.ReconcileTool == "" {
		return
	}
	plain, ok, legacy := a.openMCP(call.ArgsCT, "ops-call-args|"+call.ID)
	if !ok || legacy {
		return
	}
	arguments := json.RawMessage(plain)
	defer clear(arguments)
	var preview opsStoredPreview
	_ = json.Unmarshal(call.Preview, &preview)
	frozen := preview.addonFrozenPreview()
	defer clear(frozen)
	reconcile := map[string]any{"callId": call.ID, "tool": call.Tool, "status": call.Status, "arguments": arguments, "preview": frozen}
	ctx = context.WithValue(ctx, addonReconcileKey{}, reconcile)
	raw, err := a.executeOpsTool(ctx, call, svc, mcpCatalogTool{Name: manifest.ReconcileTool, Risk: "read"}, nil, false)
	if err != nil {
		return
	}
	var response struct {
		Structured struct {
			Status string
			Result json.RawMessage
		} `json:"structuredContent"`
	}
	if json.Unmarshal(raw, &response) != nil {
		return
	}
	status := response.Structured.Status
	if status != "succeeded" && status != "failed" {
		return
	}
	writeCtx := dbpolicy.WithCrossCut(ctx, "addon_exec.go", dbpolicy.CrossMerge)
	if call.Status == "succeeded" {
		_, _ = a.opsCalls().db.ExecContext(writeCtx, "UPDATE ops_calls SET args_ct=NULL WHERE id=? AND status='succeeded'", call.ID)
		return
	}
	call.Status, call.Code = status, ""
	call.retainArgs = status == "succeeded"
	call.Result = boundOpsResult(response.Structured.Result, false)
	if status == "failed" {
		call.Code = "ops_upstream_rejected"
	}
	call.FinishedAt = mcpNow()
	if a.opsCalls().receipt(writeCtx, call, "unknown") == nil {
		a.logOpsCallToAction(ctx, call)
		a.emitOpsSettlement(ctx, call.ID)
	}
}
