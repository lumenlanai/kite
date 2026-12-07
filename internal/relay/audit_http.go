package relay

import (
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

// 审计来源透传：HTTP 端点经 auditContext 中间件把 client IP / User-Agent 存进 gin.Context，
// 各埋点用 a.logAudit(c, ...) 落审计时自动补 source_ip / ua（移动 / 微信 UA 可辨）+ result 默认 ok。

// auditContext 中间件：把 c.ClientIP() / UA 写进上下文（key srcIP/ua），供后续 handler 取用。挂在 webAuth 链上。
func (a *App) auditContext() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(ext.CtxSourceIP, c.ClientIP())
		c.Set(ext.CtxUA, c.Request.UserAgent())
		c.Next()
	}
}

// auditFrom 从上下文取 source_ip / ua（auditContext 写入；缺则直接从请求取兜底）。
func auditFrom(c *gin.Context) (ip, ua string) {
	return ext.AuditFrom(c)
}

// logAudit 落一条 HTTP 审计，自动补 source_ip / ua（若 entry 未显式设）+ result 默认 ok +
// delegated 来源标注 authMode/scopes（从 setDelegatedAuditContext 写入的上下文取，若 entry 未显式设）。
func (a *App) logAudit(c *gin.Context, e AuditEntry) {
	if a.hasTeamPolicy() && e.Via == "" {
		e.Via = "web"
		if _, ok := c.Get("agentCredential"); ok {
			e.Via = "agent"
		}
	}
	if e.SourceIP == "" || e.UA == "" {
		ip, ua := auditFrom(c)
		if e.SourceIP == "" {
			e.SourceIP = ip
		}
		if e.UA == "" {
			e.UA = ua
		}
	}
	if e.AuthMode == "" {
		authMode, scopes := delegatedAuditFrom(c)
		if authMode != "" {
			e.AuthMode = authMode
			if e.Scopes == nil {
				e.Scopes = scopes
			}
		}
	}
	a.audit.Log(e)
}

// ── 审计取证（挂 requireRole(audit)； 从退役的 stepup_api.go carve 到此，与 step-up 正交）──

// getAuditVerify 校验审计哈希链完整性（审计管理员）。
func (a *App) getAuditVerify(c *gin.Context) {
	v, ok := a.audit.(interface {
		VerifyChain() (bool, int64, error)
	})
	if !ok {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "当前审计后端不支持链校验"})
		return
	}
	good, brokeAt, err := v.VerifyChain()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "校验失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": good, "brokeAtSeq": brokeAt})
}

// getAuditExport 流式导出审计为 JSONL（审计管理员取证）；导出本身落一条 audit.export。
func (a *App) getAuditExport(c *gin.Context) {
	// Export 走 io.Writer，仅 *mysqlAudit 实现（内存后端无取证导出需求，诚实回 503）。
	// a.audit 已被 alertingAudit 装饰 → 按接口断言（alertingAudit.Export 委托 inner；
	// 非 mysql inner 返 errAuditExportUnsupported），不再断言具体 *mysqlAudit。
	me, ok := a.audit.(interface {
		Export(AuditQuery, io.Writer) error
	})
	if !ok {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "当前审计后端不支持导出"})
		return
	}
	q := AuditQuery{
		MachineID: c.Query("machineId"),
		Kind:      AuditKind(c.Query("kind")),
	}
	if s := c.Query("since"); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			q.Since = t
		}
	}
	if s := c.Query("until"); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			q.Until = t
		}
	}
	actor := webActor(c)
	ip, ua := auditFrom(c)
	a.audit.Log(AuditEntry{Kind: AuditAuditExport, Actor: actor, SourceIP: ip, UA: ua, Result: "ok", Detail: "audit export"})
	c.Header("Content-Type", "application/x-ndjson; charset=utf-8")
	c.Status(http.StatusOK)
	if err := me.Export(q, c.Writer); err != nil {
		a.log.Warn("kite-relay: 审计导出失败", zap.Error(err))
	}
}
