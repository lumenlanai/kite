package relay

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// errManagedActionUnavailable 是新建托管行动的入口一律给出的稳定码（2026-10-15 用户决策，见
// D-托管入口下线）。
//
// 覆盖 POST /v1/workflows、POST /v1/action/projects、POST /v1/action/intake 和旧项目的启动入口。
// 已有托管行动的查看、停止、回复不受影响。
// relay 只回码不回文案，界面按码查文案。
const errManagedActionUnavailable = "managed_action_unavailable"

// managedActionUnavailable 回 409：当前状态下这件事做不了，调用方不该重试。
func (a *App) managedActionUnavailable(c *gin.Context) {
	if _, err := a.resolveWebActor(c); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	c.JSON(http.StatusConflict, gin.H{"error": errManagedActionUnavailable})
}
