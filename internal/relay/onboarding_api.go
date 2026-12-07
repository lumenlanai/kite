package relay

import (
	"bytes"
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
)

// 首登激活引导端点：GET/PUT /v1/onboarding，按账号 key、跨设备一致。挂 web 组
// （cors + webAuth），handler 内再过 resolveWebActor 取已验签 actor。owner-scoped 天然隔离（按 actor 读写自己一行）。
//
// 红线 G1：GET 失败 / 空态须诚实可见 + 可执行出口——故无行时回「全 false + 空 checklist」默认态（web 据此
// 渲染空状态激活屏，永远有出口），DB 读错也回默认态（best-effort，不让引导端点把整页卡死）。

// onboardingView 是 GET/PUT /v1/onboarding 的出入参契约（camelCase，对前端 stores/onboarding.ts）。
// Checklist 为不透明对象：relay 不解析其键（完成判据语义全在 web）。
type onboardingView struct {
	Completed bool            `json:"completed"`
	Dismissed bool            `json:"dismissed"`
	TourSeen  bool            `json:"tourSeen"`
	Checklist json.RawMessage `json:"checklist"`
}

// emptyChecklist 是 checklist 的空对象默认值（web 缺键即 false；绝不回 null，免前端判空分叉）。
var emptyChecklist = json.RawMessage(`{}`)

func onboardingViewFromState(st *OnboardingState) onboardingView {
	v := onboardingView{Checklist: emptyChecklist}
	if st == nil {
		return v
	}
	v.Completed = st.Completed
	v.Dismissed = st.Dismissed
	v.TourSeen = st.TourSeen
	if len(st.Checklist) > 0 {
		v.Checklist = st.Checklist
	}
	return v
}

// getOnboarding 返回当前 actor 的首登引导状态（无行 → 默认空态；读错也回默认态，不卡页面）。
func (a *App) getOnboarding(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	st, _, gerr := a.onboarding.Get(c.Request.Context(), actor)
	if gerr != nil {
		// G1：读错不抛 500 卡死引导——记日志后回默认态，web 仍能渲染空状态激活屏（有可执行出口）。
		a.log.Warn("onboarding: 读取状态失败，回默认空态", zap.String("account", actor), zap.Error(gerr))
		c.JSON(http.StatusOK, onboardingViewFromState(nil))
		return
	}
	c.JSON(http.StatusOK, onboardingViewFromState(st))
}

// putOnboarding 写入当前 actor 的首登引导状态（整体覆盖式 Upsert）。checklist 校验为 JSON 对象 + 限体积
// （防灌写）；空体 / 缺 checklist 容忍（回落空对象）。owner-scoped：只写 actor 自己一行。
func (a *App) putOnboarding(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var req onboardingView
	if c.Request.ContentLength != 0 {
		// 限体积读 body（checklist 是小对象，4KB 足够；超限直接 413，防灌写共享表）。
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, onboardingChecklistMaxBytes+1<<10)
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": agenttext.T(agenttext.ZH, "onboarding.request_format", nil)})
			return
		}
	}
	checklist, ok := sanitizeChecklist(req.Checklist)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": agenttext.T(agenttext.ZH, "onboarding.checklist_invalid", nil)})
		return
	}
	st := &OnboardingState{
		AccountID: actor,
		Completed: req.Completed,
		Dismissed: req.Dismissed,
		TourSeen:  req.TourSeen,
		Checklist: checklist,
	}
	if err := a.onboarding.Upsert(c.Request.Context(), st); err != nil {
		a.log.Warn("onboarding: 写入状态失败", zap.String("account", actor), zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": agenttext.T(agenttext.ZH, "onboarding.save_failed", nil)})
		return
	}
	c.JSON(http.StatusOK, onboardingViewFromState(st))
}

// sanitizeChecklist 校验 checklist 是合法 JSON 对象且不超体积上限。空 / null → 回落空对象 {}（不存 null）。
// 非对象（数组 / 标量）→ 拒（false）。relay 不解析对象内部键（web 拥有语义），只保证它是个 bounded 对象。
func sanitizeChecklist(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return emptyChecklist, true
	}
	if len(trimmed) > onboardingChecklistMaxBytes {
		return nil, false
	}
	// 必须是 JSON 对象（首非空字节为 '{'，且整体能解成 map）——拒数组 / 标量。
	if trimmed[0] != '{' {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, false
	}
	// 重新 marshal（紧凑、去多余空白）后存储——既归一化又再确认合法。
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}
