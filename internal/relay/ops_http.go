package relay

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/opscatalog"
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

func (a *App) opsViews() []wire.OpsCatalogEntry {
	views := make([]wire.OpsCatalogEntry, 0, len(a.mcp.catalog))
	_, cloud := a.mcpCredentialVault().(ext.OpsVaultBinding)
	for _, entry := range a.mcp.catalog {
		view := entry.View()
		view.CloudServers = cloud && entry.Standard["create_server"] != ""
		views = append(views, view)
	}
	return views
}

func (a *App) getOpsCatalog(c *gin.Context) {
	if _, ok := a.mcpWebActor(c, false); ok {
		c.JSON(http.StatusOK, gin.H{"entries": a.opsViews()})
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

func opsCatalogDescription(tool opscatalog.Tool) string {
	if tool.Description.ZH != "" {
		return tool.Description.ZH
	}
	return tool.Label.ZH
}

func catalogTools(entry opscatalog.Entry, svc mcpService) ([]mcpCatalogTool, error) {
	tools := make([]mcpCatalogTool, 0, len(entry.Tools))
	for _, definition := range entry.Tools {
		tools = append(tools, mcpCatalogTool{
			Name: definition.Name, Title: definition.Label.ZH, Description: opsCatalogDescription(definition), InputSchema: definition.InputSchema,
			Risk: definition.Risk, ReadOnly: definition.Risk == "read", Access: "open",
		})
	}
	return tools, assignExposedNames(svc.Name, tools, nil)
}

// Keep existing connections on the shipped schema while retaining access overrides.
func (a *App) currentOpsBuiltinTools(svc mcpService, rows []mcpCatalogTool) ([]mcpCatalogTool, error) {
	entry, ok := a.mcp.catalog.Find(svc.CatalogID)
	if !ok || entry.Endpoint != svc.Endpoint {
		return rows, nil
	}
	current, err := catalogTools(entry, svc)
	if err != nil {
		return nil, err
	}
	prior := make(map[string]mcpCatalogTool, len(rows))
	for _, row := range rows {
		prior[row.Name] = row
	}
	for i := range current {
		row := &current[i]
		if old, ok := prior[row.Name]; ok {
			row.Access, row.WriteMode, row.ReadOnly, row.Risk = old.Access, old.WriteMode, old.ReadOnly, old.Risk
		}
	}
	err = assignExposedNames(svc.Name, current, prior)
	return current, err
}

func (a *App) createOpsConnection(ctx context.Context, actor string, input opsConnectionInput) (gin.H, error) {
	entry, ok := a.mcp.catalog.Find(input.CatalogID)
	if !ok {
		return nil, mcpFailure("ops_catalog_unknown", "catalogId")
	}
	scope, scopeID, err := a.mcpManageScope(ctx, actor, input.Scope, input.ScopeID)
	if err != nil {
		return nil, err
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
	policy, adjustment, err := opsPolicyInput(policy)
	if err != nil {
		return nil, err
	}
	if input.IdempotencyKey == "" || len(input.IdempotencyKey) > 128 {
		return nil, mcpFailure("mcp_input_invalid", "")
	}
	id := "mcp_" + uuid.NewSHA1(uuid.NameSpaceURL, []byte(opsDigest([]byte(actor), []byte(input.IdempotencyKey)))).String()
	svc := mcpService{ID: id, Scope: scope, ScopeID: scopeID, CatalogID: entry.ID, Name: entry.ID, DisplayName: entry.Name.ZH, Endpoint: entry.Endpoint,
		State: "enabled", CreatedBy: actor, AuthKind: "token", Policy: policy, EgressMachineID: input.EgressMachine, CreatedAt: mcpNow(), UpdatedAt: mcpNow()}
	if entry.Auth.Header != nil {
		svc.Auth.TokenHeader, svc.Auth.TokenPrefix = entry.Auth.Header.Name, entry.Auth.Header.Prefix
	}
	if err := a.checkMCPEgress(ctx, svc, false); err != nil {
		return nil, err
	}
	_, cloud := a.mcpCredentialVault().(ext.OpsVaultBinding)
	if cloud && scope != "user" {
		return nil, mcpFailure("mcp_scope_forbidden", "")
	}
	if cloud && entry.Standard["create_server"] != "" {
		svc.Auth.ServerKey = &ext.OpsServerKey{TargetID: "srv_" + strings.ReplaceAll(uuid.NewString(), "-", "")}
	}
	if cloud && len(input.Fields) != 0 || !cloud && len(input.Fields) != len(entry.Auth.Fields) {
		return nil, mcpFailure("mcp_input_invalid", "fields")
	}
	fields := make(map[string][]byte, len(input.Fields))
	defer func() {
		for _, value := range fields {
			clear(value)
		}
	}()
	if !cloud {
		for _, field := range entry.Auth.Fields {
			value, found := input.Fields[field.Key]
			if !found || !validMCPToken(value) {
				return nil, mcpFailure("mcp_input_invalid", "fields")
			}
			fields[field.Key] = []byte(value)
		}
	}
	if input.ReplaceService != "" {
		if scope != "user" {
			return nil, mcpFailure("mcp_scope_forbidden", "")
		}
		return a.replaceOpsCredential(ctx, actor, input, cloud)
	}
	tools, err := catalogTools(entry, svc)
	if err != nil {
		return nil, err
	}
	binding := mcpBinding{ServiceID: id, Member: actor, State: "pending", CreatedAt: svc.CreatedAt, UpdatedAt: svc.UpdatedAt}
	if !cloud && scope == "user" {
		binding.SecretCT, err = a.sealOpsFields(id, actor, input.Fields)
		if err != nil {
			return nil, err
		}
		binding.State = "authorized"
	}
	if scope == "user" {
		limits, _, _, _, err := a.mcp.store.limits(ctx)
		if err != nil {
			return nil, mcpFailure("mcp_quota_unavailable", "")
		}
		if limits.MaxUserServices > 0 {
			unlock, err := a.lockUserMCPServices(ctx, actor)
			if err != nil {
				return nil, err
			}
			defer unlock()
			if _, err := a.mcp.store.nameVisibleConflict(ctx, scope, scopeID, svc.Name, nil); errors.Is(err, sql.ErrNoRows) {
				count, err := a.mcp.store.countUserServices(ctx, actor)
				if err != nil {
					return nil, mcpFailure("mcp_quota_unavailable", "")
				}
				if count >= limits.MaxUserServices {
					return nil, mcpError{code: "mcp_service_limit", limit: limits.MaxUserServices}
				}
			} else if err != nil {
				return nil, err
			}
		}
	}
	err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		if err := insertMCPService(ctx, tx, svc, tools); err != nil {
			return err
		}
		if scope != "user" {
			variant := a.opsEdition()
			if variant == nil {
				return mcpFailure("mcp_scope_forbidden", "")
			}
			return variant.PutSharedCredentialTx(ctx, tx, id, actor, fields, nil)
		}
		return a.mcp.store.insertBinding(ctx, tx, binding)
	})
	created := err == nil
	changed := created
	if mcpDuplicate(err) {
		svc, changed, err = a.reuseOpsConnection(ctx, svc, binding, input.Fields, cloud)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if changed {
		a.mcp.upstream.dropService(svc.ID)
		if !cloud && entry.Source == "official" {
			a.refreshOpsOfficialCatalog(ctx, svc, actor)
		}
		a.notifyMCPChanged(ctx, nil)
	}
	result := opsBegunResult(svc)
	if !created {
		result["policy"] = svc.Policy
	}
	if adjustment != nil {
		result["policy"] = svc.Policy
		if svc.Policy.Delete == adjustment.Applied {
			result["policyAdjustment"] = adjustment
		}
	}
	return result, nil
}

func (a *App) replaceOpsCredential(ctx context.Context, actor string, input opsConnectionInput, cloud bool) (gin.H, error) {
	svc, err := a.mcp.store.getService(ctx, input.ReplaceService)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if svc.Scope != "user" || svc.ScopeID != actor || svc.CatalogID != input.CatalogID {
		return nil, mcpFailure("mcp_service_not_found", "")
	}
	if !cloud {
		ct, err := a.sealOpsFields(svc.ID, actor, input.Fields)
		if err != nil {
			return nil, err
		}
		if err := a.saveOpsBinding(ctx, svc, actor, ct, sql.NullInt64{}, "", true); err != nil {
			return nil, err
		}
		a.mcp.upstream.dropService(svc.ID)
		a.notifyMCPChanged(ctx, []string{actor})
	}
	return opsBegunResult(svc), nil
}

func (a *App) sealOpsFields(serviceID, member string, fields map[string]string) ([]byte, error) {
	plain, _ := json.Marshal(map[string]any{"v": 2, "fields": fields})
	defer clear(plain)
	return a.sealMCP(bindingMCPAAD(serviceID, member), string(plain))
}

func opsBegunResult(svc mcpService) gin.H {
	result := gin.H{"serviceId": svc.ID}
	if svc.Auth.ServerKey != nil {
		result["serverTargetId"] = svc.Auth.ServerKey.TargetID
	}
	return result
}

func (a *App) reuseOpsConnection(ctx context.Context, requested mcpService, binding mcpBinding, fields map[string]string, cloud bool) (mcpService, bool, error) {
	var previous mcpService
	var changed bool
	err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		var err error
		previous, err = scanMCPService(tx.QueryRowContext(ctx, "SELECT "+mcpServiceColumns+
			" FROM mcp_services WHERE scope=? AND scope_id=? AND name=? FOR UPDATE", requested.Scope, requested.ScopeID, requested.Name))
		if errors.Is(err, sql.ErrNoRows) {
			return mcpFailure("mcp_name_conflict", "catalogId")
		}
		if err != nil {
			return err
		}
		if previous.CreatedBy != requested.CreatedBy || previous.CatalogID != requested.CatalogID {
			return mcpFailure("mcp_name_conflict", "catalogId")
		}
		if previous.Scope != "user" {
			if previous.ID == requested.ID {
				return nil
			}
			return mcpFailure("mcp_name_conflict", "catalogId")
		}
		current, err := a.mcp.store.bindingForUpdate(ctx, tx, previous.ID, binding.Member)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if current.State != "" && current.State != "pending" {
			if !cloud && previous.ID == requested.ID {
				return nil
			}
			return mcpFailure("ops_already_connected", "catalogId")
		}
		if !cloud {
			binding.SecretCT, err = a.sealOpsFields(previous.ID, binding.Member, fields)
			if err != nil {
				return err
			}
		}
		// Recreate the row if the login timeout removed it so the returned service can still be activated.
		if current.State == "" {
			binding.ServiceID = previous.ID
			changed = true
			return a.mcp.store.insertBinding(ctx, tx, binding)
		}
		if !cloud {
			changed = true
			return a.mcp.store.transitionBinding(ctx, tx, current, []string{"pending"}, "authorized", binding.SecretCT, sql.NullInt64{})
		}
		return nil
	})
	return previous, changed && err == nil, err
}

func (a *App) refreshOpsOfficialCatalog(ctx context.Context, svc mcpService, actor string) {
	ctx = a.opsCredentialContext(ctx, svc, newOpsID(time.Now()))
	cred, binding, err := a.credentialFor(ctx, svc, actor, 0)
	if err != nil {
		return
	}
	defer cred.Ops.Close()
	tools, err := a.mcp.upstream.listTools(withMCPEgressActor(ctx, actor, "catalog"), svc, actor, binding.UpdatedAt, cred, true)
	if err != nil {
		return
	}
	known, _ := a.mcp.catalog.Find(svc.CatalogID)
	for _, extra := range known.Tools {
		if !slices.ContainsFunc(tools, func(t mcpCatalogTool) bool { return t.Name == extra.Name }) {
			tools = append(tools, mcpCatalogTool{Name: extra.Name, Title: extra.Label.ZH, Description: opsCatalogDescription(extra),
				InputSchema: extra.InputSchema, ReadOnly: extra.Risk == "read", Risk: extra.Risk, Access: "open"})
		}
	}
	_ = a.mcp.store.replaceCatalog(ctx, svc, tools)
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
	entry, _ := a.mcp.catalog.Find(svc.CatalogID)
	expires, err := vault.VerifyOpsBinding(ctx, actor, id, input.KeytailBindingID, entry.CredentialSpec(), key)
	if err != nil {
		writeOpsReply(c, nil, err)
		return
	}
	err = a.saveOpsBinding(ctx, svc, actor, nil, opsTimestamp(expires), "keytail:"+input.KeytailBindingID, input.ReplaceCredential)
	if err == nil {
		a.mcp.upstream.dropService(id)
		if entry.Source == "official" {
			if current, readErr := a.mcp.store.getService(ctx, id); readErr == nil {
				a.refreshOpsOfficialCatalog(ctx, current, actor)
			}
		}
		a.notifyMCPChanged(ctx, []string{actor})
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
	value, err := a.opsTestConnection(c.Request.Context(), actor, c.Param("serviceId"))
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
	writeOpsReply(c, gin.H{"call": a.opsCallView(call, svc, actor), "result": call.Result}, err)
}

func writeOpsReply(c *gin.Context, value any, err error) {
	if err == nil {
		c.JSON(http.StatusOK, value)
		return
	}
	code := opsFailureCode(err)
	status := mcpWebStatus(code)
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
	if code == "ops_call_settled" {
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
		return a.opsOverview(ctx, who.member, "", false, &who)
	case sessiontools.SetOpsPolicy:
		return a.setOpsPolicy(ctx, who, raw)
	case sessiontools.ListOpsCatalog:
		return gin.H{"entries": a.opsViews()}, nil
	case sessiontools.ListOpsCredentials:
		return a.listOpsCredentialsTool(ctx, who, raw)
	case sessiontools.ListOpsTools:
		if decodeActionArguments(raw, &struct{}{}) != nil {
			return nil, bad
		}
		list, err := a.mcpServicesList(ctx, mcpSessionIdentity{member: who.member, attended: who.attended, en: who.en, via: who.via})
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
	case sessiontools.ConnectOpsService:
		var input struct {
			CatalogID    string         `json:"catalogId"`
			Scope        wire.MCPSource `json:"scope"`
			Reason       string         `json:"reason"`
			CredentialID string         `json:"credentialId"`
		}
		if decodeActionArguments(raw, &input) != nil || input.Reason == "" || len(input.Reason) > 2000 {
			return nil, bad
		}
		if input.CredentialID != "" && !opsCredentialIDRe.MatchString(input.CredentialID) {
			return nil, mcpFailure("mcp_input_invalid", "credentialId")
		}
		return a.requestOpsConnection(ctx, who, input.CatalogID, input.Scope, input.Reason, input.CredentialID)
	default:
		return nil, mcpFailure("mcp_tool_unknown", "")
	}
}

func (a *App) requestOpsConnection(ctx context.Context, who mcpCaller, catalogID string, scope wire.MCPSource, reason, credentialID string) (any, error) {
	entry, found := a.mcp.catalog.Find(catalogID)
	if !found {
		return nil, mcpFailure("ops_catalog_unknown", "catalogId")
	}
	if a.hasTeamPolicy() && scope == "" {
		scope = "team"
	}
	var scopeID string
	if scope == "team" {
		membership, err := a.mcpScopeFor(ctx, who.member)
		if err != nil {
			return nil, err
		}
		scopeID = membership.TeamID
	}
	// 带了建议的凭据：先核对（scope 必须是 user、对端支持、查得到且适用），再发卡。
	var credential *wire.OpsCredentialRef
	if credentialID != "" {
		var err error
		if credential, err = a.checkOpsCredentialSuggestion(ctx, who.member, entry.ID, scope, credentialID); err != nil {
			return nil, err
		}
	}
	if _, _, err := a.mcpManageScope(ctx, who.member, scope, scopeID); err != nil {
		return nil, mcpFailure("ops_not_approver", "")
	}
	now := time.Now().UTC()
	expires := now.Add(opsApprovalTTL)
	view := wire.OpsCallView{Kind: "connect", CatalogID: entry.ID, ServiceName: entry.Name.ZH, Tool: sessiontools.ConnectOpsService,
		ToolLabel: entry.Name.ZH, Risk: "write", Status: "awaiting_confirmation",
		Who:       wire.OpsActor{Kind: "agent", SessionID: who.session, Name: who.askerName},
		Preview:   &wire.OpsPreview{Summary: entry.Name, Reason: reason, Lines: []wire.LocalText{}},
		CreatedAt: now.Format(time.RFC3339Nano), ExpiresAt: expires.Format(time.RFC3339Nano), Credential: credential}
	card, added, err := a.openOpsConnectCard(ctx, who, view, scope, credentialID, entry.Name.ZH, expires)
	if err != nil {
		return nil, err
	}
	if added {
		a.emitDecisionEvent(card.Owner, card, "created")
	}
	out := gin.H{"status": "needs_confirmation", "decisionId": card.ID}
	if credential != nil {
		out["credential"] = credential
	}
	return out, nil
}
