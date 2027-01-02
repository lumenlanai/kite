package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

// Calling a plugin's tool. For a connection whose method is delivered by proxy
// the token goes to the host, which sends the plugin's requests itself.

// hostFetch reports whether the host has to send this server's requests.
func hostFetch(manifest *addon.Manifest, server, methodID string) (addon.ConnectMethod, bool) {
	method, ok := bindingMethod(manifest, methodID)
	return method, ok && manifest.Servers[server].URL == "" && method.Delivery.Mode == "proxy"
}

// addonFetchReady refuses a place that is known to be unable to send requests
// for a plugin. A computer that is offline, or a runner that does not answer,
// is judged again when the call is sent.
func (a *App) addonFetchReady(ctx context.Context, install addonInstall) error {
	outdated := addonProblem{Code: "connect_host_update_required"}
	switch install.RunKind {
	case "machine":
		if conn, online := a.hub.DaemonConn(install.RunMachineID.String); online && (conn.addonHost == nil || !conn.addonFetchCap) {
			return outdated
		}
	case "cloud":
		if client := a.addonRunner.Load(); client != nil {
			if !addonRunnerURL(client.url) {
				return addonProblem{Code: "runner_insecure"}
			}
			if header, reached := client.health(ctx); reached && !runnerFetches(header) {
				return outdated
			}
		}
	}
	return nil
}

type runnerAskedOnceKey struct{}

// withRunnerAskedOnce lets everything shown for one request share one answer
// about what the cloud runner can do. Sending a call always asks again.
func (a *App) withRunnerAskedOnce(ctx context.Context) context.Context {
	if ctx.Value(runnerAskedOnceKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, runnerAskedOnceKey{}, sync.OnceValue(func() error {
		return a.addonFetchReady(ctx, addonInstall{RunKind: "cloud"})
	}))
}

func runnerFetches(header http.Header) bool {
	for value := range strings.SplitSeq(header.Get(wire.AddonRunnerCapsHeader), ",") {
		if strings.TrimSpace(value) == wire.AddonRunnerCapFetch {
			return true
		}
	}
	return false
}

// fetchGrant says where the host may send a connection's token and how. The
// token is a copy the caller clears.
func fetchGrant(method addon.ConnectMethod, credential mcpCredential, secret, plain map[string][]byte) (wire.AddonFetch, []byte) {
	grant := wire.AddonFetch{Hosts: method.Delivery.Hosts}
	header := method.Delivery.Header
	if header != nil {
		grant.Header, grant.Prefix = header.Name, header.Prefix
	}
	if method.Type == "oauth" {
		if header == nil {
			grant.Header, grant.Prefix = "Authorization", "Bearer "
		}
		return grant, []byte(credential.AccessToken)
	}
	if header == nil {
		return grant, nil
	}
	value := secret[header.Field]
	if len(value) == 0 {
		value = plain[header.Field]
	}
	return grant, bytes.Clone(value)
}

// addonDispatch is what stays the same when a call is sent a second time.
type addonDispatch struct {
	install    addonInstall
	manifest   *addon.Manifest
	definition addon.Tool
	service    mcpService
	call       opsCall
	tool       string
	args       json.RawMessage
	meta       map[string]any
	timeout    int
	en         bool
	// file carries the single input file of an extractTool call.
	file            *wire.AddonFile
	fileHandler     bool
	fileSize        *int64
	fileOffset      int64
	fileResultLimit int
	invokeReqID     string
	// targetMachineID is the computer this call goes to when the plugin runs
	// on several; the row's run_machine_id only names the primary one.
	targetMachineID string
}

// addonAttempt is how one sending went. refused means the service did not
// accept the token or key; definite, that the call was therefore not carried out.
type addonAttempt struct {
	safe              json.RawMessage
	err               error
	refused, definite bool
}

func (a *App) dispatchAddonTool(ctx context.Context, d addonDispatch, credential mcpCredential, binding mcpBinding) addonAttempt {
	// Covers every caller of a notification plugin: agents, apps, automations
	// and cards approved earlier.
	if d.manifest.Notify != nil && a.notifyOutboundPaused() {
		return addonAttempt{err: addonProblem{Code: "notify_paused"}}
	}
	if d.invokeReqID == "" {
		d.invokeReqID = uuid.NewString()
	}
	if err := a.admitRecipient(ctx, d.install, d.manifest, binding); err != nil {
		return addonAttempt{err: err}
	}
	if d.file == nil {
		file, matched, err := a.prepareAddonToolFile(ctx, &d)
		if err != nil {
			return addonAttempt{err: err}
		}
		if matched {
			d.file, d.fileHandler = file, true
			if in, err := parseAddonExtractArgs(d.args); err == nil {
				d.fileOffset = in.Offset
			}
		}
	}
	if d.install.multiTarget() {
		if d.targetMachineID == "" {
			target, err := a.resolveAddonTarget(ctx, d.install, "", d.file != nil)
			if err != nil {
				return addonAttempt{err: err}
			}
			d.targetMachineID = target
		}
		d.install.RunMachineID = mcpNullableString(d.targetMachineID) // this copy only
	}
	var out addonAttempt
	var content json.RawMessage
	var cut bool
	service := d.service
	if server := d.manifest.Servers[d.definition.Server]; server.URL != "" {
		// The name changes here and nowhere earlier: confirmation, records and
		// argument digests are about the manifest's own tool.
		tool, args, ok := forwardCall(d.manifest, d.tool, d.args)
		if !ok {
			return addonAttempt{err: addonProblem{Code: "mcp_input_invalid"}}
		}
		execCtx, cancel := context.WithTimeout(ctx, time.Duration(d.timeout)*time.Second)
		defer cancel()
		var err error
		service, credential, err = a.addonRemoteService(execCtx, d.install, service, d.manifest, server, d.call.Member, credential)
		if err != nil {
			return addonAttempt{err: err}
		}
		// Session state is specific to this upstream and installed version.
		service.addonSessionKey = d.install.Version + "|" + d.definition.Server
		var sent bool
		err = a.mcp.upstream.withSession(execCtx, service, d.call.Member, binding.version(), credential, false, func(session mcpUpstreamSession) error {
			sent = true
			content, _, cut, err = a.mcp.upstream.rpc(execCtx, service, credential, session, "tools/call",
				map[string]any{"name": tool, "arguments": args, "_meta": d.meta}, true)
			return err
		})
		if err != nil {
			if binding.State == "authorized" && mcpUpstreamStatus(err, http.StatusUnauthorized) {
				return addonAttempt{err: err, refused: true, definite: true}
			}
			return addonAttempt{err: a.addonRemoteFailure(ctx, sent, d.definition.Risk, err)}
		}
	} else {
		content, out.refused, out.err = a.invokeLocalAddon(ctx, d, credential, binding)
		if out.err != nil {
			return out
		}
	}
	out.safe, out.err = formatAddonResult(content, addOnLabelFor(d.manifest.DisplayName, groupLocale(d.en)), d.definition.Risk, d.en, cut, credential)
	if d.fileHandler && len(out.safe) > 0 {
		limit := addonExtractResultMaxBytes
		if d.fileResultLimit > 0 && d.fileResultLimit < limit {
			limit = d.fileResultLimit
		}
		out.safe = boundAddonExtractResult(out.safe, d.en, limit, d.fileOffset)
		var problem addonProblem
		if errors.As(out.err, &problem) && problem.said != "" {
			problem.said = string(out.safe)
			out.err = problem
		}
	}
	out.err = relayForwarded(d, out.err)
	var problem addonProblem
	out.definite = errors.As(out.err, &problem) && problem.Code == "credential_rejected"
	return out
}

// relayForwarded keeps another product's words even when its code is one of ours.
func relayForwarded(d addonDispatch, err error) error {
	var problem addonProblem
	if _, forwarded := forwardedTool(d.manifest, d.tool); forwarded && errors.As(err, &problem) && problem.listed {
		problem.Relay = true
		return problem
	}
	return err
}

// invokeLocalAddon sends a call to the plugin's computer or the cloud runner.
// rejected reports that a request the host sent for it was answered 401.
func (a *App) invokeLocalAddon(ctx context.Context, d addonDispatch, credential mcpCredential, binding mcpBinding) (json.RawMessage, bool, error) {
	install := d.install
	if install.RunKind != "machine" && install.RunKind != "cloud" {
		return nil, false, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	localCtx, cancel := context.WithTimeout(ctx, time.Duration(d.timeout+10)*time.Second)
	defer cancel()
	// Secret fields travel sealed (or in the runner request body); the
	// rest go in _meta under the same key, and the host merges them.
	secretValues, plainValues := addonCredentialValues(d.manifest, credential)
	var grant *wire.AddonFetch
	var token []byte
	defer func() { clear(token) }()
	if method, ok := hostFetch(d.manifest, d.definition.Server, credential.method); ok {
		// A token the host sends is never handed to the plugin process.
		var fetch wire.AddonFetch
		fetch, token = fetchGrant(method, credential, secretValues, plainValues)
		if len(token) == 0 {
			return nil, false, mcpFailure("mcp_binding_required", "")
		}
		if method.Delivery.Header != nil {
			delete(plainValues, method.Delivery.Header.Field)
		}
		grant, secretValues = &fetch, nil
	}
	meta := make(map[string]any, len(d.meta)+1)
	for key, value := range d.meta {
		meta[key] = value
	}
	if len(plainValues) > 0 {
		meta[addonCredentialsMeta] = addonCredentialStrings(plainValues)
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, false, err
	}
	var secrets []byte
	if len(secretValues) > 0 {
		secrets, err = json.Marshal(addonCredentialStrings(secretValues))
		if err != nil {
			return nil, false, err
		}
		defer clear(secrets)
	}
	reqID := d.invokeReqID
	if reqID == "" {
		if d.file != nil && d.call.ID != "" {
			reqID = d.call.ID
		} else {
			reqID = uuid.NewString()
		}
	}
	invoke := wire.AddonInvoke{
		ReqID: reqID, InstallID: install.ID, Version: install.Version, PackageSha256: installPackageSHA(install, a.addonPlatform(install)),
		Server: d.definition.Server, Tool: d.tool, Arguments: d.args, Meta: metaJSON, TimeoutMs: d.timeout * 1000, File: d.file,
	}
	if install.RunKind == "machine" {
		invoke.Fetch = grant
		onFileSize := func(size int64) {
			if d.fileSize != nil && size > 0 {
				*d.fileSize = size
			}
		}
		return a.addonInvokeDaemon(localCtx, install, binding, d.definition.Risk, invoke, secrets, token, onFileSize)
	}
	var fetch *addonRunnerFetch
	start := time.Now()
	if grant != nil {
		value, err := json.Marshal(string(token))
		if err != nil {
			a.observeCredential(credentialPhaseSeal, binding, start, err)
			return nil, false, err
		}
		defer clear(value)
		fetch = &addonRunnerFetch{Hosts: grant.Hosts, Header: grant.Header, Prefix: grant.Prefix, Value: value}
	}
	if len(secrets) > 0 || fetch != nil {
		a.observeCredential(credentialPhaseSeal, binding, start, nil)
	}
	key := addonPendingKey{id: invoke.ReqID}
	a.addonInvokes.add(key, install.ID, install.Version, invoke.PackageSha256)
	defer a.addonInvokes.remove(key)
	current, loadErr := a.addons.getInstall(localCtx, install.ID)
	if loadErr != nil || current.Version != install.Version || current.RunKind != "cloud" ||
		!strings.EqualFold(installPackageSHA(current, addonRunnerPlatform), invoke.PackageSha256) {
		return nil, false, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
	}
	if err := a.addonInvocationState(localCtx, current); err != nil {
		return nil, false, err
	}
	budget, enough := addonBudget(localCtx, invoke.TimeoutMs)
	if !enough {
		return nil, false, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
	}
	invoke.BudgetMs = budget
	reply, callErr := a.addonRunnerRequest(localCtx, install, &invoke, secrets, fetch)
	if callErr != nil {
		var problem addonProblem
		if errors.As(callErr, &problem) {
			return nil, false, callErr
		}
		interrupted := addonCallInterrupted(d.definition.Risk)
		var unknown addonProblem
		if errors.As(interrupted, &unknown) && errors.Is(callErr, errRunnerNotReached) {
			unknown.unanswered = false
			interrupted = unknown
		}
		return nil, false, interrupted
	}
	if d.fileSize != nil && reply.Result.FileSize > 0 {
		*d.fileSize = reply.Result.FileSize
	}
	content, err := addonResult(reply.Result, d.definition.Risk)
	return content, fetch != nil && reply.Result.CredentialRejected, err
}

// renewRefused renews a signed-in connection whose token was just refused. It
// stops waiting when ctx ends; a renewal already sent still finishes and is
// written.
func (a *App) renewRefused(ctx context.Context, service mcpService, member string, binding mcpBinding) (mcpCredential, mcpBinding, error) {
	type renewed struct {
		credential mcpCredential
		binding    mcpBinding
		err        error
	}
	done := make(chan renewed, 1)
	go func() {
		credential, next, err := a.credentialFor(ctx, service, member, binding.UpdatedAt)
		done <- renewed{credential, next, err}
	}()
	select {
	case r := <-done:
		return r.credential, r.binding, r.err
	case <-ctx.Done():
		return mcpCredential{}, mcpBinding{}, mcpError{code: "connect_refresh_unavailable", retryAfterSec: int(renewRetryAfter.Seconds())}
	}
}

// settleAddonAttempt records that a connection was refused and says what that
// means for the caller. Nothing here sends the call again.
func (a *App) settleAddonAttempt(ctx context.Context, d addonDispatch, binding mcpBinding, r addonAttempt) (json.RawMessage, error) {
	var problem addonProblem
	errors.As(r.err, &problem)
	code := problem.Code
	if binding.State != "authorized" {
		// A value being tried before it is saved has no connection to record on.
		if r.refused && code == "ops_permission_denied" {
			return r.safe, addonProblem{Code: "credential_rejected"}
		}
		return r.safe, r.err
	}
	read := d.definition.Risk == "read"
	signed := signedIn(d.service, binding)
	var lost error
	switch {
	case !r.refused:
		// The plugin's own answer is what the caller gets once it is recorded.
		if code == "credential_rejected" {
			lost = a.expireAddonKey(ctx, binding)
		}
	case !signed:
		lost = a.expireAddonKey(ctx, binding)
	case read:
		if r.err != nil {
			lost = a.expireAddonKey(ctx, binding)
		}
	case r.err != nil:
		// Renew for the next call; this one is not repeated.
		credential, _, err := a.renewRefused(ctx, d.service, d.call.Member, binding)
		credential.Ops.Close()
		if mcpFailureCode(err) == "mcp_binding_expired" {
			lost = err
		}
	}
	var recorded mcpError
	if lost != nil && !errors.As(lost, &recorded) {
		return nil, lost
	}
	switch {
	case !r.refused || r.err == nil:
		return r.safe, r.err
	case !read && !r.definite:
		return nil, addonProblem{Code: "connect_outcome_unknown"}
	case code == "credential_rejected":
		return r.safe, r.err
	case lost != nil:
		return nil, lost
	}
	return nil, addonProblem{Code: "ops_upstream_rejected"}
}

// hostFetchFailure turns a host request error that a plugin passed on as its
// result into a code people are told about.
func hostFetchFailure(code, risk string) string {
	switch code {
	case "fetch_host_denied", "fetch_request_invalid":
		return "ops_upstream_rejected" // refused before it was sent
	}
	if risk != "read" {
		return "ops_outcome_unknown"
	}
	switch code {
	case "fetch_timeout", "fetch_ticket_invalid":
		return "mcp_upstream_timeout"
	case "fetch_failed":
		return "mcp_upstream_unreachable"
	case "fetch_busy":
		return "plugin_unavailable"
	}
	return "ops_upstream_rejected"
}
