package ext

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// 网页请求上下文里的键：核心的鉴权与审计中间件写入，插件只读。
const (
	CtxActor    = "actor"
	CtxIdentity = "identity"
	CtxSourceIP = "srcIP"
	CtxUA       = "ua"
)

// WebActor 从上下文取已校验的 actor（webAuth 中间件写入）。
func WebActor(c *gin.Context) string {
	if v, ok := c.Get(CtxActor); ok {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return "web"
}

// WebPrincipal 从上下文取已校验的身份（webAuth 中间件写入）。
func WebPrincipal(c *gin.Context) (Principal, bool) {
	v, ok := c.Get(CtxIdentity)
	if !ok {
		return Principal{}, false
	}
	id, ok := v.(Principal)
	return id, ok
}

// WebBearer 取请求头里的 Bearer 票。
func WebBearer(c *gin.Context) string {
	return BearerToken(c.Request)
}

// BearerToken 取 Authorization: Bearer 头里的票，没有时为空。
func BearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if strings.HasPrefix(h, p) {
		return strings.TrimSpace(h[len(p):])
	}
	return ""
}

// AuditFrom 从上下文取 source_ip / ua（auditContext 写入；缺则直接从请求取兜底）。
func AuditFrom(c *gin.Context) (ip, ua string) {
	if v, ok := c.Get(CtxSourceIP); ok {
		if s, ok := v.(string); ok {
			ip = s
		}
	}
	if v, ok := c.Get(CtxUA); ok {
		if s, ok := v.(string); ok {
			ua = s
		}
	}
	if ip == "" {
		ip = c.ClientIP()
	}
	if ua == "" {
		ua = c.Request.UserAgent()
	}
	return ip, ua
}

// IsDevEscapeActor 报告 actor 是否为 dev 逃生身份（无真实 account 身份，不做隔离）。
func IsDevEscapeActor(actor string) bool {
	actor = strings.TrimSpace(actor)
	return actor == "" || actor == "web"
}
