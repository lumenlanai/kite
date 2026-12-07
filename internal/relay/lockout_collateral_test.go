package relay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/relaytest"
)

// 这里验证 Web 鉴权锁定的错误隔离。同一出口上的失败鉴权可能触发 IP 锁定，
// 但有效凭证和正常过期的访问票据不应受到影响。
//
// 三条断言对应三个用户可感知症状：
//   1. 过期 access token（正常生命周期事件，非攻击）也被计入锁定 → 挂着页面超 15 分钟就自锁；
//   2. 锁定维度是 IP 而非账号 → 换账号、换设备、动另一台机器一并冻结；
//   3. webAuth 是中间件、位于 requireOpPassword 之前 → 锁定后高危动作直接 423，
//      前端永远收不到 401 op_password_required，安全码输入框弹不出来。

// expiredTokenWebAuthn 桩：把「已过期」的 access token 与「伪造/无效」token 区分开。
// 前者是每个用户每 15 分钟必然经历一次的正常生命周期事件（account 的
// defaultAccessTokenExpiresIn = 15 * 60），后者才是攻击信号。
type expiredTokenWebAuthn struct{ identityStub }

func (expiredTokenWebAuthn) VerifyIdentity(_ context.Context, token string) (Identity, error) {
	token = strings.TrimSpace(token)
	// 已过期：验签过得去、只是 exp 到点 —— 对齐 accountWebAuthn 的实际返回形态。
	if strings.HasPrefix(token, "expired-") {
		return Identity{}, errors.Join(ErrWebTokenInvalid, ErrWebTokenExpired)
	}
	if token == "" {
		return Identity{}, ErrWebTokenInvalid
	}
	return Identity{Actor: "user-" + token, Kind: credentialWeb}, nil
}
func (expiredTokenWebAuthn) Enabled() bool { return true }

func newLockoutCollateralApp(t *testing.T) (*App, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	app := NewApp(&Config{
		AuthLockoutThreshold: 5, // 与生产默认一致
		AuthLockoutWindow:    15 * time.Minute,
		AuthLockoutCooldown:  15 * time.Minute,
	}, zap.NewNop())
	useTestWebAuthn(app, expiredTokenWebAuthn{})
	r := gin.New()
	app.RegisterRoutes(r)
	return app, r
}

// doGet 用给定 token 与来源 IP 打一个普通读端点。
func doGet(r *gin.Engine, token, ip string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/authz/delegations", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.RemoteAddr = ip + ":1234"
	r.ServeHTTP(w, req)
	return w
}

// daemon 接入面与 web 面必须各锁各的。
//
// 接入程序跑在用户自己的电脑上，浏览器也在同一台机器 —— 出口 IP 必然相同。共用一个锁定桶意味着
// 「机器 token 轮换失效」这件纯后台的事，能把用户的控制台一起锁死 15 分钟。
func TestDaemonAuthFailuresMustNotLockWebSurface(t *testing.T) {
	app, r := newLockoutCollateralApp(t)

	const ip, egress = "198.51.100.23", "203.0.113.10"
	app.containerState.Store(&containerRuntimeState{
		service: &containerService{provider: &relaytest.ContainerProvider{Egress: egress}},
	})
	connect := func(source, token string) int {
		req := httptest.NewRequest(http.MethodGet, "/v1/daemon/connect", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.RemoteAddr = source + ":5678"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	// daemon 拿着失效 token 反复重连（token 轮换后的常见形态），打满阈值。
	for range 8 {
		connect(ip, "stale-machine-token")
	}
	// 同一台电脑上的浏览器持有效票访问控制台 —— 不该受接入程序的问题牵连。
	if w := doGet(r, "valid-user", ip); w.Code == http.StatusLocked {
		t.Fatal("接入程序的 token 失效把用户的网页一起锁死：daemon 与 web 共用同一个 IP 锁定桶")
	}
	for range 6 {
		if status := connect(egress, "stale-machine-token"); status != http.StatusUnauthorized {
			t.Fatalf("bad NAT daemon token got %d, want 401", status)
		}
	}
	good, err := app.authn.(*memAuthn).IssueOwnedChecked("m-nat", "userA", MachineScope{})
	if err != nil {
		t.Fatal(err)
	}
	if status := connect(egress, good.Token); status != http.StatusBadRequest {
		t.Fatalf("valid NAT token did not reach WebSocket upgrade: HTTP %d", status)
	}
	if status := connect(ip, good.Token); status != http.StatusLocked {
		t.Fatalf("ordinary IP lost its daemon lockout: HTTP %d", status)
	}
}
