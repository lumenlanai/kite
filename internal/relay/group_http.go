package relay

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

func (a *App) registerGroupRoutes(web *gin.RouterGroup) {
	web.GET("/groups", groupRoutePending)
	web.POST("/groups", groupRoutePending)
	web.GET("/groups/:id", groupRoutePending)
	web.POST("/groups/:id/members", groupRoutePending)
	web.POST("/groups/:id/messages", groupRoutePending)
	web.GET("/groups/:id/messages", groupRoutePending)
	web.POST("/groups/:id/control", groupRoutePending)
	web.POST("/groups/:id/topics", groupRoutePending)
	web.POST("/groups/:id/topic/end", groupRoutePending)
	web.POST("/groups/:id/topic/minutes", groupRoutePending)
	web.POST("/groups/:id/topics/:tid/draft", groupRoutePending)
	web.POST("/groups/:id/topics/:tid/plan", groupRoutePending)
	web.GET("/groups/:id/files", groupRoutePending)
	web.GET("/groups/:id/files/*path", groupRoutePending)
	web.PUT("/groups/:id/files/*path", groupRoutePending)
	web.GET("/plans", groupRoutePending)
	web.GET("/plans/:id", groupRoutePending)
	web.GET("/plans/:id/download", groupRoutePending)
	web.POST("/plans", groupRoutePending)
	web.GET("/object-storage", groupRoutePending)
}

func groupRoutePending(c *gin.Context) {
	c.Status(http.StatusNotImplemented)
}
