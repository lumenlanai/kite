package relay

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// secTestApp 构建一个开失败锁定的测试 app（stubWebAuthn：Bearer X → user-X）。
// （原 secStepUpApp——step-up TOTP 已退役 ，不再开 StepUpRequired。）
func secTestApp(t *testing.T) (*App, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	app := NewApp(&Config{
		HSTSMaxAge:           63072000,
		AuthLockoutThreshold: 3,
		AuthLockoutWindow:    time.Minute,
		AuthLockoutCooldown:  time.Minute,
	}, zap.NewNop())
	useTestWebAuthn(app, stubWebAuthn{})
	r := gin.New()
	app.RegisterRoutes(r)
	return app, r
}

// AC-15 token 不落 URL：daemon connect 经 ?token= query 不再被接受 → 401。
func TestDaemonConnectQueryTokenRejected(t *testing.T) {
	_, r := secTestApp(t)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/daemon/connect?token=kite_whatever", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("query token 应被拒 401, got %d body=%s", w.Code, w.Body.String())
	}
}
