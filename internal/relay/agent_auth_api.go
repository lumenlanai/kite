package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
)

var agentScopes = []string{"machines.read", "sessions.write", "memory.read", "memory.write", "remote.exec", "review.request", "billing.read", "billing.write", "devices.read", "devices.write", "release.read", "release.write", "connections.read", "connections.write", "secrets.read", "secrets.write"}

func agentDecode(c *gin.Context, v any) bool {
	d := json.NewDecoder(io.LimitReader(c.Request.Body, 16385))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		c.JSON(400, gin.H{"error": "invalid_request"})
		return false
	}
	return true
}
func agentErr(c *gin.Context, e error) {
	code := e.Error()
	status := 400
	switch code {
	case "invalid_request", "invalid_scope", "invalid_grant", "authorization_pending", "slow_down", "access_denied", "expired_token", "invalid_expiry", "scope_denied", "machine_denied":
	case "not_found":
		status = 404
	default:
		code = "agent_auth_unavailable"
		status = 503
	}
	c.JSON(status, gin.H{"error": code})
}
func validAgentName(s string) bool {
	return strings.TrimSpace(s) == s && utf8.RuneCountInString(s) >= 1 && utf8.RuneCountInString(s) <= 64 && !strings.ContainsAny(s, "\r\n\x00")
}
func validAgentScopes(scopes []string) bool {
	if len(scopes) == 0 || len(scopes) > len(agentScopes) {
		return false
	}
	seen := map[string]bool{}
	for _, v := range scopes {
		if !hasScope(agentScopes, v) || seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}

// validGrantScopes 在 validAgentScopes 之上再按发布开关收一道：开关关着，发布权限既不能申请也不能被授予。
func (a *App) validGrantScopes(scopes []string) bool {
	if !a.releaseHooks().ReleaseEnabled() {
		for _, v := range scopes {
			if v == "release.read" || v == "release.write" {
				return false
			}
		}
	}
	return validAgentScopes(scopes)
}
func hasReleaseScope(scopes []string) bool {
	return hasScope(scopes, "release.read") || hasScope(scopes, "release.write")
}

func (a *App) agentAuthOwner(c *gin.Context) (string, bool) {
	v, _ := c.Get("identity")
	id, _ := v.(Identity)
	if id.Actor == "" || id.Kind != credentialWeb || !a.checkWebOrigin(c.Request) {
		c.JSON(403, gin.H{"error": "user_identity_required"})
		return "", false
	}
	return id.Actor, true
}
func (a *App) agentAudit(c *gin.Context, kind, owner, name, source, id string) {
	detail, _ := json.Marshal(gin.H{"client_name": name, "source": source})
	a.logAudit(c, AuditEntry{At: time.Now().UTC(), Kind: AuditKind("agent_auth." + kind), Actor: owner, Target: id, Result: "ok", Detail: string(detail)})
}

type agentGrant = ext.AgentGrant

func (a *App) validateAgentGrant(owner string, r *agentGrant) error {
	if !a.validGrantScopes(r.Scopes) {
		return errors.New("invalid_scope")
	}
	// 申请那一步还不知道是哪个账号，只能在授予时按账号判：没接入发布的账号授不出发布权限。
	if hasReleaseScope(r.Scopes) && !a.releaseHooks().OfferedTo(owner) {
		return errors.New("invalid_scope")
	}
	if r.Days == 0 {
		r.Days = 90
	}
	if r.Days != 7 && r.Days != 30 && r.Days != 90 {
		return errors.New("invalid_expiry")
	}
	if len(r.Machines) > 100 {
		return errors.New("machine_denied")
	}
	for _, m := range r.Machines {
		if !a.ownsMachine(owner, m) {
			return errors.New("machine_denied")
		}
	}
	return nil
}
func (a *App) getAgentCredentials(c *gin.Context) {
	owner, ok := a.agentAuthOwner(c)
	if !ok {
		return
	}
	list, e := a.agentAuth.listCredentials(c.Request.Context(), owner)
	if e != nil {
		agentErr(c, e)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, gin.H{"credentials": list})
}
func (a *App) postAgentCredential(c *gin.Context) {
	owner, ok := a.agentAuthOwner(c)
	if !ok {
		return
	}
	var r agentGrant
	if !agentDecode(c, &r) {
		return
	}
	if !validAgentName(r.Name) {
		agentErr(c, errors.New("invalid_request"))
		return
	}
	if e := a.validateAgentGrant(owner, &r); e != nil {
		agentErr(c, e)
		return
	}
	token, e := ids.Random("kat_")
	if e != nil {
		agentErr(c, e)
		return
	}
	id, e := ids.Random("ac_")
	if e != nil {
		agentErr(c, e)
		return
	}
	now := a.agentAuth.now().UTC()
	cred := agentCredential{ID: id, Owner: owner, Hash: digest.SHA256Hex(token), Name: r.Name, Source: "manual", Scopes: r.Scopes, Machines: r.Machines, CreatedAt: now, ExpiresAt: now.Add(time.Duration(r.Days) * 24 * time.Hour)}
	if e = a.agentAuth.createCredential(c.Request.Context(), cred); e != nil {
		agentErr(c, e)
		return
	}
	a.agentAudit(c, "deliver", owner, r.Name, "manual", id)
	c.Header("Cache-Control", "no-store")
	c.JSON(201, gin.H{"credential": cred, "access_token": token})
}
func (a *App) patchAgentCredential(c *gin.Context) {
	owner, ok := a.agentAuthOwner(c)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if !agentDecode(c, &req) {
		return
	}
	if !validAgentName(req.Name) {
		agentErr(c, errors.New("invalid_request"))
		return
	}
	_, e := a.agentAuth.changeCredential(c.Request.Context(), c.Param("id"), owner, false, func(v *agentCredential) error { v.Name = req.Name; return nil })
	if e != nil {
		agentErr(c, e)
		return
	}
	c.Status(204)
}
func (a *App) deleteAgentCredential(c *gin.Context) {
	owner, ok := a.agentAuthOwner(c)
	if !ok {
		return
	}
	changed := false
	v, e := a.agentAuth.changeCredential(c.Request.Context(), c.Param("id"), owner, false, func(v *agentCredential) error { changed = !v.Revoked; v.Revoked = true; return nil })
	if e != nil {
		agentErr(c, e)
		return
	}
	if changed {
		a.agentAudit(c, "revoke", owner, v.Name, v.Source, v.ID)
	}
	c.Status(204)
}
func (a *App) agentMCPAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		token := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
		if !strings.HasPrefix(token, "kat_") {
			a.webAuth()(c)
			return
		}
		cred, e := a.agentAuth.authenticateCA1(c.Request.Context(), digest.SHA256Hex(token))
		if e != nil {
			if e.Error() == "not_found" || e.Error() == "invalid_grant" {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid_token"})
			} else {
				c.AbortWithStatusJSON(503, gin.H{"error": "agent_auth_unavailable"})
			}
			return
		}
		// 机器范围已被清空（最后一台被移除）：凭据没有任何可用范围，到此为止，不落到「不限」。
		if cred.MachineMode == machineModeExhausted {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "credential_machines_removed"})
			return
		}
		ctx, finish, err := a.operationHooks().Admit(c.Request.Context(), cred.Owner)
		if err != nil {
			status, code := http.StatusUnauthorized, "invalid_token"
			if errors.Is(err, ErrAuthUnavailable) {
				status, code = http.StatusServiceUnavailable, "agent_auth_unavailable"
			}
			c.AbortWithStatusJSON(status, gin.H{"error": code})
			return
		}
		defer finish()
		c.Request = c.Request.WithContext(ctx)
		c.Set(ext.CtxActor, cred.Owner)
		c.Set(ext.CtxIdentity, Identity{Actor: cred.Owner, Kind: ext.CredentialAgent})
		c.Set("agentCredential", ext.AgentCredential(cred))
		c.Next()
	}
}

func (a *App) agentRequesterName(ctx context.Context, owner, id string) string {
	if !strings.HasPrefix(id, "ac_") {
		return ""
	}
	c, err := a.agentAuth.changeCredential(ctx, id, owner, false, func(*agentCredential) error { return nil })
	if err != nil {
		return ""
	}
	return c.Name
}
