package relay

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

type supportedAgentPublicView struct {
	Name    string `json:"name"`
	Vendor  string `json:"vendor"`
	Display string `json:"display"`
	// 行首智能体标识：图标文件名主干、是否单色、是否有深色版、动作。均可缺省。
	Icon     string `json:"icon,omitempty"`
	IconMono bool   `json:"iconMono,omitempty"`
	IconDark bool   `json:"iconDark,omitempty"`
	Motion   string `json:"motion,omitempty"`
}

// getSupportedAgents 把 wire.SupportedVendors 作为产品文案和 tooltip 的唯一后端清单。
// 不暴露 bin/alias 等实现细节，避免各 Web 入口继续维护会漂移的厂商字典。
func (a *App) getSupportedAgents(c *gin.Context) {
	agents := make([]supportedAgentPublicView, 0, len(wire.SupportedVendors))
	for _, spec := range wire.SupportedVendors {
		agents = append(agents, supportedAgentPublicView{
			Name: spec.Name, Vendor: spec.Vendor, Display: spec.Display,
			Icon: spec.Icon, IconMono: spec.IconMono, IconDark: spec.IconDark, Motion: spec.Motion,
		})
	}
	c.Header("Cache-Control", "private, max-age=3600")
	c.JSON(http.StatusOK, gin.H{"agents": agents})
}
