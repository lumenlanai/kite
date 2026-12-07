package relay

import (
	"strconv"

	"github.com/gin-gonic/gin"
)

// securityHeaders 是传输加密硬化中间件：HSTSMaxAge>0 时写
// Strict-Transport-Security（强制后续走 HTTPS，含子域）。挂在 RegisterRoutes 顶层所有路由前。
// TLS 终止在 nginx（relay 容器内 HTTP，nginx 反代 443 + TLS1.2+ + WSS 升级），故套件级硬化在部署侧
// （deployments nginx 注记）；relay 侧交付 HSTS header（curl -I 可验）+ 国密 TLSProfile 预留位。
func (a *App) securityHeaders() gin.HandlerFunc {
	maxAge := a.cfg.HSTSMaxAge
	managedByProxy := a.cfg.HSTSManagedByProxy
	return func(c *gin.Context) {
		if maxAge > 0 && !managedByProxy {
			c.Header("Strict-Transport-Security", "max-age="+strconv.Itoa(maxAge)+"; includeSubDomains")
		}
		c.Next()
	}
}

// applyTrustedProxies 据配置设置 gin 信任的反代（防 X-Forwarded-For 伪造 ClientIP）：
//   - 空 proxies → SetTrustedProxies(nil)：信任 none，ClientIP 退化为 RemoteAddr（= nginx 回环 IP，客户端不可伪造）；
//     牺牲真客户端 IP 解析换取审计 source_ip / 失败锁定不可被请求方操纵（安全优先，默认值）。
//   - 配了 CIDR/IP → 只信这些 hop（如 nginx 容器网段），从受信任 hop 的 X-Forwarded-For 解出真客户端 IP。
//
// 抽成包级函数便于单测注入 gin.Engine 验「未信任时伪造 XFF 不被采信」。
func applyTrustedProxies(router *gin.Engine, proxies []string) error {
	if len(proxies) == 0 {
		return router.SetTrustedProxies(nil)
	}
	return router.SetTrustedProxies(proxies)
}
