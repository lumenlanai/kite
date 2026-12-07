package relay

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

type Role = ext.Role

const (
	RoleSystemAdmin   = ext.RoleSystemAdmin
	RoleAuditAdmin    = ext.RoleAuditAdmin
	RoleSecurityAdmin = ext.RoleSecurityAdmin
)

// hasRole 报告 actor 是否具备某角色：
//   - dev 逃生身份（!prod 且 actor∈{"","web"}）恒 true（本地无真实身份不设防）；
//   - 否则按对应 CSV 白名单判（system 兼容既有 AdminAccounts，二者并集）。
func (a *App) hasRole(actor string, role Role) bool {
	actor = strings.TrimSpace(actor)
	if a.hasTeamPolicy() {
		return a.teamPolicy().TeamRole(actor, role)
	}
	if !a.cfg.IsProd() && isDevEscapeActor(actor) {
		return true
	}
	if actor == "" {
		return false
	}
	switch role {
	case RoleSystemAdmin:
		return inCSV(actor, a.cfg.SystemAdmins) || inCSV(actor, a.cfg.AdminAccounts)
	case RoleAuditAdmin:
		return inCSV(actor, a.cfg.AuditAdmins)
	case RoleSecurityAdmin:
		return inCSV(actor, a.cfg.SecurityAdmins)
	}
	return false
}

// requireRole 中间件：webActor 不具备该角色 → 403（落 role.denied 审计）。挂在 webAuth 之后。
func (a *App) requireRole(role Role) gin.HandlerFunc {
	return func(c *gin.Context) {
		actor := webActor(c)
		if !a.hasRole(actor, role) {
			ip, ua := auditFrom(c)
			a.audit.Log(AuditEntry{
				Kind: AuditRoleDenied, Actor: actor, SourceIP: ip, UA: ua,
				Target: string(role), Result: "denied",
				Detail: "缺少角色: " + string(role),
			})
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden", "requiredRole": string(role)})
			return
		}
		c.Next()
	}
}

// inCSV 报告 v 是否在白名单（去空白比较）。
func inCSV(v string, list []string) bool {
	v = strings.TrimSpace(v)
	for _, x := range list {
		if strings.TrimSpace(x) == v {
			return true
		}
	}
	return false
}

// roleOverlapWarning 返回同时出现在 ≥2 个管理员白名单里的 account（三权分立约束：不应重叠，启动 warn）。
func roleOverlapWarning(cfg *Config) []string {
	count := map[string]int{}
	for _, list := range [][]string{cfg.SystemAdmins, cfg.AuditAdmins, cfg.SecurityAdmins} {
		seen := map[string]bool{}
		for _, a := range list {
			a = strings.TrimSpace(a)
			if a == "" || seen[a] {
				continue
			}
			seen[a] = true
			count[a]++
		}
	}
	var overlap []string
	for a, n := range count {
		if n >= 2 {
			overlap = append(overlap, a)
		}
	}
	return overlap
}
