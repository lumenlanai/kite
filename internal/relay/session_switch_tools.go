package relay

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// 对话中途换模型 / 思考深度的两个入口：MCP 工具与网页 HTTP 接口，都只经 requestSessionSwitch /
// cancelSessionSwitch，读到的是同一个切换槽。

// switchRejectionHints 给智能体看的下一步。Error() 仍只回码。
var switchRejectionHints = map[string]string{
	errSwitchUnsupported:     agenttext.T(agenttext.ZH, "tool.switch_session_model.unsupported", nil),
	errSwitchModelNotListed:  agenttext.T(agenttext.ZH, "tool.switch_session_model.model_not_listed", nil),
	errSwitchEffortNotListed: agenttext.T(agenttext.ZH, "tool.switch_session_model.effort_not_listed", nil),
	errSwitchAckRequired:     "换模型必须带 acknowledgeQualityImpact=true：先告诉用户「对话进行到一半换模型，可能影响回答质量」并得到同意，不要替用户默认同意。只换深度不需要。",
	errSwitchSessionEnded:    "这个对话已经结束，不能再换模型。",
	errSwitchMachineOffline:  "这台电脑不在线，什么都没记；等它连上再请求。",
	errSwitchInProgress:      "上一次切换正在生效，等它结束（wait_events 的 session.model_switch，或 get_session 的 lastSwitch）再说。",
}

// executeSessionSwitchTool 是 switch_session_model / cancel_session_switch 的 MCP 实现。调用方已核过会话归属。
func (a *App) executeSessionSwitchTool(ctx context.Context, owner string, s Session, method string, p sessionToolArgs) (any, error) {
	switch method {
	case sessiontools.SwitchModel:
		// 提请之前的事件游标：换得快的请求在智能体转头去等之前就结束了，不带游标的 wait_events 只从「现在」起等，会错过它。
		head, headErr := uint64(0), errors.New("no_event_owner")
		if evOwner := a.loopOwnerOf(s); evOwner != "" {
			_, head, headErr = a.agentEvents.AgentEventBounds(ctx, evOwner)
		}
		view, merged, err := a.requestSessionSwitch(ctx, owner, s.ID, switchInput{Model: p.Model, Effort: p.Effort, Acknowledged: p.AcknowledgeQualityImpact})
		if err != nil {
			return nil, switchToolError(err)
		}
		out := switchToolResult(s.ID, view)
		if merged {
			out["merged"] = true
		}
		if headErr == nil {
			out["cursor"] = strconv.FormatUint(head, 10)
		}
		return out, nil
	case sessiontools.CancelSwitch:
		if strings.TrimSpace(p.RequestID) == "" {
			return nil, beforeToolEffect(errors.New("invalid_arguments"))
		}
		view, err := a.cancelSessionSwitch(owner, s.ID, p.RequestID)
		var rej switchRejection
		switch {
		case err == nil:
			return switchToolResult(s.ID, view), nil
		case errors.As(err, &rej) && rej.code == errSwitchNotCancelable && view != nil:
			// 不是调用失败：回它当前的状态，智能体据此判断。
			out := switchToolResult(s.ID, view)
			out["ok"], out["reason"] = false, errSwitchNotCancelable
			return out, nil
		}
		return nil, switchToolError(err)
	}
	return nil, errors.New("unknown_tool")
}

func switchToolResult(sessionID string, v *switchView) map[string]any {
	out := map[string]any{"sessionId": sessionID, "requestId": v.RequestID, "state": v.State, "target": v.Target, "before": v.Before}
	if v.Reason != "" {
		out["reason"] = v.Reason
	}
	if v.Notes != nil {
		out["notes"] = v.Notes
	}
	return out
}

// switchToolError 把提请被拒收成 MCP 错误：写入前拒绝的码都进 derivedNoEffectReasons，带上给智能体的下一步。
func switchToolError(err error) error {
	var rej switchRejection
	if !errors.As(err, &rej) {
		return err
	}
	base := errors.New(rej.code)
	if hint := switchRejectionHints[rej.code]; hint != "" {
		return beforeToolEffect(hintedError{code: rej.code, hint: hint})
	}
	return beforeToolEffect(base)
}

// ── 网页 HTTP ─────────────────────────────────────────────────────────

//	POST /v1/sessions/:id/switch                  提请换模型 / 深度
//	POST /v1/sessions/:id/switch/:rid/cancel      撤销排队中的请求
//
// 成功回 {request, merged}；被拒回 4xx {error: 码}，码只有上面那组，网页按码查文案并有兜底。

type switchBody struct {
	Model                    string `json:"model"`
	Effort                   string `json:"effort"`
	AcknowledgeQualityImpact bool   `json:"acknowledgeQualityImpact"`
}

func (a *App) registerSwitchRoutes(web *gin.RouterGroup) {
	web.POST("/sessions/:id/switch", a.denyDemo("session.switch-model"), a.postSessionSwitch)
	web.POST("/sessions/:id/switch/:rid/cancel", a.denyDemo("session.switch-model"), a.postSessionSwitchCancel)
}

func switchHTTPStatus(code string) int {
	switch code {
	case "not_found":
		return http.StatusNotFound
	case "invalid_arguments":
		return http.StatusBadRequest
	case "execution_denied", "observe_only":
		return http.StatusForbidden
	case errSwitchUnsupported, errSwitchModelNotListed, errSwitchEffortNotListed, errSwitchAckRequired,
		errSwitchSessionEnded, errSwitchMachineOffline, errSwitchInProgress, errSwitchNotCancelable:
		return http.StatusConflict
	}
	return http.StatusServiceUnavailable
}

func switchHTTPError(c *gin.Context, err error, view *switchView) {
	var rej switchRejection
	code := "request_unavailable"
	if errors.As(err, &rej) {
		code = rej.code
	}
	body := gin.H{"error": code}
	if view != nil {
		body["request"] = view
	}
	c.JSON(switchHTTPStatus(code), body)
}

func (a *App) postSessionSwitch(c *gin.Context) {
	var b switchBody
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	if c.ShouldBindJSON(&b) != nil {
		switchHTTPError(c, switchRejection{"invalid_arguments"}, nil)
		return
	}
	view, merged, err := a.requestSessionSwitch(c.Request.Context(), webActor(c), c.Param("id"),
		switchInput{Model: b.Model, Effort: b.Effort, Acknowledged: b.AcknowledgeQualityImpact})
	if err != nil {
		switchHTTPError(c, err, nil)
		return
	}
	c.JSON(http.StatusOK, gin.H{"request": view, "merged": merged})
}

func (a *App) postSessionSwitchCancel(c *gin.Context) {
	view, err := a.cancelSessionSwitch(webActor(c), c.Param("id"), c.Param("rid"))
	if err != nil {
		switchHTTPError(c, err, view)
		return
	}
	c.JSON(http.StatusOK, gin.H{"request": view})
}
