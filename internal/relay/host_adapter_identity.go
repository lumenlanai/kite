package relay

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

type hostIdentity struct{ a *App }

func (h hostIdentity) EnsureConfiguration(config ext.IdentityConfiguration) {
	h.a.cfg.EnsureIdentityConfiguration(config)
}

func (h hostIdentity) InstallDelegatedPolicy(policy ext.DelegatedRequestPolicy) {
	h.a.delegatedPolicy = policy
}

func (h hostIdentity) InstallLocalAdmin(actor string, identity ext.Identity, installEnvironment map[string]string) {
	a := h.a
	a.cfg.SystemAdmins = append(a.cfg.SystemAdmins, actor)
	a.installEnvironment = installEnvironment
	a.installCodeEnabled = func() bool { return true }
	a.webAuthn = identity
}

func (h hostIdentity) GrantOpPasswordSession(c *gin.Context, actor string) {
	h.a.grantOpPasswordSession(c, actor)
}
func (h hostIdentity) ListOnceGrants(owner string) []ext.OnceGrantView {
	grants := h.a.crossAuthz.ListOnceGrants(owner)
	views := make([]ext.OnceGrantView, len(grants))
	for i, grant := range grants {
		r := grant.Req
		views[i] = ext.OnceGrantView{OriginMachine: r.OriginMachine, TargetMachine: r.TargetMachine, Action: r.Action, Command: r.Command,
			CreatedAt: grant.CreatedAt, Expiry: grant.Expiry}
	}
	return views
}

func (h hostIdentity) ListCommandRules(owner string) []ext.CommandRule {
	return h.a.crossAuthz.ListCommandRules(owner)
}

func (h hostIdentity) GetFleetUnlock(owner string) (ext.FleetUnlock, bool) {
	return h.a.crossAuthz.GetFleetUnlock(owner)
}

func (h hostIdentity) RevokeOnceGrant(owner, origin, target, action, command string) bool {
	return h.a.crossAuthz.RevokeOnceGrant(owner, origin, target, action, command)
}

func (h hostIdentity) RevokeCommandRule(owner, origin, target, action, command string) bool {
	return h.a.crossAuthz.RevokeCommandRule(owner, origin, target, action, command)
}

func (h hostIdentity) LoginLockout() ext.LoginLockout { return h.a.authLockout }

func (h hostIdentity) OperationPIN() ext.OperationPINReset { return h.a.opPassword }

func (h hostIdentity) SealBound(aad, plaintext string) ([]byte, error) {
	return h.a.box.SealBound(aad, plaintext)
}

func (h hostIdentity) OpenBound(encrypted []byte, aad string) (string, bool, bool) {
	return h.a.box.OpenBound(encrypted, aad)
}

func (h hostIdentity) OwnerPurge() ext.OwnerPurge { return h.a }

func (h hostIdentity) RequireSession(actor, sessionKey string) bool {
	return h.a.opPassword != nil && h.a.opPassword.RequireSession(actor, sessionKey)
}

func (h hostIdentity) SealTaskMemberEventsAfterEnd(task ext.AgentTask) {
	h.a.sealTaskMemberEventsAfterEnd(AgentTask(task))
}

func (h hostIdentity) MemberQuietUnderHost(sessionID, taskID, taskRole string) bool {
	return h.a.memberQuietUnderHost(Session{ID: sessionID, TaskID: taskID, TaskRole: taskRole})
}

func (hostIdentity) RateLimitByActor(allow ext.RateLimit) gin.HandlerFunc {
	return limitByActor(allow)
}

func (hostIdentity) RateLimitByIP(allow ext.RateLimit) gin.HandlerFunc {
	return limitByIP(allow, func(ip string) string { return "ip:" + ip }, writeTooMany)
}

func (hostIdentity) RateLimitByIPWith(allow ext.RateLimit, key func(string) string, reject func(*gin.Context, time.Duration)) gin.HandlerFunc {
	return limitByIP(allow, key, reject)
}

func (a *App) Identity() ext.IdentityHost { return hostIdentity{a} }

func (hostIdentity) DisabledWebAuthn() ext.Identity { return disabledWebAuthn{} }

func (h hostIdentity) Provider() ext.Identity { return h.a.webAuthn }

func (h hostIdentity) Install(identity ext.Identity, stepUp ext.StepUpVerifier) {
	h.a.webAuthn = identity
	if stepUp != nil {
		h.a.stepUp = stepUp
	}
}

func (hostIdentity) WebActor(c *gin.Context) string             { return webActor(c) }
func (hostIdentity) WebBearerToken(c *gin.Context) string       { return webBearerToken(c) }
func (hostIdentity) HasScope(scopes []string, want string) bool { return hasScope(scopes, want) }
func (hostIdentity) IsDevEscapeActor(actor string) bool         { return isDevEscapeActor(actor) }
func (hostIdentity) TeamAuthError(c *gin.Context, status int, code string) {
	teamAuthError(c, status, code)
}

func (h hostIdentity) WithIdentityLock(fn func()) {
	h.a.identityMu.Lock()
	defer h.a.identityMu.Unlock()
	fn()
}

func (h hostIdentity) AccountHTTP() *http.Client            { return h.a.accountHTTP }
func (h hostIdentity) AccountInternal() ext.AccountInternal { return h.a.accountInternal }
func (h hostIdentity) AccountAgentLocale(owner string) string {
	return string(h.a.accountAgentLocale(owner))
}

func (h hostIdentity) FetchAccountIdentity(ctx context.Context, bearer string) (ext.AccountProfile, error) {
	profile, err := h.a.fetchAccountIdentity(ctx, bearer)
	return ext.AccountProfile(profile), err
}

func (h hostIdentity) FetchAccountProfile(ctx context.Context, bearer string) *ext.AccountProfile {
	return (*ext.AccountProfile)(h.a.fetchAccountProfile(ctx, bearer))
}

func (h hostIdentity) GetAuthzAttachLinks(c *gin.Context)       { h.a.getAuthzAttachLinks(c) }
func (h hostIdentity) GetAuthzDelegations(c *gin.Context)       { h.a.getAuthzDelegations(c) }
func (h hostIdentity) GetAuthzFleetUnlock(c *gin.Context)       { h.a.getAuthzFleetUnlock(c) }
func (h hostIdentity) HasRole(actor string, role ext.Role) bool { return h.a.hasRole(actor, role) }
func (h hostIdentity) OwnsMachine(actor, machineID string) bool {
	return h.a.ownsMachine(actor, machineID)
}
func (h hostIdentity) RequireOpPassword(c *gin.Context, actor string) bool {
	return h.a.requireOpPassword(c, actor)
}

func (h hostIdentity) RequireOpPasswordWith(c *gin.Context, actor string, passes func() bool) bool {
	return h.a.requireOpPasswordWith(c, actor, passes)
}

func (h hostIdentity) RequireRole(role ext.Role) gin.HandlerFunc { return h.a.requireRole(role) }

func (h hostIdentity) ListDelegations(owner string) []ext.Delegation {
	return h.a.crossAuthz.ListDelegations(owner)
}

func (h hostIdentity) AddDelegation(delegation ext.Delegation) {
	h.a.crossAuthz.AddDelegation(delegation)
}

func (h hostIdentity) AddAttachDelegation(delegation ext.Delegation, attachID string) {
	h.a.crossAuthz.AddAttachDelegation(delegation, attachID)
}

func (h hostIdentity) RevokeDelegation(owner, controller, target string) bool {
	return h.a.crossAuthz.RevokeDelegation(owner, controller, target)
}

func (h hostIdentity) SetFleetUnlock(unlock ext.FleetUnlock) {
	h.a.crossAuthz.SetFleetUnlock(unlock)
}

func (h hostIdentity) ClearFleetUnlock(owner string) bool {
	return h.a.crossAuthz.ClearFleetUnlock(owner)
}

func (h hostIdentity) Expired(expiry, now time.Time) bool {
	return expired(expiry, now)
}

func (h hostIdentity) ValidPIN(pin string) bool {
	return validPIN(pin)
}

func (h hostIdentity) Zero(b []byte) {
	Zero(b)
}

// IsRelayAdmin 报告 actor 是否具运营权限（admin 鉴权阈值）。
//   - 配了 KITE_RELAY_ADMIN_ACCOUNTS（account id 白名单）→ 命中即 admin；
//   - dev 逃生身份（无真 account JWT，仅 !prod）→ 视为 admin（本地无 account 也能发公告 / 造数据）。
//
// 红线：prod 必须落在白名单，dev 逃生在 prod 被 LoadConfig 强制关闭、不放行。
func (h hostIdentity) IsRelayAdmin(actor string) bool {
	if ext.IsDevEscapeActor(actor) && !h.a.Runtime().Env().Prod {
		return true
	}
	for _, id := range h.a.cfg.AdminAccounts {
		if strings.TrimSpace(id) == actor {
			return true
		}
	}
	return false
}
