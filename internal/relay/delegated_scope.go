package relay

import (
	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// 手机应用使用 aud=kite-delegated 的 RFC 8693 委托短票，只能访问为该应用开放的端点
// 白名单端点（携对应 scope），越界 403。account 面（kiteapp/kite-daemon）不受本面约束（零回归）。
//
// **SSOT 合同** = / scope 命名 / WS 受理粒度 / 错误语义）。
// 本文件的 appDelegatedScopeMatrix 与 SSOT 表**逐条一一对应**（三处同步靠纪律：改一处须同改本表 / SSOT 表 / 单测）。
// delegated_scope_test.go 断言矩阵键形态合规 + 关键映射 spot-check + 新端点正反例；**表外路由的安全兜底不靠枚举测试**，
// 而由 enforceDelegatedScope 对未登记路由 fail-closed 403 默认拒兜死——故未来新增 web 路由若漏登记 = 对委托票默认拒（非放行）。

// scopeWSConnect 是 WS /v1/web/connect 的连接级 scope（：连接级受理，帧级授权靠既有
// owner/session 守门）。委托短票缺此 scope → WS 升级前 403。
const scopeWSConnect = ext.ScopeWSConnect

// scopeFleetRead / scopeMachinesWrite 是调试页相关端点的所需 scope（与 appDelegatedScopeMatrix 里同名项一致）。
const (
	scopeFleetRead      = ext.ScopeFleetRead
	scopeMachinesWrite  = ext.ScopeMachinesWrite
	scopeApprovalsRead  = ext.ScopeApprovalsRead
	scopeSessionsWrite  = ext.ScopeSessionsWrite
	scopeApprovalsWrite = ext.ScopeApprovalsWrite
)

// isDelegatedRequest 报告本请求是否为委托短票（App）——setDelegatedAuditContext 在 webAuth 里对 delegated
// 短票写 authMode="delegated"。handler 据此**只对 App 路径**叠 step-up 票据门：
//   - onboard / revoke：web 面保持免门（首接机门已摘 增量0；revoke 是自愈型轮换非删机）——仅委托路叠门；
//   - delete / attach-approve：web 面本就走操作密码门（unconditional requireOpPassword），不用此判定。
//
// 委托请求通过 requireOpPassword 调用 consumeStepUpTicket。stepUpTicketHeader 携带的票据通过校验时，按本人身份处理。
func isDelegatedRequest(c *gin.Context) bool {
	return sessiontools.IsDelegatedRequest(c)
}

// annotateDelegated 给 WS auth.login/logout 审计条目打 delegated 来源标注：结构化 authMode/scopes
// （查询/广播可见）+ Detail="delegated"（跨库持久 + 入链的来源锚点；这两条 Detail 本为空、不冲突既有内容）。
// 非 delegated 不动（account 面零回归）。
func annotateDelegated(e *AuditEntry, id Identity) {
	if !id.IsDelegated() {
		return
	}
	e.AuthMode = "delegated"
	e.Scopes = id.Scopes
	if e.Detail == "" {
		e.Detail = "delegated"
	}
}

// delegatedAuditFrom 从上下文取 authMode/scopes（setDelegatedAuditContext 写入；无则空）。
func delegatedAuditFrom(c *gin.Context) (authMode string, scopes []string) {
	if v, ok := c.Get("authMode"); ok {
		if s, ok := v.(string); ok {
			authMode = s
		}
	}
	if v, ok := c.Get("scopes"); ok {
		if s, ok := v.([]string); ok {
			scopes = s
		}
	}
	return authMode, scopes
}
