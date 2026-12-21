package relay

import (
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"
)

// 网页的「停止观察 / 取消定时」入口。
//
// 只做一件事：以登录用户本人的身份，调用与 MCP 工具同一个服务端函数（cancelWatchTool / cancelTimerTool）。
// 权限判定、状态流转、审计、通知 daemon 全在那两个函数里，这里不复制、不改行为：
// 凭据只带属主，不带会话——于是只有「本账号、本账号名下的电脑」上的观察和定时器能被停，别人的一律按不存在回 404。
// 错误回稳定码（{"error": code}），网页按码查文案；已经结束的观察 / 定时器回 200，带当前状态与 changed:false。

func (a *App) installWatchWebRoutes(web *gin.RouterGroup) {
	web.POST("/watches/:id/cancel", a.denyDemoCode("watch.cancel"), a.postWatchCancel)
	web.POST("/timers/:id/cancel", a.denyDemoCode("watch.cancel"), a.postTimerCancel)
}

func (a *App) postWatchCancel(c *gin.Context) {
	owner, ok := a.overviewWebOwner(c)
	if !ok {
		return
	}
	if a.watch == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "watch_unsupported"})
		return
	}
	raw, _ := json.Marshal(map[string]string{"watchId": c.Param("id")})
	out, err := a.watch.cancelWatchTool(c.Request.Context(), agentCredential{Owner: owner}, raw)
	if err != nil {
		writeWatchWebError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (a *App) postTimerCancel(c *gin.Context) {
	owner, ok := a.overviewWebOwner(c)
	if !ok {
		return
	}
	if a.watch == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "watch_unsupported"})
		return
	}
	raw, _ := json.Marshal(map[string]string{"timerId": c.Param("id")})
	out, err := a.watch.cancelTimerTool(c.Request.Context(), agentCredential{Owner: owner}, raw)
	if err != nil {
		writeWatchWebError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

// writeWatchWebError 把工具的错误码原样映射成状态码，不吞错；认不出的一律 503 request_unavailable。
func writeWatchWebError(c *gin.Context, err error) {
	code, status := err.Error(), http.StatusServiceUnavailable
	switch code {
	case "invalid_arguments":
		status = http.StatusBadRequest
	case "watch_not_found", "timer_not_found":
		status = http.StatusNotFound
	case "not_allowed":
		status = http.StatusForbidden
	case "session_not_running":
		status = http.StatusConflict
	default:
		code = "request_unavailable"
	}
	c.JSON(status, gin.H{"error": code})
}
