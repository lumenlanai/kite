package relay

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) registerOpsRoutes(web *gin.RouterGroup) {
	if a.cfg.opsOff || a.cfg.mcpServicesOff {
		return
	}
	web.GET("/ops/catalog", a.getOpsCatalog)
	web.POST("/ops/credentials", a.postOpsCredentials)
	web.GET("/ops/overview", a.getOpsOverview)
	web.GET("/ops/connections/:serviceId/resources", a.getOpsResources)
	web.PATCH("/ops/connections/:serviceId/policy", a.patchOpsPolicy)
	web.GET("/ops/calls", a.getOpsCalls)
	web.POST("/ops/connections", a.postOpsConnection)
	web.POST("/ops/connections/:serviceId/test", a.testOpsConnection)
	web.POST("/ops/connections/:serviceId", a.activateOpsConnection)
	web.DELETE("/ops/connections/:serviceId", a.deletePendingOpsConnection)
	web.POST("/ops/calls", a.postOpsCall)
	web.POST("/ops/calls/:id/confirm", func(c *gin.Context) { a.postOpsAnswer(c, false) })
	web.POST("/ops/calls/:id/reject", func(c *gin.Context) { a.postOpsAnswer(c, true) })
}

func (a *App) opsViews(ctx context.Context) []wire.OpsCatalogEntry {
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	a.addons.mu.RUnlock()
	names := make(map[string]bool)
	if index != nil {
		for _, release := range index.Plugins {
			names[release.Name] = true
		}
		for _, builtin := range index.Builtin {
			names[builtin.Name] = true
		}
	}
	for _, pin := range a.opsPins() {
		names[pin.Name] = true
	}
	views := make([]wire.OpsCatalogEntry, 0, len(names))
	_, cloud := a.mcpCredentialVault().(ext.OpsVaultBinding)
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for _, name := range slices.Sorted(maps.Keys(names)) {
		_, entry, err := a.opsCatalogCandidate(ctx, name)
		if err != nil {
			continue
		}
		view := wire.OpsCatalogEntry{
			ID: entry.ID, Name: entry.Name, Blurb: entry.Blurb, Source: entry.Source,
			AuthKind: entry.Auth.Kind, Fields: make([]wire.OpsCredField, 0, len(entry.Auth.Fields)),
			Provides: entry.Provides, Help: entry.Auth.Help, CloudServers: cloud && entry.Standard["create_server"] != "",
			Tools: make([]wire.OpsToolView, 0, len(entry.Tools)),
		}
		for _, field := range entry.Auth.Fields {
			view.Fields = append(view.Fields, field.OpsCredField)
		}
		for _, tool := range entry.Tools {
			if !tool.Internal {
				view.Tools = append(view.Tools, wire.OpsToolView{Name: tool.Name, Label: tool.Label, Risk: tool.Risk})
			}
		}
		views = append(views, view)
	}
	return views
}

func (a *App) getOpsCatalog(c *gin.Context) {
	if _, ok := a.mcpWebActor(c, false); ok {
		c.JSON(http.StatusOK, gin.H{"entries": a.opsViews(c.Request.Context())})
	}
}

func (a *App) getOpsOverview(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	value, err := a.opsOverview(c.Request.Context(), actor, c.Query("scope"), c.Query("refresh") == "1", nil)
	writeOpsReply(c, value, err)
}

func (a *App) getOpsResources(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	view, err := a.opsResources(c.Request.Context(), actor, c.Param("serviceId"), c.Query("kind"), c.Query("cursor"), nil)
	writeOpsReply(c, view, err)
}

func (a *App) opsAuditAccess(actor string) (ext.AuditQuery, error) {
	if !a.hasTeamPolicy() {
		return ext.AuditQuery{Actor: actor}, nil
	}
	return a.teamPolicy().TeamAuditOwnerQuery(actor)
}

func (a *App) listOpsCalls(ctx context.Context, actor string, filters opsFilters) (wire.OpsCallsPage, error) {
	page := wire.OpsCallsPage{Calls: make([]wire.OpsCallView, 0, opsPageSize)}
	if filters.InstallID != "" {
		_, service, _, err := a.getAddon(ctx, actor, filters.InstallID, false)
		if err != nil {
			return page, err
		}
		if filters.ServiceID != "" && filters.ServiceID != service.ID {
			return page, mcpFailure("mcp_input_invalid", "installId")
		}
		filters.ServiceID = service.ID
	}
	access, err := a.opsAuditAccess(actor)
	if err != nil {
		return page, err
	}
	var since time.Time
	if filters.Since != "" {
		if since, err = time.Parse(time.RFC3339, filters.Since); err != nil {
			return page, mcpFailure("mcp_input_invalid", "since")
		}
	}
	var before opsCall
	if filters.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(filters.Cursor)
		if err != nil || len(raw) > 256 || json.Unmarshal(raw, &before) != nil ||
			!strings.HasPrefix(before.ID, "oc_") || len(before.ID) != 29 || before.CreatedAt <= 0 {
			return page, mcpFailure("mcp_input_invalid", "cursor")
		}
	}
	var sinceMS int64
	if !since.IsZero() {
		sinceMS = since.UnixMilli()
	}
	calls, err := a.opsCalls().list(ctx, access, filters, sinceMS, before)
	if err != nil {
		return page, err
	}
	if len(calls) > opsPageSize {
		last := calls[opsPageSize-1]
		raw, _ := json.Marshal(struct {
			ID        string
			CreatedAt int64
		}{last.ID, last.CreatedAt})
		page.Next = base64.RawURLEncoding.EncodeToString(raw)
		calls = calls[:opsPageSize]
	}
	services := make(map[string]mcpService)
	for _, call := range calls {
		svc, ok := services[call.ServiceID]
		if !ok && call.ServiceID != "" {
			svc, _ = a.mcp.store.getService(ctx, call.ServiceID)
			services[call.ServiceID] = svc
		}
		page.Calls = append(page.Calls, a.opsCallView(call, svc, actor))
	}
	return page, nil
}

func (a *App) getOpsCalls(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	filters := opsFilters{
		InstallID: c.Query("installId"),
		ServiceID: c.Query("serviceId"), Member: c.Query("member"), SessionID: c.Query("sessionId"),
		ActionID: c.Query("actionId"), Since: c.Query("since"), Cursor: c.Query("cursor"),
	}
	page, err := a.listOpsCalls(c.Request.Context(), actor, filters)
	writeOpsReply(c, page, err)
}

type opsConnectionInput struct {
	CatalogID      string            `json:"catalogId"`
	Scope          wire.MCPSource    `json:"scope"`
	ScopeID        string            `json:"scopeId"`
	Fields         map[string]string `json:"fields"`
	WriteMode      string            `json:"writeMode"`
	Policy         *wire.OpsPolicy   `json:"policy"`
	EgressMachine  string            `json:"egressMachineId"`
	IdempotencyKey string            `json:"idempotencyKey"`
	ReplaceService string            `json:"replaceServiceId"`
}

func (a *App) postOpsConnection(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var input opsConnectionInput
	if decodeStrictJSONBody(c, 80<<10, &input) != nil {
		writeOpsReply(c, nil, mcpFailure("mcp_input_invalid", ""))
		return
	}
	result, err := a.createOpsConnection(c.Request.Context(), actor, input)
	writeOpsReply(c, result, err)
}

func (a *App) createOpsConnection(ctx context.Context, actor string, input opsConnectionInput) (gin.H, error) {
	candidate, entry, err := a.opsCatalogCandidate(ctx, input.CatalogID)
	if err != nil {
		return nil, err
	}
	if len(input.Fields) > 0 && input.Scope != "" && input.Scope != "user" {
		return nil, mcpFailure("mcp_scope_forbidden", "")
	}
	_, cloud := a.mcpCredentialVault().(ext.OpsVaultBinding)
	// The cloud edition takes the credential from the vault; a local relay
	// needs every credential field of the plugin, and nothing else.
	spec := opsCredentialSpec(entry)
	if cloud && len(input.Fields) != 0 || !cloud && len(input.Fields) != len(spec.Fields) {
		return nil, mcpFailure("mcp_input_invalid", "fields")
	}
	if !cloud {
		for key := range spec.Fields {
			if value, found := input.Fields[key]; !found || !validMCPToken(value) {
				return nil, mcpFailure("mcp_input_invalid", "fields")
			}
		}
	}
	if input.ReplaceService != "" {
		service, err := a.mcpAdminService(ctx, actor, input.ReplaceService)
		if err != nil {
			return nil, err
		}
		installed, ok := a.opsCatalogEntryFor(ctx, service)
		if !ok || installed.ID != entry.ID || service.Scope != "user" || service.ScopeID != actor {
			return nil, mcpFailure("mcp_service_not_found", "")
		}
		if len(input.Fields) > 0 {
			if err := a.saveLocalOpsFields(ctx, service, actor, input.Fields, true); err != nil {
				return nil, err
			}
		}
		return opsBegunResult(service), nil
	}
	policy := defaultOpsPolicy()
	if input.Policy != nil {
		policy = *input.Policy
	} else if input.WriteMode != "" {
		if input.WriteMode != "direct" && input.WriteMode != "ask" {
			return nil, mcpFailure("mcp_input_invalid", "writeMode")
		}
		policy.Write = input.WriteMode
	}
	request := addonInstallInput{Name: entry.ID, Scope: input.Scope, ScopeID: input.ScopeID, Policy: policy, IdempotencyKey: input.IdempotencyKey}
	if cloud && entry.Standard["create_server"] != "" {
		// The cloud edition keeps the servers this connection creates under one
		// target; the web page carries it into server setup.
		request.serverKey = &ext.OpsServerKey{TargetID: "srv_" + strings.ReplaceAll(uuid.NewString(), "-", "")}
	}
	// installAddon resolves an existing same-origin install before checking
	// prefix availability for a new one.
	preview := candidate.preview(request)
	request.PreviewHash = preview.PreviewHash
	switch {
	case input.EgressMachine != "":
		request.RunOn = wire.PluginRunOn{Kind: "machine", MachineID: input.EgressMachine}
	case slices.Contains(preview.Permissions.RunOptions, "cloud"):
		request.RunOn = wire.PluginRunOn{Kind: "cloud"}
	}
	result, err := a.installAddon(ctx, mcpCaller{member: actor, via: "web"}, request)
	if err != nil {
		return nil, err
	}
	if result.Plugin == nil {
		return nil, mcpFailure("mcp_service_not_found", "")
	}
	service, err := a.mcpAdminService(ctx, actor, result.Plugin.ServiceID)
	if err != nil {
		return nil, err
	}
	if len(input.Fields) > 0 {
		if service.Scope != "user" {
			return nil, mcpFailure("mcp_scope_forbidden", "")
		}
		if err := a.saveLocalOpsFields(ctx, service, actor, input.Fields, false); err != nil {
			return nil, err
		}
	}
	return opsBegunResult(service), nil
}

func (a *App) saveLocalOpsFields(ctx context.Context, service mcpService, actor string, fields map[string]string, replace bool) error {
	plain, err := json.Marshal(map[string]any{"v": 2, "fields": fields})
	if err != nil {
		return err
	}
	defer clear(plain)
	ct, err := a.sealMCP(bindingMCPAAD(service.ID, actor), string(plain))
	if err != nil {
		return err
	}
	if err := a.saveOpsBinding(ctx, service, actor, ct, sql.NullInt64{}, "", replace); err != nil {
		return err
	}
	a.mcp.upstream.dropService(service.ID)
	a.mcpBindingChanged(ctx, service, actor)
	return nil
}

func opsBegunResult(svc mcpService) gin.H {
	result := gin.H{"serviceId": svc.ID}
	if svc.Auth.ServerKey != nil {
		result["serverTargetId"] = svc.Auth.ServerKey.TargetID
	}
	return result
}

func (a *App) activateOpsConnection(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	id, activate := strings.CutSuffix(c.Param("serviceId"), ":activate")
	if !activate {
		c.Status(http.StatusNotFound)
		return
	}
	var input struct {
		KeytailBindingID  string `json:"keytailBindingId"`
		ServerPublicKey   string `json:"serverPublicKey"`
		ReplaceCredential bool   `json:"replaceCredential"`
	}
	if decodeStrictJSONBody(c, 8192, &input) != nil || !strings.HasPrefix(input.KeytailBindingID, "mb_") {
		writeOpsReply(c, nil, mcpFailure("mcp_input_invalid", ""))
		return
	}
	ctx := c.Request.Context()
	svc, err := a.mcp.store.getService(ctx, id)
	if err != nil || svc.Scope != "user" || svc.ScopeID != actor || svc.CatalogID == "" {
		writeOpsReply(c, nil, mcpFailure("mcp_service_not_found", ""))
		return
	}
	vault, ok := a.mcpCredentialVault().(ext.OpsVaultBinding)
	if !ok {
		writeOpsReply(c, nil, mcpFailure("mcp_vault_unreachable", ""))
		return
	}
	key := svc.Auth.ServerKey
	if key != nil {
		publicKey, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(input.ServerPublicKey))
		if err != nil || len(rest) != 0 || publicKey.Type() != ssh.KeyAlgoED25519 {
			writeOpsReply(c, nil, mcpFailure("mcp_input_invalid", "serverPublicKey"))
			return
		}
		key.PublicKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(publicKey)))
	}
	entry, ok := a.opsCatalogEntryFor(ctx, svc)
	if !ok {
		writeOpsReply(c, nil, mcpFailure("mcp_service_not_found", ""))
		return
	}
	expires, err := vault.VerifyOpsBinding(ctx, actor, id, input.KeytailBindingID, opsCredentialSpec(entry), key)
	if err != nil {
		writeOpsReply(c, nil, err)
		return
	}
	err = a.saveOpsBinding(ctx, svc, actor, nil, opsTimestamp(expires), "keytail:"+input.KeytailBindingID, input.ReplaceCredential)
	if err == nil {
		a.mcp.upstream.dropService(id)
		a.mcpBindingChanged(ctx, svc, actor)
		a.settleOpsConnectCards(ctx, actor, svc.CatalogID)
	}
	writeOpsReply(c, gin.H{"serviceId": id}, err)
}

func (a *App) saveOpsBinding(ctx context.Context, svc mcpService, actor string, ct []byte, expires sql.NullInt64, ref string, replace bool) error {
	err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		if err := a.mcp.store.lockServiceVersion(ctx, tx, svc); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return mcpFailure("mcp_service_not_found", "")
			}
			return err
		}
		binding, err := a.mcp.store.bindingForUpdate(ctx, tx, svc.ID, actor)
		if errors.Is(err, sql.ErrNoRows) {
			if replace {
				return mcpFailure("mcp_binding_required", "")
			}
			// Overview can expire the pending row while the user is choosing a credential.
			now := mcpNow()
			binding = mcpBinding{ServiceID: svc.ID, Member: actor, State: "authorized", CreatedAt: now, UpdatedAt: now,
				SecretCT: ct, ExpiresAt: expires, CredentialRef: ref}
			err = a.mcp.store.insertBinding(ctx, tx, binding)
		} else if err == nil {
			if ref != "" && binding.State == "authorized" && binding.CredentialRef == ref {
				return nil
			}
			from := []string{"pending"}
			if replace {
				from = []string{"authorized", "expired"}
			}
			if !slices.Contains(from, binding.State) {
				return mcpFailure("mcp_binding_required", "")
			}
			err = a.mcp.store.transitionBindingCredential(ctx, tx, binding, from, "authorized", ct, expires, ref)
		}
		if err != nil {
			return err
		}
		auth, err := json.Marshal(svc.Auth)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE mcp_services SET auth_json=?,updated_at_ms=GREATEST(updated_at_ms+1,?) WHERE id=?", auth, mcpNow(), svc.ID)
		return err
	})
	if errors.Is(err, errBindingStateChanged) {
		return mcpFailure("decision_stale", "")
	}
	return err
}

func (a *App) dropPendingOps(ctx context.Context, svc mcpService) error {
	var removed bool
	err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		var lockedID string
		err := tx.QueryRowContext(ctx, "SELECT id FROM mcp_services WHERE id=? AND catalog_id IS NOT NULL AND addon_install_id IS NULL AND scope='user' AND scope_id=? FOR UPDATE",
			svc.ID, svc.ScopeID).Scan(&lockedID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		binding, err := a.mcp.store.bindingForUpdate(ctx, tx, svc.ID, svc.ScopeID)
		if err == nil && binding.State != "pending" {
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if vault, ok := a.mcpCredentialVault().(ext.OpsVaultBinding); ok {
			unbindCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := vault.UnbindOps(unbindCtx, svc.ScopeID, svc.ID, svc.Auth.ServerKey); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM mcp_services WHERE id=?", svc.ID)
		removed = err == nil
		return err
	})
	if err != nil || !removed {
		return err
	}
	a.mcp.upstream.dropService(svc.ID)
	a.notifyMCPChanged(ctx, []string{svc.ScopeID})
	return nil
}

func (a *App) deletePendingOpsConnection(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	svc, err := a.mcp.store.getService(ctx, c.Param("serviceId"))
	if errors.Is(err, sql.ErrNoRows) {
		c.Status(http.StatusNoContent)
		return
	}
	if err != nil || svc.Scope != "user" || svc.ScopeID != actor || svc.CatalogID == "" {
		writeOpsReply(c, nil, mcpFailure("mcp_service_not_found", ""))
		return
	}
	if err := a.dropPendingOps(ctx, svc); err != nil {
		writeOpsReply(c, nil, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (a *App) testOpsConnection(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	who := mcpCaller{member: actor, attended: true, via: "web"}
	value, err := a.opsTestConnection(c.Request.Context(), &who, actor, c.Param("serviceId"))
	writeOpsReply(c, value, err)
}

func (a *App) postOpsCall(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var input struct {
		ServiceID      string          `json:"serviceId"`
		Tool           string          `json:"tool"`
		Arguments      json.RawMessage `json:"arguments"`
		IdempotencyKey string          `json:"idempotencyKey"`
	}
	if decodeStrictJSONBody(c, 80<<10, &input) != nil {
		writeOpsReply(c, nil, mcpFailure("mcp_input_invalid", ""))
		return
	}
	ctx := c.Request.Context()
	call := newOpsCall(actor, "", "", "web", input.Arguments)
	args, err := normalizedOpsArgs(input.Arguments)
	var svc mcpService
	var tool mcpCatalogTool
	if err == nil {
		svc, tool, err = a.authorizeOpsTool(ctx, actor, input.ServiceID, input.Tool, false)
		call.setTool(svc, tool, args)
	}
	if err == nil && svc.AddonInstallID != "" {
		var install addonInstall
		install, err = a.addons.getInstall(ctx, svc.AddonInstallID)
		if err == nil {
			err = a.addonInvocationState(ctx, install)
			call.AddonVersion = install.Version
		}
	}
	if err != nil {
		a.recordDeniedOpsCall(ctx, call, opsFailureCode(err))
		writeOpsReply(c, nil, err)
		return
	}
	if opsGate(svc, tool, "web", true, false) == opsAsk {
		call, _, err = a.openOpsCall(ctx, call, svc, tool, args, "", input.IdempotencyKey)
		if err != nil {
			a.recordDeniedOpsCall(ctx, call, opsFailureCode(err))
		}
		status := "done"
		if call.Status == "awaiting_confirmation" {
			status = "needs_confirmation"
		}
		writeOpsReply(c, gin.H{"status": status, "call": a.opsCallView(call, svc, actor), "result": call.Result}, err)
		return
	}
	call.Status = "running"
	if err := insertOpsCall(ctx, a.opsCalls().db, call); err != nil {
		writeOpsReply(c, nil, err)
		return
	}
	result, executionErr := a.executeOpsTool(ctx, call, svc, tool, args, false)
	err = a.recordOpsOutcome(ctx, &call, result, executionErr, "running")
	if err == nil {
		err = executionErr
	}
	writeOpsReply(c, gin.H{"status": "done", "call": a.opsCallView(call, svc, actor), "result": result}, err)
}

func (a *App) postOpsAnswer(c *gin.Context, reject bool) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var input struct {
		PreviewHash string `json:"previewHash"`
	}
	if !reject && (decodeStrictJSONBody(c, 4096, &input) != nil || len(input.PreviewHash) != 64) {
		writeOpsReply(c, nil, mcpFailure("mcp_input_invalid", "previewHash"))
		return
	}
	ctx := c.Request.Context()
	call, err := a.answerOpsCall(ctx, c.Param("id"), actor, input.PreviewHash, reject)
	if err == nil && call.Code != "" {
		err = mcpFailure(call.Code, "")
	}
	svc, _ := a.mcp.store.getService(ctx, call.ServiceID)
	// 结局已定的调用连同现状一起回，界面照实说，而不是只凭错误码猜。
	writeOpsReply(c, gin.H{"call": a.opsCallView(call, svc, actor), "result": call.Result}, err,
		call.ID != "" && call.Status != "awaiting_confirmation")
}

func writeOpsReply(c *gin.Context, value any, err error, settled ...bool) {
	if err == nil {
		c.JSON(http.StatusOK, value)
		return
	}
	code := opsFailureCode(err)
	status := addonHTTPStatus(code)
	switch code {
	case "mcp_tool_unknown", "mcp_service_not_found", "ops_catalog_unknown", "ops_credentials_unsupported", "ops_credential_not_found":
		status = http.StatusNotFound
	case "ops_not_approver", "ops_permission_denied", "ops_policy_forbidden", "ops_not_allowed":
		status = http.StatusForbidden
	case "ops_call_settled", "ops_call_expired", "ops_preview_stale", "ops_policy_stale", "ops_needs_you", "ops_needs_presence", "ops_credential_unusable", "mcp_credential_gone", "ops_vault_not_connected", "mcp_name_conflict", "ops_already_connected":
		status = http.StatusConflict
	case "ops_policy_invalid", "ops_credential_scope":
		status = http.StatusBadRequest
	case "ops_pending_limit":
		status = http.StatusTooManyRequests
	}
	out := gin.H{"code": code}
	if field := opsInputField(err); field != "" {
		out["field"] = field
	}
	if code == "ops_call_settled" || slices.Contains(settled, true) {
		out["result"] = value
	}
	var needsYou ext.OpsNeedsYou
	if errors.As(err, &needsYou) {
		out["detail"] = gin.H{"reason": needsYou.Reason}
	}
	c.JSON(status, out)
}

func (a *App) answerOpsDecision(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var input struct {
		Answer string `json:"answer"`
	}
	if decodeStrictJSONBody(c, 4096, &input) != nil || input.Answer != "confirm" && input.Answer != "reject" {
		writeOpsReply(c, nil, mcpFailure("mcp_input_invalid", "answer"))
		return
	}
	ctx := c.Request.Context()
	var id, hash string
	err := a.opsCalls().db.QueryRowContext(ctx, `SELECT d.call_id,c.preview_hash FROM ops_call_decisions d
		JOIN ops_calls c ON c.id=d.call_id WHERE d.decision_id=? AND d.approver=?`, c.Param("id"), actor).Scan(&id, &hash)
	if err != nil {
		writeOpsReply(c, nil, mcpFailure("mcp_tool_unknown", ""))
		return
	}
	call, err := a.answerOpsCall(ctx, id, actor, hash, input.Answer == "reject")
	svc, _ := a.mcp.store.getService(ctx, call.ServiceID)
	writeOpsReply(c, a.opsCallView(call, svc, actor), err)
}

func (a *App) callOpsTool(ctx context.Context, who mcpCaller, method string, raw json.RawMessage) (any, error) {
	bad := mcpFailure("mcp_input_invalid", "")
	switch method {
	case sessiontools.GetOpsOverview:
		var input struct {
			Scope          string `json:"scope"`
			Refresh        bool   `json:"refresh"`
			IncludeCatalog bool   `json:"includeCatalog"`
		}
		if len(raw) == 0 || string(raw) == "null" {
			raw = json.RawMessage(`{}`)
		}
		if decodeActionArguments(raw, &input) != nil {
			return nil, bad
		}
		view, err := a.opsOverview(ctx, who.member, input.Scope, input.Refresh, &who)
		if err == nil && input.IncludeCatalog {
			view.Catalog = a.opsViews(ctx)
		}
		return view, err
	case sessiontools.TestOpsConnection:
		var input struct {
			ServiceID string `json:"serviceId"`
		}
		if decodeActionArguments(raw, &input) != nil || input.ServiceID == "" {
			return nil, bad
		}
		return a.opsTestConnection(ctx, &who, who.member, input.ServiceID)
	case sessiontools.ListPluginCards:
		var input struct {
			InstallID string `json:"installId"`
			Position  string `json:"position"`
		}
		if decodeActionArguments(raw, &input) != nil || input.InstallID == "" ||
			input.Position != "plugin_detail" && input.Position != "ops_connection" {
			return nil, bad
		}
		return a.addonCardData(ctx, who.member, input.InstallID, input.Position)
	case sessiontools.SetOpsPolicy:
		return a.setOpsPolicy(ctx, who, raw)
	case sessiontools.ListOpsCredentials:
		return a.listOpsCredentialsTool(ctx, who, raw)
	case sessiontools.ListOpsTools:
		if decodeActionArguments(raw, &struct{}{}) != nil {
			return nil, bad
		}
		list, err := a.mcpServicesList(ctx, mcpSessionIdentity{member: who.member, attended: who.attended, en: who.en, via: who.via, app: who.app})
		if err != nil {
			return nil, err
		}
		return gin.H{"tools": list.Tools, "omitted": list.Omitted}, nil
	case sessiontools.ListOpsResources:
		var input struct {
			ServiceID string `json:"serviceId"`
			Kind      string `json:"kind"`
			Cursor    string `json:"cursor"`
		}
		if decodeActionArguments(raw, &input) != nil || input.ServiceID == "" {
			return nil, bad
		}
		return a.opsResources(ctx, who.member, input.ServiceID, input.Kind, input.Cursor, &who)
	case sessiontools.ListOpsCalls:
		var input opsFilters
		if decodeActionArguments(raw, &input) != nil {
			return nil, bad
		}
		return a.listOpsCalls(ctx, who.member, input)
	case sessiontools.GetOpsCall:
		var input struct {
			CallID string `json:"callId"`
		}
		if decodeActionArguments(raw, &input) != nil {
			return nil, bad
		}
		if isOpsDecision(input.CallID) && len(input.CallID) <= 64 {
			return a.opsConnectCardView(ctx, who.member, input.CallID)
		}
		if len(input.CallID) != 29 || !strings.HasPrefix(input.CallID, "oc_") {
			return nil, bad
		}
		call, err := a.opsCalls().get(ctx, input.CallID)
		if err != nil {
			return nil, mcpFailure("mcp_tool_unknown", "")
		}
		access, err := a.opsAuditAccess(who.member)
		if err != nil {
			return nil, err
		}
		canRead := call.Member == who.member || (!access.Scoped && access.Actor == "") ||
			(access.Scoped && (slices.Contains(access.AllowedActors, call.Member) ||
				call.Scope != "user" && slices.Contains(access.AllowedTargets, call.ScopeID)))
		if !canRead {
			return nil, mcpFailure("mcp_tool_unknown", "")
		}
		svc, _ := a.mcp.store.getService(ctx, call.ServiceID)
		return gin.H{"call": a.opsCallView(call, svc, who.member), "result": call.Result}, nil
	default:
		return nil, mcpFailure("mcp_tool_unknown", "")
	}
}
