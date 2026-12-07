package relay

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/go-sql-driver/mysql"
	"go.uber.org/zap"
)

// ── 回归：DB 故障绝不冒充「token 无效」（2026-07-17 dev-pc-01 整夜掉线事故）─────────────────
//
// 事故链：relay 一次瞬时 DB 查询失败 → Verify 返 ErrTokenInvalid（原注释：「不存在 / 查询失败一律
// 按无效」）→ handleDaemonConnect 回 **401** → daemon 收 401 即清本机凭证（不可逆）→ 该机无 refresh
// → 回落交互式设备授权 → 凌晨无人点批准 → device_code 每 10 分钟过期一轮 → 机器永久搁浅。
// 事后查生产库：该机 token revoked=0 / removed=0 **始终有效**，relay 从未吊销过——纯粹误判。
//
// 判据：**查询失败 ≠ 查不到**。前者我们答不出，必须回可重试的 503；只有后者才是对凭证的确定性否定。

// stubUnavailableAuthn 让 Verify 恒返 ErrAuthUnavailable，用于钉死 HTTP 层的状态码契约。
type stubUnavailableAuthn struct{ Authn }

func (stubUnavailableAuthn) Verify(string) (MachineToken, error) {
	return MachineToken{}, ErrAuthUnavailable
}
func (stubUnavailableAuthn) IsRemovedToken(string) bool { return false }

// HTTP 契约：校验后端不可用 → daemon connect 得 **503 + Retry-After**，而非 401。
// 这是把「误判」挡在 daemon 清凭证之前的那道门（daemon 只对 401 清凭证，5xx 一律退避重连）。
func TestDaemonConnectAuthUnavailableReturns503Not401(t *testing.T) {
	gin.SetMode(gin.TestMode)
	app := NewApp(&Config{
		AuthLockoutThreshold: 3,
		AuthLockoutWindow:    time.Minute,
		AuthLockoutCooldown:  time.Minute,
	}, zap.NewNop())
	app.authn = stubUnavailableAuthn{}
	r := gin.New()
	app.RegisterRoutes(r)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/daemon/connect", nil)
	req.Header.Set("Authorization", "Bearer kite_some_valid_looking_token")
	r.ServeHTTP(w, req)

	if w.Code == http.StatusUnauthorized {
		t.Fatal("后端故障回 401 = 事故根因：daemon 会据此清掉完全有效的凭证并永久等人工授权")
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("校验后端不可用应回 503（可重试），got %d body=%s", w.Code, w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("503 应带 Retry-After 提示 daemon 稍后重试")
	}
}
