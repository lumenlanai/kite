package relay

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
)

type installCodeWebHost interface {
	denyWebEntry() gin.HandlerFunc
	getInstallScriptWithCode(*gin.Context)
	postInstallCode(*gin.Context)
	postInstallCodeProgress(*gin.Context)
}

func mountInstallCodeRoutes(r ext.Router, web *gin.RouterGroup, a installCodeWebHost) {
	r.GET("/v1/install/c.sh", a.getInstallScriptWithCode)
	r.GET("/v1/install/c.ps1", a.getInstallScriptWithCode)
	web.POST("/install-codes", a.denyWebEntry(), a.postInstallCode)
	web.POST("/install-codes/progress", a.postInstallCodeProgress)
}

// postInstallCode issues an enrollment code without putting it in a URL.
func (a *App) postInstallCode(c *gin.Context) {
	if a.installCodeEnabled == nil || !a.installCodeEnabled() {
		c.JSON(http.StatusForbidden, gin.H{"error": "feature_unavailable"})
		return
	}
	var req struct {
		OS string `json:"os"`
	}
	if c.ShouldBindJSON(&req) != nil || (req.OS != "linux" && req.OS != "macos" && req.OS != "windows") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	owner := webActor(c)
	if owner == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if a.installCodes == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database_required"})
		return
	}
	base := strings.TrimRight(a.installBaseURL(c), "/")
	if !ext.ValidInstallBase(base) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "store_unavailable"})
		return
	}
	issued, err := a.installCodes.store.Issue(c.Request.Context(), uuid.NewString(), owner, "pc:"+owner, "enroll")
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "store_unavailable"})
		return
	}
	install := ext.InstallCommands(base+"/v1/install/c.sh", base+"/v1/install/c.ps1", issued.Code, false)
	commands := map[string]string{"linux": install.Unix, "macos": install.Unix, "windows": install.Windows}
	c.Header("Cache-Control", "no-store")
	response := gin.H{
		"code": issued.Code, "command": commands[req.OS], "commands": commands,
		"expiresAt": issued.ExpiresAtMS, "expiresInSec": (issued.ExpiresAtMS - a.installCodes.store.millis()) / 1000,
	}
	ctx := ext.WithGateBearer(c.Request.Context(), webBearerToken(c))
	if denial := a.peekGate(ctx, ext.GateMachineEnroll, owner, ""); denial != nil && denial.Reason != "" && denial.Limit != nil {
		response["quota"] = gin.H{
			"reason": denial.Reason, "maxMachines": denial.Limit.Max, "currentMachines": denial.Limit.Current,
			"upgradable": denial.Upgradable,
		}
	}
	c.JSON(http.StatusCreated, response)
}

// getInstallScriptWithCode validates the header and does not consume the code.
func (a *App) getInstallScriptWithCode(c *gin.Context) {
	if a.installCodes == nil {
		c.Status(http.StatusNotFound)
		return
	}
	code := c.GetHeader("X-Kite-Install-Code")
	err := a.installCodes.Fetch(c.Request.Context(), c.ClientIP(), code)
	windows := strings.HasSuffix(c.Request.URL.Path, ".ps1")
	contentType := "text/x-shellscript; charset=utf-8"
	if windows {
		contentType = "text/plain; charset=utf-8"
	}
	c.Header("Content-Type", contentType)
	c.Header("Cache-Control", "no-store")
	if err != nil {
		reason := ext.InvalidInstallExpired
		if errors.Is(err, ext.ErrDeviceCodeRateLimited) {
			reason = ext.InvalidInstallRateLimited
		}
		if err := a.Containers().WriteInvalidInstallScript(c.Writer, windows, reason); err != nil {
			a.log.Warn("invalid install script rendering failed")
		}
		return
	}
	params := a.installScriptParams(c)
	params.EnrollCode = code
	if err := a.Containers().WriteInstallScript(c.Writer, params, windows); err != nil {
		a.log.Warn("install script rendering failed")
	}
}
