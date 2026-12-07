package ext

import "github.com/gin-gonic/gin"

// SharedRelayRoutes binds the host handlers used by an installed relay edition.
type SharedRelayRoutes struct {
	MountInstallCode   func(Router, *gin.RouterGroup)
	GetHistoryBackfill gin.HandlerFunc
}
