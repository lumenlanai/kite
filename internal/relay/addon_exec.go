package relay

import (
	"context"
	"database/sql"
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

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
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
	return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1, unanswered: true}
}

// addonInvokeDaemon sends a call to the plugin's computer. With invoke.Fetch
// set, token is sealed into it for the computer to use.
func (a *App) addonInvokeDaemon(ctx context.Context, install addonInstall, binding mcpBinding, risk string, invoke wire.AddonInvoke,
	credentials, token []byte, onFileSize func(int64)) (json.RawMessage, bool, error) {
	conn, online := a.hub.DaemonConn(install.RunMachineID.String)
	if !online || conn.addonHost == nil {
		return nil, false, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	// The ability is read from the connection the frame is about to go to.
	if invoke.Fetch != nil && !conn.addonFetchCap {
		return nil, false, addonProblem{Code: "connect_host_update_required"}
	}
	if invoke.File != nil && !conn.addonFileCap {
		// compat: T-41 (scripts/guards/transitions.md)
		return nil, false, addonProblem{Code: "host_outdated"}
	}
	seal := func(purpose string, plain []byte) (wire.AddonSealedCredentials, error) {
		unavailable := addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
		public, err := base64.StdEncoding.DecodeString(conn.addonHost.RecipientPK)
		if err != nil {
			return wire.AddonSealedCredentials{}, unavailable
		}
		aad := []byte(invoke.ReqID + "|" + install.ID + "|" + conn.addonBootID)
		enc, ct, err := secrethpke.Seal(public, []byte(purpose), aad, plain)
		if err != nil {
			return wire.AddonSealedCredentials{}, unavailable
		}
		return wire.AddonSealedCredentials{
			Suite: secrethpke.SuiteID, Enc: base64.StdEncoding.EncodeToString(enc), Ct: base64.StdEncoding.EncodeToString(ct),
		}, nil
	}
	if len(credentials) > 0 || invoke.Fetch != nil {
		start := time.Now()
		var sealErr error
		if len(credentials) > 0 {
			var sealed wire.AddonSealedCredentials
			sealed, sealErr = seal(addonCredentialInfo, credentials)
			invoke.SealedCredentials = &sealed
		}
		if invoke.Fetch != nil && sealErr == nil {
			invoke.Fetch.Sealed, sealErr = seal(wire.AddonFetchSealInfo, token)
		}
		a.observeCredential(credentialPhaseSeal, binding, start, sealErr)
		if sealErr != nil {
			return nil, false, sealErr
		}
	}
	key := addonPendingKey{conn: conn, id: invoke.ReqID}
	reply := a.addonInvokes.add(key, install.ID, install.Version, invoke.PackageSha256)
	defer a.addonInvokes.remove(key)
	current, err := a.addons.getInstall(ctx, install.ID)
	multi := err == nil && current.multiTarget()
	onTarget := multi
	if multi {
		target, found, targetErr := a.addonTargetOn(ctx, install.ID, install.RunMachineID.String)
		onTarget = targetErr == nil && found && target.State == "active" && target.Version == current.Version
	}
	if err != nil || current.Version != install.Version || current.RunKind != install.RunKind ||
		!multi && current.RunMachineID != install.RunMachineID || multi && !onTarget ||
		!strings.EqualFold(installPackageSHA(current, conn.addonHost.Platform), invoke.PackageSha256) {
		return nil, false, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
	}
	if err := a.addonInvocationState(ctx, current); err != nil {
		return nil, false, err
	}
	budget, enough := addonBudget(ctx, invoke.TimeoutMs)
	if !enough {
		return nil, false, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
	}
	invoke.BudgetMs = budget
	frame, err := wire.NewFrame(wire.TypeAddonInvoke, invoke)
	if err != nil || !a.hub.sendToDaemonConn(conn, frame) {
		return nil, false, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
	}
	select {
	case result, received := <-reply:
		if !received {
			return nil, false, addonCallInterrupted(risk)
		}
		if onFileSize != nil && result.FileSize > 0 {
			onFileSize(result.FileSize)
		}
		if result.Code == "package_missing" && multi {
			// Only that computer lost it.
			machine := install.RunMachineID.String
			if _, err := a.changeAddonTargets(ctx, install.ID, func(tx *sql.Tx, _ *addonInstall, _ []addonTarget) error {
				_, err := tx.ExecContext(ctx, `UPDATE addon_install_targets SET state='failed', code='package_missing'
					WHERE install_id=? AND machine_id=?`, install.ID, machine)
				return err
			}); err == nil {
				go a.dispatchAddonTargets(a.backgroundParent(), install.ID, func(t addonTarget) bool { return t.MachineID == machine })
			}
		} else if result.Code == "package_missing" {
			install.State, install.Code = "broken", mcpNullableString("package_missing")
			if a.addons.updateInstall(ctx, install, install.UpdatedAtMS, nil) == nil {
				a.notifyMCPChanged(ctx, []string{install.InstalledBy})
			}
		}
		content, err := addonResult(result, risk)
		return content, invoke.Fetch != nil && result.CredentialRejected, err
	case <-conn.closed:
		return nil, false, addonCallInterrupted(risk)
	case <-ctx.Done():
		return nil, false, addonCallInterrupted(risk)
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
	_, forwarded := forwardedTool(manifest, tool.Name)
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
	case forwarded || service.CreatedAt >= install.CreatedAtMS || service.CatalogID == "":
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
	// A forwarding server is only ever asked for what the manifest declares:
	// an observed or guessed name would reach past it.
	if _, forwarded := manifest.Forwards[definition.Server]; forwarded {
		return definition, mcpFailure("mcp_tool_unknown", "")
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
// A refused connection is settled before this is asked.
func (a *App) addonRemoteFailure(ctx context.Context, sent bool, risk string, err error) error {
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
		return nil, flowUnsent(call, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5})
	}
	if call.AddonVersion != "" && install.Version != call.AddonVersion {
		return nil, flowUnsent(call, addonProblem{Code: "ops_preview_stale"})
	}
	if err := a.addonInvocationState(ctx, install); err != nil {
		return nil, flowUnsent(call, err)
	}
	manifest, err := install.manifest()
	if err != nil {
		return nil, flowUnsent(call, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5})
	}
	definition, err := addonToolDefinition(install, manifest, tool.Name)
	if err != nil {
		return nil, flowUnsent(call, err)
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
	d := addonDispatch{install: install, manifest: manifest, definition: definition, service: service, call: call,
		tool: tool.Name, args: args, meta: meta, timeout: timeout, en: en}
	attempt := a.dispatchAddonTool(ctx, d, credential, binding)
	// Only a tool the manifest declares as reading is sent again, once, with a
	// renewed token and only while it is the same authorization.
	if attempt.refused && attempt.err != nil && definition.Risk == "read" && binding.State == "authorized" && signedIn(service, binding) {
		next, renewed, err := a.renewRefused(ctx, service, call.Member, binding)
		if err != nil {
			return nil, err
		}
		defer next.Ops.Close()
		if renewed.AuthEpoch != binding.AuthEpoch || renewed.ItemID != binding.ItemID {
			return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
		}
		binding = renewed
		attempt = a.dispatchAddonTool(ctx, d, next, binding)
	}
	return a.settleAddonAttempt(ctx, d, binding, attempt)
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
		if strings.HasPrefix(code, "fetch_") {
			return safe, addonProblem{Code: hostFetchFailure(code, risk)}
		}
		// relay: the plugin's own words are the answer. listed: they are only
		// when the tool is forwarded to another product.
		var relay, listed bool
		switch code {
		case "mcp_input_invalid", "not_found", "ops_upstream_rejected",
			"server_sold_out", "server_insufficient_balance", "server_quota_exceeded", "server_release_blocked",
			"server_billing_unknown", "ops_readback_mismatch", "ops_preview_stale", "server_quote_expired":
			listed = true
		case "ops_permission_denied", "credential_rejected", "ops_outcome_unknown":
		default:
			code, relay = "ops_upstream_rejected", true
		}
		if code == "ops_outcome_unknown" && risk == "read" {
			code = "ops_upstream_rejected"
		}
		field := ""
		if code == "mcp_input_invalid" {
			field = mcpTrimRunes(result.Detail.Field, 128)
		}
		return safe, addonProblem{Code: code, Field: field, Relay: relay, listed: listed, said: string(safe)}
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
		// A connection that ended, or no longer covers this version, would only
		// produce a card nobody can carry out. A shared credential has none.
		if binding.ServiceID != "" {
			switch connectionStatus(install, manifest, service, binding, mcpNow()) {
			case "expired":
				return preview, mcpFailure("mcp_binding_expired", "")
			case "not_connected":
				return preview, mcpFailure("mcp_binding_required", "")
			}
		}
		active = &opsCredentialExecution{credential: credential, binding: binding}
	}
	if called, err := addonToolDefinition(install, manifest, tool.Name); err == nil {
		if _, ok := hostFetch(manifest, called.Server, active.binding.MethodID); ok {
			if err := a.addonFetchReady(ctx, install); err != nil {
				return preview, err
			}
		}
	}
	var old opsStoredPreview
	_ = json.Unmarshal(call.Preview, &old)
	preview.QuoteRef, preview.ServerQuote = old.QuoteRef, old.ServerQuote
	bindingVersion := []byte(strconv.FormatInt(active.binding.version(), 10))
	if definition.PreviewTool == "" {
		preview.Lines, err = a.opsCardLines(ctx, call, service, manifest, tool, args, *active, old)
		if err != nil {
			return preview, err
		}
		preview.PreviewHash = ext.OpsPreviewHash(tool.Name, args, []byte(opsDigest([]byte(install.Version), bindingVersion, nil)))
		return preview, nil
	}
	var envelope struct {
		Content json.RawMessage `json:"structuredContent"`
	}
	backing := mcpCatalogTool{Name: definition.PreviewTool, Risk: "read", ReadOnly: true}
	body, err := a.executeAddonTool(ctx, call, service, backing, args, false, active.credential, active.binding, old.addonFrozenPreview())
	if err != nil {
		_, err = a.explainMissingPermission(ctx, service, active.binding, a.agentLocaleOf(call.SessionID) == agenttext.EN, nil, err)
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
	reply, ok := a.askAddonReconcile(ctx, svc, install, call)
	if !ok {
		return
	}
	status := reply.Status
	if call.Via == "flow" {
		written := a.settleFlowReconcile(ctx, call.ID, status, reply.Result, reply.NotCreated)
		if !written || call.Status != "succeeded" {
			return // the arguments stay until an answer is written down
		}
	}
	if status != "succeeded" && status != "failed" {
		return
	}
	writeCtx := dbpolicy.WithCrossCut(ctx, "addon_exec.go", dbpolicy.CrossMerge)
	if call.Status == "succeeded" {
		// A run still has to look for a server its result did not name.
		_, _ = a.opsCalls().db.ExecContext(writeCtx, `UPDATE ops_calls SET args_ct=NULL WHERE id=? AND status='succeeded'
			AND NOT (via='flow' AND risk='cost' AND flow_created IS NULL)`, call.ID)
		return
	}
	call.Status, call.Code = status, ""
	call.retainArgs = status == "succeeded"
	// A success receipt already on record stays: registering what was made reads it.
	if len(call.Result) == 0 || opsRefused(call.Result) {
		call.Result = boundOpsResult(reply.Result, false, opsResultMaxBytes)
	}
	if status == "failed" {
		call.Code = "ops_upstream_rejected"
	}
	call.FinishedAt = mcpNow()
	if a.opsCalls().receipt(writeCtx, call, "unknown") == nil {
		a.logOpsCallToAction(ctx, call)
		a.emitOpsSettlement(ctx, call.ID)
	}
}

type addonReconciled struct {
	Status     string
	Result     json.RawMessage
	NotCreated bool
}

// askAddonReconcile asks a plugin what became of a call. It reports false when
// no answer was had.
func (a *App) askAddonReconcile(ctx context.Context, svc mcpService, install addonInstall, call opsCall) (addonReconciled, bool) {
	var none addonReconciled
	manifest, err := install.manifest()
	if err != nil || !manifest.Tools[call.Tool].Reconcilable || manifest.ReconcileTool == "" {
		return none, false
	}
	plain, ok, legacy := a.openMCP(call.ArgsCT, "ops-call-args|"+call.ID)
	if !ok || legacy {
		return none, false
	}
	arguments := json.RawMessage(plain)
	defer clear(arguments)
	var preview opsStoredPreview
	_ = json.Unmarshal(call.Preview, &preview)
	frozen := preview.addonFrozenPreview()
	defer clear(frozen)
	reconcile := map[string]any{"callId": call.ID, "tool": call.Tool, "status": call.Status, "arguments": arguments, "preview": frozen}
	ctx = context.WithValue(ctx, addonReconcileKey{}, reconcile)
	execute := a.executeOpsTool
	if call.Via == "flow" {
		execute = a.runOpsTool // what it created is read before anything is cut
	}
	raw, err := execute(ctx, call, svc, mcpCatalogTool{Name: manifest.ReconcileTool, Risk: "read"}, nil, false)
	if err != nil {
		return none, false
	}
	var response struct {
		Structured addonReconciled `json:"structuredContent"`
	}
	if json.Unmarshal(raw, &response) != nil {
		return none, false
	}
	switch response.Structured.Status {
	case "succeeded", "failed", "unknown":
		return response.Structured, true
	}
	return none, false
}
