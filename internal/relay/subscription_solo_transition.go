package relay

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// neutralSubscriptionView 是没有会员提供方时 GET /v1/subscription 的回答：生效中、并发不限，没有档位与试用。
// 并发不限对外仍发 999 并配 concurrentUnlimited（旧客户端把负数当成没有名额）。
type neutralSubscriptionView struct {
	Plan                string `json:"plan"`
	Tier                string `json:"tier"`
	Status              string `json:"status"`
	MaxConcurrent       int    `json:"maxConcurrent"`
	ConcurrentUnlimited bool   `json:"concurrentUnlimited"`
}

func (a *App) getNeutralSubscription(c *gin.Context) {
	if _, err := a.resolveWebActor(c); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	c.JSON(http.StatusOK, neutralSubscriptionView{Status: "active", MaxConcurrent: 999, ConcurrentUnlimited: true})
}

// WEB-bill removes this route after migrating the personal web client.
func (p *soloPlugin) mountLegacyView(web *gin.RouterGroup) {
	web.GET("/subscription", p.host.Web().GetNeutralSubscription)
}
