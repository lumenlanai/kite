package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

// account「敏感操作短信码」客户端：relay 无 SMS 客户端、不持短信凭据（凭据最小化红线），
// 操作密码重置走 account——account 拥有阿里云 SMS 客户端 + 已备案签名 + 本人绑定手机。转发用户 account JWT。
//
// 契约（account 已实现，2026-07-03 对齐）：
//   POST /v1/auth/sensitive/send   {purpose}       → {"code":0,"data":{"expiresIn":300}} / 42201 无绑机 / 42901 频控 / HTTP400 未知 purpose
//   POST /v1/auth/sensitive/verify {purpose,code}  → {"code":0,"data":{"ok":true}} / 40101 错误·过期·已消费（单次）
// envelope = {code,data,msg}（成功 code:0）。

const opPasswordResetPurpose = "op_password_reset"

// account 敏感操作业务码（与 account 对齐）。
const (
	sensitiveCodeOK           = 0
	sensitiveCodeBadCode      = 40101 // 验证码错误 / 过期 / 已消费
	sensitiveCodeNoBoundPhone = 42201 // 账号未绑定手机
	sensitiveCodeRateLimited  = 42901 // 频控
)

var errAccountUnavailable = errors.New("kite: account 服务不可用")

type sensitiveEnvelope struct {
	Code int `json:"code"`
	Data struct {
		ExpiresIn int  `json:"expiresIn"`
		OK        bool `json:"ok"`
	} `json:"data"`
}

// callAccountSensitive 转发用户 bearer 打 account /v1/auth/<path> 并解 envelope。
// 返回 (envelope, transportErr)：transportErr 非 nil = 传输 / 解析层失败（account 不可达等）；envelope.Code 是业务码。
func (a *App) callAccountSensitive(ctx context.Context, bearer, path string, payload any) (*sensitiveEnvelope, error) {
	bearer = strings.TrimSpace(bearer)
	base := a.cfg.accountServiceURL()
	if bearer == "" || base == "" {
		return nil, errAccountUnavailable
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+"/v1/auth/"+path, bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.accountHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var env sensitiveEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		// 无法解析信封：HTTP 200 视作传输失败；非 200（如 HTTP400 未知 purpose）拿状态码兜底成业务码。
		if resp.StatusCode == http.StatusOK {
			return nil, err
		}
		return &sensitiveEnvelope{Code: resp.StatusCode}, nil
	}
	return &env, nil
}
