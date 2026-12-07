package relay

import (
	"errors"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

// 「用户本人在网页上亲手点的」只有这一个判据，REST 与 WS 共用，发布确认（release_api.go）也用它：
// 令牌受众命中网页客户端白名单（KITE_RELAY_WEB_CLIENT_AUDIENCES，通常是 kiteapp），且不是委托短票。
// 只排除委托短票不够——下面这些都不是用户本人在网页上点的：
//   - daemon 登录票（aud=kite-daemon）：设备流登录后以 0600 落在受控机器上，同一用户下的智能体进程都读得到；
//   - 委托短票（Delegated）：产品 / App 代用户调用；
//   - 远程凭据（kat_，见 agentMCPAuth）：上下文里虽然也写了 kiteapp 受众，但它是智能体手里的凭据；
//   - 别的产品的登录票。
//
// 开发免登录（KITE_RELAY_DEV_ALLOW_NO_WEB_AUTH，只在非生产、且没配账号 JWKS 时能开，本地闭环实验场
// deployments/local/lab.sh 用它）：这时根本不验票，没有受众可比，所有连上来的身份都按用户本人处理——
// 这个开关本身就是「这里没有身份边界」的声明，生产配置里强制关闭（config.go）。

// isUserWebIdentity 判一份已验签身份是不是用户本人的网页登录。
func (a *App) isUserWebIdentity(id Identity) bool {
	if id.IsDelegated() {
		return false
	}
	if !a.webAuthn.Enabled() {
		return true
	}
	return id.Kind == credentialWeb
}

// isUserWebSession 判这次 HTTP 请求是不是用户本人的网页会话。
func (a *App) isUserWebSession(c *gin.Context) bool {
	if isDelegatedRequest(c) {
		return false
	}
	if _, ok := c.Get("agentCredential"); ok {
		return false
	}
	id, ok := webIdentityOf(c)
	if !ok {
		return !a.webAuthn.Enabled()
	}
	return a.isUserWebIdentity(id)
}

// ctxKeyAllowDaemonLogin 由 allowDaemonLogin 写入：本次请求的路由显式接受非网页的登录票。
const ctxKeyAllowDaemonLogin = "allowDaemonLogin"

// allowDaemonLogin 只挂在入册两条路由（enroll / enroll/preflight）上，放行的是「非网页的登录票」，不只是
// kite-daemon：daemon 用设备流登录票只做这一件事（apps/kite-daemon/deviceauth.go 的 enrollWithRelay），
// 入册本身另要求 owner=sub，别的登录受众打进来也只能给自己的账号入册。与过渡期的 allowLegacyDaemonTicket
// 解耦——平台把 kite-daemon 登记为一方客户端之后，它的登录票照样只能打这两条。
func allowDaemonLogin() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(ctxKeyAllowDaemonLogin, true)
		c.Next()
	}
}

// loginNotAllowedHere：开启真验票时，非委托的登录票只认用户本人的网页登录；其余登录票（今天就是 daemon
// 设备流登录票，0600 落在受控机上，同一用户下的智能体进程都读得到）只能打 allowDaemonLogin 声明过的路由。
// 判据是正向的「不是本人网页」而不是「受众含 kite-daemon」，以后新增的登录受众默认也进不来。
// 委托短票有自己的 scope 门（enforceDelegatedScope），不在此列；开发免登录没有受众可比，也不在此列。
func (a *App) loginNotAllowedHere(c *gin.Context, id Identity) bool {
	if !a.webAuthn.Enabled() || id.IsDelegated() || c.GetBool(ctxKeyAllowDaemonLogin) {
		return false
	}
	return !a.isUserWebIdentity(id)
}

// ErrNonWebLogin：验签通过，但这是一张非网页的登录票，而这条路由不收它（resolveWebIdentityWithToken 判出）。
var ErrNonWebLogin = errors.New("kite: 这条路由只收用户本人的网页登录")

// auditNonWebLogin 记一条越界审计。在验票咽喉里记，所以 resolveWebActor 的回落路径也留痕。
func (a *App) auditNonWebLogin(c *gin.Context, id Identity) {
	target := c.FullPath()
	if target == "" {
		target = c.Request.URL.Path
	}
	a.audit.Log(AuditEntry{
		Kind: AuditScopeDenied, Actor: id.Actor, SourceIP: c.ClientIP(), UA: c.Request.UserAgent(),
		Target: target, Result: "denied", Detail: "non-web-login: " + c.Request.Method + " " + target,
		AuthMode: "login", // 本机设备凭据这类非网页登录票，和应用越权（delegated）分开
	})
}

// denyNonWebLogin 回 403 user_identity_required。拒的是一张验过签的真票，不计入 IP 失败锁定。
func denyNonWebLogin(c *gin.Context) { ext.DenyNonWebLogin(c) }
