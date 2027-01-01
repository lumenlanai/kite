package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

const appStateMaxBytes = 64 << 10

func (a *App) registerAppRoutes(router *gin.Engine, web *gin.RouterGroup) {
	router.GET("/v1/apps/views/:ticket", a.httpAppView)
	web.POST("/apps/:installId/views/:view", a.postAppViewOpen)
	web.POST("/apps/:installId/calls", a.postAppCall)
	web.GET("/apps/:installId/calls/:callId", a.getAppCall)
	web.GET("/apps/:installId/state/:view", a.getAppState)
	web.PUT("/apps/:installId/state/:view", a.putAppState)
	web.GET("/apps/:installId/links", a.httpGetAppLinks)
	web.PUT("/apps/:installId/links", a.httpPutAppLinks)
}

func appErrorCode(err error) (code, field, reason string) {
	var addonErr addonProblem
	if errors.As(err, &addonErr) {
		return addonErr.Code, addonErr.Field, addonErr.Reason
	}
	var failure mcpError
	if errors.As(err, &failure) {
		return failure.code, failure.field, ""
	}
	return mcpFailureCode(err), opsInputField(err), ""
}

func appHTTPStatus(code string) int {
	switch code {
	case wire.AppErrNotFound, wire.AppErrCallNotFound, "mcp_tool_unknown", "not_found":
		return http.StatusNotFound
	case wire.AppErrDisabled, wire.AppErrViewUnavailable, wire.AppErrMachineOffline, wire.AppErrMachineUpdateRequired,
		wire.AppErrPackageMissing, "plugin_preview_stale", "ops_preview_stale", "ops_call_settled", "ops_policy_stale":
		return http.StatusConflict
	case wire.AppErrStateTooLarge:
		return http.StatusRequestEntityTooLarge
	case wire.AppErrStateRateLimited, wire.AppErrRateLimited:
		return http.StatusTooManyRequests
	case "mcp_scope_forbidden", "ops_not_allowed", "ops_not_approver", wire.AppErrPermissionRequired:
		return http.StatusForbidden
	case "mcp_input_invalid", "invalid_arguments", "mcp_machine_not_owned":
		return http.StatusBadRequest
	case "plugin_unavailable", "mcp_feature_off", "mcp_vault_unreachable":
		return http.StatusServiceUnavailable
	default:
		return addonHTTPStatus(code)
	}
}

func writeAppError(c *gin.Context, err error) {
	code, field, reason := appErrorCode(err)
	status := appHTTPStatus(code)
	body := gin.H{"code": code}
	if field != "" {
		body["field"] = field
	}
	if reason != "" {
		body["reason"] = reason
	}
	c.JSON(status, body)
}

func (a *App) appInstallRevoked(ctx context.Context, install addonInstall) error {
	if install.State == "revoked" {
		return addonProblem{Code: "plugin_revoked", AvailableVersion: install.AvailableVersion.String}
	}
	revoked, err := a.addonReleaseRevoked(ctx, install.Name, install.Version)
	if err != nil {
		return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if revoked {
		return addonProblem{Code: "plugin_revoked"}
	}
	return nil
}

func (a *App) appInstallFor(ctx context.Context, actor, installID string) (addonInstall, mcpService, *addon.Manifest, error) {
	notFound := addonProblem{Code: wire.AppErrNotFound}
	if a.addons.db == nil || installID == "" || strings.HasPrefix(installID, "mcp_") || strings.HasPrefix(installID, "skill_") {
		return addonInstall{}, mcpService{}, nil, notFound
	}
	install, err := a.addons.getInstall(ctx, installID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return install, mcpService{}, nil, notFound
		}
		return install, mcpService{}, nil, err
	}
	service, err := a.mcp.store.serviceForAddon(ctx, install.ID)
	if err != nil {
		return install, service, nil, notFound
	}
	policy, err := a.mcpScopeFor(ctx, actor)
	if err != nil || !mcpServiceVisible(service, actor, policy) {
		return install, service, nil, notFound
	}
	manifest, err := install.manifest()
	if err != nil {
		return install, service, nil, notFound
	}
	return install, service, manifest, nil
}

func (a *App) appManifestView(manifest *addon.Manifest, name string) (addon.AppView, bool) {
	if manifest == nil || manifest.App == nil {
		return addon.AppView{}, false
	}
	for _, view := range manifest.App.Views {
		if view.Name == name {
			return view, true
		}
	}
	return addon.AppView{}, false
}

func (a *App) appViewRecord(install addonInstall, name string) (appViewRecord, bool) {
	for _, view := range install.appViews() {
		if view.Name == name {
			return view, true
		}
	}
	return appViewRecord{}, false
}

func (a *App) appViewBody(ctx context.Context, install addonInstall, record appViewRecord) ([]byte, error) {
	if addonLocalMachine(install.Origin) != "" {
		return a.localAddonView(ctx, install, record.File, record.Sha256)
	}
	body, err := a.addons.getUIView(ctx, record.Sha256)
	if err != nil {
		return nil, addonProblem{Code: wire.AppErrViewUnavailable}
	}
	sum := sha256.Sum256(body)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), record.Sha256) || addon.CheckView(body) != nil {
		return nil, addonProblem{Code: wire.AppErrViewUnavailable}
	}
	return body, nil
}

func (a *App) appViewOrigin() string {
	if a.cfg != nil {
		if origins := make([]string, 0, len(a.cfg.WebOrigins)); len(a.cfg.WebOrigins) > 0 {
			for _, origin := range a.cfg.WebOrigins {
				if origin = strings.TrimSpace(origin); origin != "" {
					origins = append(origins, origin)
				}
			}
			if len(origins) > 0 {
				return strings.Join(origins, " ")
			}
		}
		if parsed, err := url.Parse(a.cfg.WebAppBaseURL); err == nil && parsed.Scheme != "" && parsed.Host != "" {
			return parsed.Scheme + "://" + parsed.Host
		}
	}
	return "'none'"
}

func (a *App) appViewCSP() string {
	return "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; " +
		"img-src data: blob:; font-src data:; media-src data: blob:; connect-src 'none'; frame-src 'none'; worker-src 'none'; " +
		"object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors " + a.appViewOrigin()
}

func (a *App) setAppViewHeaders(c *gin.Context) {
	c.Header("Content-Type", "text/html; charset=utf-8")
	c.Header("Content-Security-Policy", a.appViewCSP())
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("Cross-Origin-Resource-Policy", "same-origin")
	c.Header("Permissions-Policy", "camera=(), microphone=(), geolocation=(), clipboard-read=(), payment=(), usb=()")
}

func (a *App) postAppViewOpen(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	viewParam := c.Param("view")
	view, suffix := strings.CutSuffix(viewParam, ":open")
	if !suffix {
		writeAppError(c, addonProblem{Code: wire.AppErrNotFound})
		return
	}
	ctx := c.Request.Context()
	install, service, manifest, err := a.appInstallFor(ctx, actor, c.Param("installId"))
	if err != nil {
		writeAppError(c, err)
		return
	}
	_ = service
	if err := a.appInstallRevoked(ctx, install); err != nil {
		var addonErr addonProblem
		if errors.As(err, &addonErr) && addonErr.Code == "plugin_revoked" {
			err = addonProblem{Code: wire.AppErrDisabled}
		}
		writeAppError(c, err)
		return
	}
	if install.State == "disabled" {
		writeAppError(c, addonProblem{Code: wire.AppErrDisabled})
		return
	}
	if _, found := a.appManifestView(manifest, view); !found {
		writeAppError(c, addonProblem{Code: wire.AppErrViewUnavailable})
		return
	}
	record, found := a.appViewRecord(install, view)
	if !found {
		writeAppError(c, addonProblem{Code: wire.AppErrViewUnavailable})
		return
	}
	body, err := a.appViewBody(ctx, install, record)
	if err != nil {
		writeAppError(c, err)
		return
	}
	token, expires, err := a.appTickets.issue(appViewTicket{
		Owner: actor, InstallID: install.ID, View: view, Sha256: record.Sha256,
	}, body)
	if err != nil {
		writeAppError(c, addonProblem{Code: "app_store_down"})
		return
	}
	c.JSON(http.StatusOK, wire.AppViewTicket{
		URL: "/v1/apps/views/" + token, ExpiresAt: expires.UTC().Format(time.RFC3339Nano),
		Sha256: record.Sha256, Version: install.Version,
	})
}

func (a *App) httpAppView(c *gin.Context) {
	ticket, ok := a.appTickets.redeem(c.Param("ticket"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"code": wire.AppErrViewUnavailable})
		return
	}
	body, hasBody := ticket.body, len(ticket.body) > 0
	ctx := c.Request.Context()
	install, _, manifest, err := a.appInstallFor(ctx, ticket.Owner, ticket.InstallID)
	if err != nil || install.State == "disabled" || a.appInstallRevoked(ctx, install) != nil {
		c.JSON(http.StatusNotFound, gin.H{"code": wire.AppErrViewUnavailable})
		return
	}
	if _, found := a.appManifestView(manifest, ticket.View); !found {
		c.JSON(http.StatusNotFound, gin.H{"code": wire.AppErrViewUnavailable})
		return
	}
	record, found := a.appViewRecord(install, ticket.View)
	if !found || !strings.EqualFold(record.Sha256, ticket.Sha256) {
		c.JSON(http.StatusNotFound, gin.H{"code": wire.AppErrViewUnavailable})
		return
	}
	if !hasBody {
		body, err = a.appViewBody(ctx, install, record)
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"code": wire.AppErrViewUnavailable})
			return
		}
	} else {
		sum := sha256.Sum256(body)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), ticket.Sha256) {
			c.JSON(http.StatusNotFound, gin.H{"code": wire.AppErrViewUnavailable})
			return
		}
	}
	a.setAppViewHeaders(c)
	c.Status(http.StatusOK)
	_, _ = c.Writer.Write(body)
}

func (a *App) postAppCall(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	install, service, manifest, err := a.appInstallFor(ctx, actor, c.Param("installId"))
	if err != nil {
		writeAppError(c, err)
		return
	}
	var req wire.AppCallRequest
	if decodeStrictJSONBody(c, 128<<10, &req) != nil || strings.TrimSpace(req.Name) == "" || len(req.IdempotencyKey) > 64 {
		c.JSON(http.StatusBadRequest, gin.H{"code": "mcp_input_invalid"})
		return
	}
	if len(req.Arguments) == 0 {
		req.Arguments = json.RawMessage(`{}`)
	}
	if strings.TrimSpace(string(req.Arguments)) == "null" {
		req.Arguments = json.RawMessage(`{}`)
	}
	args, err := normalizedOpsArgs(req.Arguments)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "mcp_input_invalid"})
		return
	}
	if manifest.App == nil {
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "failed", Code: "mcp_tool_unknown"})
		return
	}
	if req.View != "" {
		if _, found := a.appManifestView(manifest, req.View); !found {
			c.JSON(http.StatusOK, wire.AppCallReply{Status: "failed", Code: wire.AppErrViewUnavailable})
			return
		}
	}
	identity := appIdentityOf(install)
	identity.view = req.View
	if install.State != "active" || a.appInstallRevoked(ctx, install) != nil {
		a.auditAppWriteDenied(actor, identity, manifest, req.Name)
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "failed", Code: wire.AppErrUnavailable})
		return
	}
	if !a.appCallRate.allowAppCall(actor, install.ID, time.Now()) {
		a.auditAppWriteDenied(actor, identity, manifest, req.Name)
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "failed", Code: wire.AppErrRateLimited})
		return
	}
	targets, err := a.expandAppUses(ctx, actor, install, manifest, service)
	if err != nil {
		writeAppError(c, err)
		return
	}
	target, found := targets[req.Name]
	if !found {
		a.auditAppUndeclared(actor, identity, req.Name, req.View)
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "failed", Code: wire.AppErrToolUndeclared})
		return
	}
	if target.blocked != nil {
		a.auditDependencyBlocked(actor, identity, req.Name, req.View, *target.blocked)
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "failed", Code: "plugin_dependency_unavailable"})
		return
	}
	if target.permission != "" {
		if err := a.checkAppPermission(ctx, actor, identity, req.Name, target.permission); err != nil {
			c.JSON(http.StatusOK, wire.AppCallReply{Status: "failed", Code: mcpFailureCode(err), Result: appFailureResult(err)})
			return
		}
	}
	if target.core {
		key := appWriteKey(install.ID, req.IdempotencyKey)
		c.JSON(http.StatusOK, a.runAppCoreCall(ctx, actor, identity, req.Name, args, key))
		return
	}
	callRaw, _ := json.Marshal(wire.MCPServicesCall{Name: target.tool.ExposedName, Arguments: args})
	en := a.accountAgentLocale(actor) == agenttext.EN
	raw, denied, confirmation := a.mcpServicesCall(ctx, mcpSessionIdentity{
		member: actor, attended: true, en: en, via: "app", app: identity, idemKey: req.IdempotencyKey,
		appTarget: &appDispatchTarget{serviceID: target.service.ID, installID: target.service.AddonInstallID, toolName: target.tool.Name},
	}, "", "", callRaw)
	if denied != nil {
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "failed", Code: appCallDeniedCode(denied), Detail: appDeniedDetail(raw, denied),
			Result: a.appPolicyOffResult(denied, target)})
		return
	}
	if confirmation != nil {
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "needs_confirmation", CallID: confirmation.CallID, Decision: confirmation})
		return
	}
	c.JSON(http.StatusOK, appCallReplyFromRaw(raw))
}

func appCallReplyFromRaw(raw json.RawMessage) wire.AppCallReply {
	var envelope struct {
		Structured json.RawMessage `json:"structuredContent"`
		IsError    bool            `json:"isError"`
	}
	if json.Unmarshal(raw, &envelope) == nil && envelope.IsError {
		var failure struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(envelope.Structured, &failure)
		code := failure.Code
		if code == "" {
			code = "mcp_tool_failed"
		}
		return wire.AppCallReply{Status: "failed", Code: code, Result: raw, Detail: appResultDetail(raw)}
	}
	return wire.AppCallReply{Status: "done", Result: raw}
}

func (a *App) getAppCall(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	install, _, _, err := a.appInstallFor(ctx, actor, c.Param("installId"))
	if err != nil {
		writeAppError(c, err)
		return
	}
	callID := c.Param("callId")
	if isApprovalRef(callID) {
		d, found, err := a.decisions.GetDecision(ctx, actor, callID)
		if err != nil || !found {
			c.JSON(http.StatusNotFound, gin.H{"code": wire.AppErrCallNotFound})
			return
		}
		ap, ok := a.approvalOf(callID)
		if !ok || ap.Owner != actor || d.Owner != actor || ap.Payload.App == nil || ap.Payload.App.InstallID != install.ID {
			c.JSON(http.StatusNotFound, gin.H{"code": wire.AppErrCallNotFound})
			return
		}
		c.JSON(http.StatusOK, a.appApprovalReply(d, ap))
		return
	}
	call, err := a.opsCalls().get(ctx, callID)
	if err != nil || call.AppInstallID != install.ID || call.Member != actor {
		c.JSON(http.StatusNotFound, gin.H{"code": wire.AppErrCallNotFound})
		return
	}
	ids, _ := a.opsCalls().listDecisions(ctx, call.ID)
	switch call.Status {
	case "awaiting_confirmation":
		confirmation := opsConfirmationForCall(call, ids)
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "needs_confirmation", CallID: call.ID, Decision: &confirmation})
	case "confirmed", "running":
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "failed", Code: wire.AppErrCallInProgress})
	case "succeeded":
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "done", Result: call.Result})
	case "rejected":
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "failed", Code: wire.AppErrCallRejected, Result: call.Result, Detail: appResultDetail(call.Result)})
	case "expired":
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "failed", Code: wire.AppErrCallExpired, Result: call.Result, Detail: appResultDetail(call.Result)})
	default:
		code := call.Code
		if code == "" {
			code = "mcp_tool_failed"
		}
		c.JSON(http.StatusOK, wire.AppCallReply{Status: "failed", Code: code, Result: call.Result, Detail: appResultDetail(call.Result)})
	}
}

func (a *App) appStateView(c *gin.Context, actor string, install addonInstall, manifest *addon.Manifest) (string, bool) {
	view := c.Param("view")
	if _, found := a.appManifestView(manifest, view); !found {
		writeAppError(c, addonProblem{Code: wire.AppErrNotFound})
		return "", false
	}
	return view, true
}

func (a *App) getAppState(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	install, _, manifest, err := a.appInstallFor(ctx, actor, c.Param("installId"))
	if err != nil {
		writeAppError(c, err)
		return
	}
	view, ok := a.appStateView(c, actor, install, manifest)
	if !ok {
		return
	}
	body, err := a.addons.getAppState(ctx, actor, install.ID, view)
	if errors.Is(err, sql.ErrNoRows) {
		body = json.RawMessage("null")
	} else if err != nil {
		writeAppError(c, addonProblem{Code: wire.AppErrStoreDown})
		return
	}
	c.JSON(http.StatusOK, wire.AppStateView{State: body, MaxBytes: appStateMaxBytes})
}

func (a *App) putAppState(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	install, _, manifest, err := a.appInstallFor(ctx, actor, c.Param("installId"))
	if err != nil {
		writeAppError(c, err)
		return
	}
	view, ok := a.appStateView(c, actor, install, manifest)
	if !ok {
		return
	}
	var input struct {
		State json.RawMessage `json:"state"`
	}
	if decodeStrictJSONBody(c, 256<<10, &input) != nil || len(input.State) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"code": "mcp_input_invalid"})
		return
	}
	var compact bytes.Buffer
	if json.Compact(&compact, input.State) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "mcp_input_invalid"})
		return
	}
	body := json.RawMessage(compact.Bytes())
	if len(body) > appStateMaxBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"code": wire.AppErrStateTooLarge})
		return
	}
	rateKey := actor + "\x00" + install.ID + "\x00" + view
	if !a.appStateRate.allow(rateKey, 1, time.Second, time.Now()) {
		c.JSON(http.StatusTooManyRequests, gin.H{"code": wire.AppErrStateRateLimited})
		return
	}
	if err := a.addons.putAppState(ctx, actor, install.ID, view, body, time.Now()); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeAppError(c, addonProblem{Code: wire.AppErrNotFound})
			return
		}
		writeAppError(c, addonProblem{Code: wire.AppErrStoreDown})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
