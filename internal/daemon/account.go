package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext/daemonext"
)

// 账号服务的设备授权客户端，负责发起授权、轮询结果和续期。
//
// daemon 首启无 per-machine token 时走「生态设备授权」：
//  1. POST /v1/auth/device/code {clientId, scopes} → {deviceCode, userCode, verificationUri(Complete), interval}
//  2. 能弹浏览器 → 开 verificationUriComplete；否则打印 userCode + verificationUri（无头机）
//  3. 按 interval 轮询 POST /v1/auth/device/token {deviceCode, clientId}
//     - 400 {error:"authorization_pending"} → 继续轮询
//     - 成功 → {accessToken, refreshToken}（account JWT）
//
// 服务端**未实现 slow_down**，客户端按 interval 轮询即可（见 device_code.go 注释）。

var (
	// errAuthPending：用户尚未在网页确认，继续轮询。
	errAuthPending = errors.New("authorization_pending")
	// errDeviceExpired：device_code 过期 / 被消费，需重新起 device flow。
	errDeviceExpired = errors.New("device_code expired")
	// errDeviceDenied：用户明确拒绝了这次设备授权（account 回 access_denied）。如实回报，不重试、不冒充过期。
	errDeviceDenied = daemonext.ErrDeviceDenied
)

// AccountClient 是 account 服务的 device-flow HTTP 客户端。
type AccountClient struct {
	baseURL  string
	clientID string
	product  string
	http     *http.Client
}

// NewAccountClient 构建 device-flow 客户端。baseURL = account 服务 base（KITE_DAEMON_ACCOUNT_BASE_URL）。
func NewAccountClient(baseURL, clientID, product string) *AccountClient {
	return &AccountClient{
		baseURL:  strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		clientID: clientID,
		product:  product,
		http:     &http.Client{Timeout: 15 * time.Second, CheckRedirect: sameHostRedirects(baseURL)},
	}
}

// sameHostRedirects 只跟随同一主机内的跳转：账号服务的响应（含重定向）不能把请求——连同请求体里的刷新凭证和设备码——
// 带到别的域去。
func sameHostRedirects(baseURL string) func(*http.Request, []*http.Request) error {
	base, _ := url.Parse(strings.TrimSpace(baseURL))
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("跳转次数太多")
		}
		if base == nil || !strings.EqualFold(req.URL.Host, base.Host) || req.URL.Scheme != base.Scheme {
			return fmt.Errorf("账号服务要求跳转到别的地址，已拒绝")
		}
		return nil
	}
}

type DeviceCodeStart = daemonext.DeviceCodeStart

type TokenPair = daemonext.TokenPair

type DeviceStartMeta = daemonext.DeviceStartMeta

// StartDeviceCode 起一个 device_code。
func (c *AccountClient) StartDeviceCode(ctx context.Context, scopes []string, meta DeviceStartMeta) (*DeviceCodeStart, error) {
	body := struct {
		ClientID string   `json:"clientId"`
		Scopes   []string `json:"scopes"`
		DeviceStartMeta
	}{
		ClientID:        c.clientID,
		Scopes:          scopes,
		DeviceStartMeta: meta,
	}
	var out DeviceCodeStart
	if err := c.postJSON(ctx, "/v1/auth/device/code", body, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// PollDeviceToken 轮询一次拿 token。pending → errAuthPending；过期 → errDeviceExpired。
func (c *AccountClient) PollDeviceToken(ctx context.Context, deviceCode string) (*TokenPair, error) {
	body := map[string]any{"deviceCode": deviceCode, "clientId": c.clientID}
	raw, status, err := c.postRaw(ctx, "/v1/auth/device/token", body)
	if err != nil {
		return nil, err
	}
	if status == http.StatusBadRequest {
		// 失败响应不走 envelope，直 {error:"..."}（见 device_code.go 约束）。
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		switch e.Error {
		case "authorization_pending":
			return nil, errAuthPending
		case "expired_token", "invalid_request":
			return nil, errDeviceExpired
		case "access_denied":
			// 拒绝是明确的终态。直接返回拒绝结果并停止轮询。
			return nil, errDeviceDenied
		default:
			return nil, fmt.Errorf("设备授权轮询失败（账号服务返回 %d）", status)
		}
	}
	pair, err := decodeTokenPair(raw, status)
	if err != nil {
		return nil, err
	}
	return pair, nil
}

// WaitDeviceAuthorized 按 interval 持续轮询直到授权 / 超时。
func (c *AccountClient) WaitDeviceAuthorized(ctx context.Context, deviceCode string, interval, deadline time.Duration) (*TokenPair, error) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	start := time.Now()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
		pair, err := c.PollDeviceToken(ctx, deviceCode)
		switch {
		case err == nil:
			return pair, nil
		case errors.Is(err, errAuthPending):
			// 继续等。
		default:
			return nil, err
		}
		if deadline > 0 && time.Since(start) > deadline {
			return nil, errDeviceExpired
		}
	}
}

// Refresh 用 refresh token 旋转出新 token。
func (c *AccountClient) Refresh(ctx context.Context, refreshToken string) (*TokenPair, error) {
	body := map[string]any{"refreshToken": refreshToken, "clientId": c.clientID}
	var out TokenPair
	if err := c.postJSON(ctx, "/v1/auth/token/refresh", body, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- HTTP helpers ----

func (c *AccountClient) postRaw(ctx context.Context, path string, body any) ([]byte, int, error) {
	if c.baseURL == "" {
		return nil, 0, errors.New("account base URL 未配置（KITE_DAEMON_ACCOUNT_BASE_URL）")
	}
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(buf))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.product != "" {
		req.Header.Set("X-Lumenlan-Product", c.product)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return raw, resp.StatusCode, nil
}

// postJSON POST + 解析 envelope（{code,msg,data}）或裸 JSON。failOnHTTPErr=true 时非 2xx 直接报错。
func (c *AccountClient) postJSON(ctx context.Context, path string, body, out any, failOnHTTPErr bool) error {
	raw, status, err := c.postRaw(ctx, path, body)
	if err != nil {
		return err
	}
	if failOnHTTPErr && (status < 200 || status >= 300) {
		return &accountStatusError{Path: path, Status: status}
	}
	return decodeEnvelope(raw, out)
}

// accountStatusError 是账号服务返回的非 2xx。错误和日志里只留状态码，不保留响应全文：响应来自网络对端，
// 异常时可能回显我们发出的凭据，也可能夹带任意文字。单独成类型是为了让调用方分得清
// 「凭据被拒绝」（4xx，重试没有用，得重新登录）与「账号服务暂时不可用」（5xx / 网络，稍后再试）。
type accountStatusError struct {
	Path   string
	Status int
}

func (e *accountStatusError) Error() string {
	return fmt.Sprintf("账号服务（%s）返回了 %d", e.Path, e.Status)
}

// credentialRejected 报告这次失败是不是账号服务明确拒绝了出示的凭据（400 / 401 / 403）。
func (e *accountStatusError) credentialRejected() bool {
	return e.Status == http.StatusBadRequest || e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden
}

// decodeTokenPair 解析 device/token 成功响应（走 envelope）。
func decodeTokenPair(raw []byte, status int) (*TokenPair, error) {
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("设备授权换取凭证失败（账号服务返回 %d）", status)
	}
	var pair TokenPair
	if err := decodeEnvelope(raw, &pair); err != nil {
		return nil, err
	}
	if pair.AccessToken == "" {
		return nil, errors.New("账号服务的授权结果里没有访问凭证")
	}
	return &pair, nil
}

// decodeEnvelope 解析账号服务响应。有 code 和 data 时按信封格式解码，非零 code 表示失败。否则直接解码到 out。
func decodeEnvelope(raw []byte, out any) error {
	// 解析失败只说本地文案，不把解码器的原话（可能带着响应里的片段）或响应原文带进错误。
	errBadResponse := errors.New("账号服务的响应格式不对")
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return errBadResponse
	}
	if _, hasData := probe["data"]; hasData {
		var env struct {
			Code int             `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return errBadResponse
		}
		if env.Code != 0 {
			return fmt.Errorf("账号服务拒绝了这次请求（code=%d）", env.Code)
		}
		if err := json.Unmarshal(env.Data, out); err != nil {
			return errBadResponse
		}
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errBadResponse
	}
	return nil
}
