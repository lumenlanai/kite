package relay

import "github.com/gin-gonic/gin"

// decision_via.go —— 待决项是从哪个渠道答复的（resolved_via）。
//
// 审计区分网页、手机应用、智能体凭据和语音答复。渠道由本次调用通过认证的身份确定。

const (
	decisionViaWeb   = "web"   // 用户本人的网页登录
	decisionViaApp   = "app"   // 手机应用通过原生应用委托身份作答
	decisionViaAgent = "agent" // 智能体凭据或会话工具代用户答复
)

// decisionViaOfConn 取一条 WS 连接的答复渠道：App 的连接握手时就定了，不是网页登录。
func decisionViaOfConn(c *wsConn) string {
	if c != nil && c.decisionApp && !c.userWeb {
		return decisionViaApp
	}
	return decisionViaWeb
}

// decisionViaOfRequest 取 REST 请求的答复来源。本人网页登录为 web，受认可的手机应用委托为 app。
func (a *App) decisionViaOfRequest(c *gin.Context) string {
	if a.isUserWebSession(c) {
		return decisionViaWeb
	}
	if id, ok := webIdentityOf(c); ok && a.appDecisionIdentity(id, scopeApprovalsWrite) {
		return decisionViaApp
	}
	return decisionViaWeb
}
