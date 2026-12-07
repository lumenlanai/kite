package relay

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/num"
)

// 操作密码端点。挂在 cors + auditContext + webAuth（+ per-actor 限流）链上。
// 「用时才设」：高危动作触发 → requireOpPassword 回 401 op_password_required(hasPin) → 前端弹层顺势
// 设置（无 PIN）或校验（有 PIN）→ 通过后重发原请求。

// postOpPwSet 设置 / 修改操作密码：
//   - 未设置 → SetPIN(pin)（首次无门、设完即得放行窗口）；
//   - 已设置 → 须带 oldPin 走 ChangePIN（验旧密码，防会话劫持者覆盖）；忘记旧密码走短信重置（另端点）。
func (a *App) postOpPwSet(c *gin.Context) {
	actor := webActor(c)
	var req struct {
		Pin    string `json:"pin"`
		OldPin string `json:"oldPin"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体无效"})
		return
	}
	has, err := a.opPassword.HasPIN(c.Request.Context(), actor)
	if err != nil {
		a.log.Warn("kite-relay: 操作密码查状态失败", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "服务暂不可用"})
		return
	}

	if !has {
		// 首次设置。
		if err := a.opPassword.SetPIN(c.Request.Context(), actor, req.Pin); err != nil {
			a.writeOpPwSetError(c, err)
			return
		}
		a.grantOpPasswordSession(c, actor)
		ip, ua := auditFrom(c)
		a.audit.Log(AuditEntry{Kind: AuditAuthStepUp, Actor: actor, SourceIP: ip, UA: ua, Result: "ok", Detail: "op_password_set"})
		c.JSON(http.StatusOK, gin.H{"ok": true, "freshUntil": a.opPassword.FreshUntil(actor)})
		return
	}

	// 改密：须验旧密码。旧密码错也计入 E6 失败锁定（防拿会话暴力试旧密码换新）。
	ip, ua := auditFrom(c)
	if req.OldPin == "" {
		// 已设置却没带原密码：引导走改密（提供原密码）/ 短信重置，不当作空密码校验（避免误导性 401）。
		c.JSON(http.StatusConflict, gin.H{"error": "已设置操作密码，修改须提供原密码或短信重置", "hasPin": true})
		return
	}
	if locked, retry := a.lockedActor(actor); locked {
		c.Header("Retry-After", strconv.Itoa(num.RetryAfterSecs(retry)))
		c.JSON(http.StatusLocked, gin.H{"error": "尝试过多，已临时锁定，请稍后再试", "retryAfter": num.RetryAfterSecs(retry)})
		return
	}
	ok, err := a.opPassword.ChangePIN(c.Request.Context(), actor, req.OldPin, req.Pin)
	if err != nil {
		a.writeOpPwSetError(c, err)
		return
	}
	if !ok {
		a.recordAuthFailure(c, actor, ip, AuditAuthStepUp, "")
		c.JSON(http.StatusUnauthorized, gin.H{"error": "原操作密码不正确"})
		return
	}
	a.resetAuthFailure(actor, ip)
	a.grantOpPasswordSession(c, actor)
	a.audit.Log(AuditEntry{Kind: AuditAuthStepUp, Actor: actor, SourceIP: ip, UA: ua, Result: "ok", Detail: "op_password_changed"})
	c.JSON(http.StatusOK, gin.H{"ok": true, "freshUntil": a.opPassword.FreshUntil(actor)})
}

// writeOpPwSetError 把 SetPIN/ChangePIN 的领域错映射为 HTTP。
func (a *App) writeOpPwSetError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, ErrOpPasswordWeak):
		c.JSON(http.StatusBadRequest, gin.H{"error": "操作密码须为 6 位数字"})
	case errors.Is(err, ErrOpPasswordReenrollDenied):
		// 已设置却走首次设置路径：引导改密 / 短信重置（防劫持者覆盖）。
		c.JSON(http.StatusConflict, gin.H{"error": "已设置操作密码，修改须验证原密码或短信重置"})
	case errors.Is(err, ErrOpPasswordNotSet):
		c.JSON(http.StatusBadRequest, gin.H{"error": "尚未设置操作密码"})
	default:
		a.log.Warn("kite-relay: 操作密码设置失败", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "设置失败"})
	}
}

// postOpPwVerify 校验操作密码 → 成功 Grant + 落审计；失败计入 E6 锁定（5 次错临时锁）。
func (a *App) postOpPwVerify(c *gin.Context) {
	actor := webActor(c)
	ip, ua := auditFrom(c)
	if locked, retry := a.lockedActor(actor); locked {
		c.Header("Retry-After", strconv.Itoa(num.RetryAfterSecs(retry)))
		c.JSON(http.StatusLocked, gin.H{"error": "尝试过多，已临时锁定，请稍后再试", "retryAfter": num.RetryAfterSecs(retry)})
		return
	}
	var req struct {
		Pin string `json:"pin"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体无效"})
		return
	}
	ok, err := a.opPassword.VerifyPIN(c.Request.Context(), actor, req.Pin)
	if errors.Is(err, ErrOpPasswordNotSet) {
		c.JSON(http.StatusConflict, gin.H{"error": "op_password_not_set"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "校验失败"})
		return
	}
	if !ok {
		a.recordAuthFailure(c, actor, ip, AuditAuthStepUp, "")
		c.JSON(http.StatusUnauthorized, gin.H{"error": "操作密码不正确"})
		return
	}
	a.resetAuthFailure(actor, ip)
	a.grantOpPasswordSession(c, actor)
	a.logAudit(c, AuditEntry{Kind: AuditAuthStepUp, Actor: actor, SourceIP: ip, UA: ua, Result: "ok", Detail: "op_password_verify"})
	c.JSON(http.StatusOK, gin.H{"ok": true, "freshUntil": a.opPassword.FreshUntil(actor)})
}

// getOpPwStatus 报告 actor 操作密码状态 + 当前放行窗口（前端判是否需设置 / 挑战）。
func (a *App) getOpPwStatus(c *gin.Context) {
	actor := webActor(c)
	has, err := a.opPassword.HasPIN(c.Request.Context(), actor)
	if err != nil {
		a.log.Warn("kite-relay: 操作密码查状态失败", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "服务暂不可用"})
		return
	}
	resp := gin.H{
		"hasPin":   has,
		"required": a.opPassword.required,
	}
	if t := a.opPassword.FreshUntil(actor); !t.IsZero() {
		resp["freshUntil"] = t
	}
	c.JSON(http.StatusOK, resp)
}

// postOpPwResetSend 发操作密码重置短信码到本人绑定手机：转发 account
// sensitive/send（account 拥有 SMS 客户端 + 绑定手机；relay 不持短信凭据）。防劫持：码发到绑定手机、非入参。
func (a *App) postOpPwResetSend(c *gin.Context) {
	env, err := a.callAccountSensitive(c.Request.Context(), webBearerToken(c), "sensitive/send",
		map[string]string{"purpose": opPasswordResetPurpose})
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "短信服务暂不可用，请稍后再试"})
		return
	}
	switch env.Code {
	case sensitiveCodeOK:
		c.JSON(http.StatusOK, gin.H{"ok": true, "expiresIn": env.Data.ExpiresIn})
	case sensitiveCodeNoBoundPhone:
		c.JSON(http.StatusConflict, gin.H{"error": "op_password_reset_no_phone"}) // 前端 humanize：账号未绑定手机
	case sensitiveCodeRateLimited:
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "发送过于频繁，请稍后再试"})
	default:
		c.JSON(http.StatusBadGateway, gin.H{"error": "短信发送失败，请稍后再试"})
	}
}

// postOpPwResetVerify 校短信码 + 设新操作密码：先校新 PIN 格式（不白耗验证码），
// 再转发 account sensitive/verify（单次消费）；ok → ResetPIN 覆盖 + 授予放行窗口。
func (a *App) postOpPwResetVerify(c *gin.Context) {
	actor := webActor(c)
	var req struct {
		Code string `json:"code"`
		Pin  string `json:"pin"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体无效"})
		return
	}
	if !validPIN(req.Pin) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "操作密码须为 6 位数字"})
		return
	}
	env, err := a.callAccountSensitive(c.Request.Context(), webBearerToken(c), "sensitive/verify",
		map[string]string{"purpose": opPasswordResetPurpose, "code": req.Code})
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "短信服务暂不可用，请稍后再试"})
		return
	}
	switch {
	case env.Code == sensitiveCodeOK && env.Data.OK:
		if e := a.opPassword.ResetPIN(c.Request.Context(), actor, req.Pin); e != nil {
			a.log.Warn("kite-relay: 操作密码重置落库失败", zap.Error(e))
			c.JSON(http.StatusInternalServerError, gin.H{"error": "重置失败"})
			return
		}
		a.grantOpPasswordSession(c, actor)
		ip, ua := auditFrom(c)
		a.logAudit(c, AuditEntry{Kind: AuditAuthStepUp, Actor: actor, SourceIP: ip, UA: ua, Result: "ok", Detail: "op_password_reset"})
		c.JSON(http.StatusOK, gin.H{"ok": true, "freshUntil": a.opPassword.FreshUntil(actor)})
	case env.Code == sensitiveCodeBadCode:
		c.JSON(http.StatusUnauthorized, gin.H{"error": "验证码错误或已过期"})
	default:
		c.JSON(http.StatusBadGateway, gin.H{"error": "校验失败，请稍后再试"})
	}
}

// requireOpPassword 是高危 HTTP 动作操作密码守门：未通过 → 写 401 op_password_required(hasPin) + 落审计，返回 false。
// hasPin 让前端区分「引导设置」（无 PIN）vs「弹校验」（有 PIN）。gating 在 relay 端、与 UA 无关 → 移动 / 微信内同强制。
func (a *App) requireOpPassword(c *gin.Context, actor string) bool {
	return a.requireOpPasswordWith(c, actor, func() bool { return a.opPassword.Require(actor) })
}

// sessionKeyOf 取本次请求的登录会话标识（验签后写进上下文的身份里）。
func (a *App) sessionKeyOf(c *gin.Context) string {
	if v, ok := c.Get("identity"); ok {
		if id, ok := v.(Identity); ok {
			return id.SessionKey
		}
	}
	return ""
}

// grantOpPasswordSession 在校验成功后把放行窗口也记到这个会话上。
func (a *App) grantOpPasswordSession(c *gin.Context, actor string) {
	a.opPassword.GrantSession(actor, a.sessionKeyOf(c))
}

func (a *App) requireOpPasswordWith(c *gin.Context, actor string, passes func() bool) bool {
	// 演示凭证单点拒（R6，demo.go）：全部操作密码守门面（分享/授权/委派/接管/删机/删归档）对演示账号关死——
	// 演示账号是共享匿名身份，不存在「本人」可通过 step-up 的语义。
	if a.isDemoActor(actor) {
		ip, ua := auditFrom(c)
		a.audit.Log(AuditEntry{Kind: AuditDemoDenied, Actor: actor, SourceIP: ip, UA: ua, Result: "denied", Detail: "op_password_surface"})
		c.JSON(http.StatusForbidden, gin.H{"error": "演示账号不可执行此操作"})
		return false
	}
	if passes() {
		return true
	}
	// 使用 stepUpTicketHeader 携带的有效票据可用生物识别替代操作密码。票据
	// 与操作密码在门处等价——校验通过即 Grant 放行窗口并放行本次（demo 账号已在上方单点拒、不达此）。
	if a.consumeStepUpTicket(c, actor) {
		return true
	}
	// 查是否已设 PIN（决定前端弹「设置」还是「校验」）；查失败保守当已设（走校验路径、不误导去设置覆盖）。
	hasPin := true
	if h, err := a.opPassword.HasPIN(c.Request.Context(), actor); err == nil {
		hasPin = h
	}
	// logAudit 自动补 source_ip/ua + delegated 来源标注（authMode/scopes， 判据4）；
	// 非委托（web）路径 authMode 空 → 不加标注，语义与原 a.audit.Log 一致（零回归）。
	a.logAudit(c, AuditEntry{Kind: AuditAuthStepUp, Actor: actor, Result: "denied", Detail: "op_password_required"})
	c.JSON(http.StatusUnauthorized, gin.H{"error": "op_password_required", "hasPin": hasPin})
	return false
}

// consumeStepUpTicket 尝试用请求携带的 account step-up 票据过门（FaceID 代二级密码消费面）：
//   - 未配 JWKS（dev 逃生）/ 无票 → 返回 false（静默走操作密码门，无票不刷审计）；
//   - 带票校验通过 → opPassword.Grant(actor)（等价 VerifyPIN，授予放行窗口「一次 FaceID 一串动作」）+
//     落审计标注 step-up 通道与票据主体（jti/device），返回 true；
//   - 带票但无效 / 过期 / 复用 / 跨用途 / 跨用户 → 落审计（denied + 分类原因），返回 false（由调用方统一回
//     op_password_required，不新造码、不破坏旧客户端）。
func (a *App) consumeStepUpTicket(c *gin.Context, actor string) bool {
	if a.stepUp == nil {
		return false // 未配 account JWKS（dev 逃生）：票据通道关闭，仅走操作密码。
	}
	tok := strings.TrimSpace(c.GetHeader(stepUpTicketHeader))
	if tok == "" {
		return false // 无票：静默走操作密码门（避免每次无票请求刷审计）。
	}
	ticket, err := a.stepUp.Verify(c.Request.Context(), tok, actor)
	if err != nil {
		// 带了票却校验失败：落审计（含分类原因），供越权 / 重放 / 跨用途取证。logAudit 自动补 source_ip/ua +
		// delegated 标注（判据4）；非委托路径 authMode 空 → 语义同原 a.audit.Log。
		a.logAudit(c, AuditEntry{Kind: AuditAuthStepUp, Actor: actor,
			Result: "denied", Detail: "stepup_ticket_" + stepUpReason(err)})
		return false
	}
	a.opPassword.Grant(actor) // 等价操作密码 VerifyPIN：授予放行窗口（一次二次确认一串动作）。
	a.grantOpPasswordSession(c, actor)
	a.logAudit(c, AuditEntry{Kind: AuditAuthStepUp, Actor: actor,
		Result: "ok", Target: ticket.DeviceID,
		Detail: "stepup_ticket_accepted jti=" + ticket.JTI + " amr=" + ticket.AMR})
	return true
}
