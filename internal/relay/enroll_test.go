package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// stubWebAuthn 是测试用 account JWT 校验器：把 token 当作 actor 直接返回（非空即通过）。
type stubWebAuthn struct{ identityStub }

// VerifyIdentity：桩 token 一律视作用户本人的网页登录（Delegated=false、aud=kiteapp），
// 配合 App 上的 WebClientAudiences=kiteapp（useTestWebAuthn）过「只认本人网页登录」的门。
func (s stubWebAuthn) VerifyIdentity(_ context.Context, token string) (Identity, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return Identity{}, ErrWebTokenInvalid
	}
	return Identity{Actor: "user-" + token, Kind: credentialWeb}, nil
}
func (stubWebAuthn) Enabled() bool { return true }

func newEnrollApp() (*App, *gin.Engine) {
	app := NewApp(&Config{InstallBaseURL: "https://kite.example.com"}, zap.NewNop())
	app.updateRunRepo = newMemoryMachineUpdateRunRepo()
	useTestWebAuthn(app, stubWebAuthn{})
	r := gin.New()
	app.RegisterRoutes(r)
	return app, r
}

// enrollMachine 入册一台机器并返回其 per-machine token（测试用）。
func enrollMachine(t *testing.T, r *gin.Engine, user, machineID string) string {
	t.Helper()
	return relaytestHTTP(r, user).SeedMachine(t, machineID)
}

// daemon connect 401 body 带 reason：被永久移除机器的 token 重连 → 401 +
// reason=removed（daemon 据此停服不复活）；仅吊销（轮换）机器的 token 重连 → reason=rotate（daemon 重 enroll）。
func TestDaemonConnect401Reason(t *testing.T) {
	app, r := newEnrollApp()

	removedTok := enrollMachine(t, r, "alice", "PC-RMD")
	rotatedTok := enrollMachine(t, r, "alice", "PC-ROT2")
	app.authn.Remove("PC-RMD")  // 永久移除
	app.authn.Revoke("PC-ROT2") // 仅吊销（轮换）

	reasonFor := func(tok string) string {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/daemon/connect", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("失效 token 接入应 401，got %d", w.Code)
		}
		var rej struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &rej); err != nil {
			t.Fatalf("decode 401 body: %v（body=%s）", err, w.Body.String())
		}
		return rej.Reason
	}

	if got := reasonFor(removedTok); got != wire.ReasonRemoved {
		t.Errorf("被永久移除机器的 token 401 reason 应为 %q，got %q", wire.ReasonRemoved, got)
	}
	if got := reasonFor(rotatedTok); got != wire.ReasonRotate {
		t.Errorf("仅吊销（轮换）机器的 token 401 reason 应为 %q，got %q", wire.ReasonRotate, got)
	}
}

func cleanupServerSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	relaytestCleanupSQL(t, db, query, args...)
}

// serveServerJSON keeps each row focused on its request and observable result.
func serveServerJSON(t *testing.T, handler http.Handler, actor, source, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return relaytestServerJSON(t, handler, actor, source, method, path, body)
}

// MySQL is mandatory for the one-time claim and failed-binding transaction.
func TestEnrollCodeSingleUse(t *testing.T) {
	ctx := context.Background()
	pg, err := OpenMySQL(ctx, mysqlDSN(t), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	owner := fmt.Sprintf("code-test-%d", time.Now().UnixNano())
	defer cleanupServerSQL(t, pg.db, `DELETE FROM server_codes WHERE owner=?`, owner)
	store := &serverCodeStore{db: pg.db}
	gate := &codeGate{store: store}
	issue := func(id string) issuedServerCode {
		t.Helper()
		code, err := store.Issue(ctx, id, owner, "pc:"+owner, "enroll")
		if err != nil {
			t.Fatal(err)
		}
		return code
	}
	accepted := func(_ *sql.Tx, code claimedServerCode) (bool, error) {
		return code.Owner == owner && code.TargetID == "pc:"+owner, nil
	}
	code := issue("code_" + owner)
	if _, err := gate.Claim(ctx, "192.0.2.7", code.Code, "enroll", accepted); err != nil {
		t.Fatal(err)
	}
	if _, err := gate.Claim(ctx, "192.0.2.7", code.Code, "enroll", accepted); err == nil {
		t.Fatal("used code was accepted")
	}
	bound := issue("bad_" + owner)
	denied := func(*sql.Tx, claimedServerCode) (bool, error) { return false, nil }
	for i := 0; i < 5; i++ {
		if _, err := gate.Claim(ctx, "192.0.2.8", bound.Code, "enroll", denied); err == nil {
			t.Fatalf("binding attempt %d accepted", i+1)
		}
	}
	if _, err := gate.Claim(ctx, "192.0.2.8", bound.Code, "enroll", accepted); err == nil {
		t.Fatal("five failed bindings did not invalidate code")
	}
	now := time.Now()
	gate.limiter.now = func() time.Time { return now }
	for i := 0; i < 10; i++ {
		if _, err := gate.Claim(ctx, "192.0.2.9", fmt.Sprintf("wrong-%d", i), "enroll", accepted); err == nil || errors.Is(err, ext.ErrDeviceCodeRateLimited) {
			t.Fatalf("invalid attempt %d: %v", i+1, err)
		}
	}
	if _, err := gate.Claim(ctx, "192.0.2.9", "wrong-11", "checkin", accepted); !errors.Is(err, ext.ErrDeviceCodeRateLimited) {
		t.Fatalf("eleventh attempt: %v", err)
	}
	if err := gate.Fetch(ctx, "192.0.2.9", "wrong-12"); !errors.Is(err, ext.ErrDeviceCodeRateLimited) {
		t.Fatalf("blocked script fetch: %v", err)
	}
	// Exercise the HTTP handler while the actual code gate is still blocked.
	app := newTestApp()
	app.installCodes = gate
	now = now.Add(3*time.Minute + 200*time.Millisecond)
	router := gin.New()
	router.POST("/v1/machines/enroll-code", app.postEnrollCode)
	req := httptest.NewRequest(http.MethodPost, "/v1/machines/enroll-code", nil)
	req.RemoteAddr = "192.0.2.9:9000"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "420" {
		t.Fatalf("blocked HTTP enrollment: status=%d retry=%q", w.Code, w.Header().Get("Retry-After"))
	}
	t.Log("MySQL: single use, bound failures and source rate limit passed")
}
