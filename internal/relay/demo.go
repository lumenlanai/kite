package relay

// 演示租户的操作限制：
// account 侧 POST /v1/demo/session（platform）给匿名用户发**预置演示账号**的短时 token，
// 该账号名下即常驻演示机群。演示凭证的能力边界（本文件唯一收口）：
//
//   可（演示叙事需要）：看机群/会话/回放、进终端看直播、注入 prompt / 应答提问 / 审批响应、
//   读文件树/取产物、接受预置分享邀请。
//
//   不可（共享租户稳定性 + 安全边界）：开裸 shell、停/杀会话、改/删/吊销/强升/重扫机器、
//   写/删文件、发起分享、授权中心 grant、创建委派、接管、删归档、设/校操作密码、改通知外发渠道。
//   —— 操作密码类经 requireOpPassword 单点拒；其余 HTTP 经 denyDemo 路由中间件；WS 经 denyDemoWS。
//
// 识别：KITE_RELAY_DEMO_ACTORS（CSV，= account 演示账号 sub）精确匹配；dev 逃生身份绝不算演示
//（isDevEscapeActor 恒放行不隔离，演示账号必须是真实 sub——config 校验拦空串）。

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// isDemoActor 报告 actor 是否为演示账号（KITE_RELAY_DEMO_ACTORS 精确匹配；逃生身份恒 false）。
func (a *App) isDemoActor(actor string) bool {
	actor = strings.TrimSpace(actor)
	if actor == "" || isDevEscapeActor(actor) {
		return false
	}
	for _, d := range a.cfg.DemoActors {
		if actor == d {
			return true
		}
	}
	return false
}

// denyDemo HTTP 路由中间件：演示凭证在受限面 → 403 + 落审计。挂在 webAuth 之后（actor 已解析）。
func (a *App) denyDemo(op string) gin.HandlerFunc {
	return func(c *gin.Context) {
		actor := webActor(c)
		if !a.isDemoActor(actor) {
			c.Next()
			return
		}
		ip, ua := auditFrom(c)
		a.audit.Log(AuditEntry{Kind: AuditDemoDenied, Actor: actor, SourceIP: ip, UA: ua, Result: "denied", Detail: op})
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "演示账号不可执行此操作"})
	}
}

// denyDemoWS WS 命令面守门：演示凭证受限 op → 审计 + true（调用方 return，不路由不广播——
// 与 denyCrossTenant 同口径：WS 无 HTTP 码，静默拒 + 审计，绝不假装放行）。
func (a *App) denyDemoWS(actor, machineID, sessionID, op string) bool {
	if !a.isDemoActor(actor) {
		return false
	}
	a.log.Warn("relay: 拒绝演示凭证受限操作",
		zap.String("actor", actor), zap.String("machine", machineID),
		zap.String("session", sessionID), zap.String("op", op))
	a.audit.Log(AuditEntry{Kind: AuditDemoDenied, Actor: actor, MachineID: machineID, SessionID: sessionID, Result: "denied", Detail: op})
	return true
}

// demoFileOpAllowed 报告文件面 op 对演示凭证是否放行（只读类放行；写/删/改拒）。
func demoFileOpAllowed(op string) bool {
	switch op {
	case "file.tree", "file.get", "file.read", "dir.list":
		return true
	}
	return false
}
