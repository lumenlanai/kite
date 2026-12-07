package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"
)

// account /v1/me 客户端：承接分享靠被邀请者首登当下 /v1/me 返回的
// **phone** 匹配 pending grant（承接键 = phone，非预存 user_id——BindPhoneDirectly 账号合并会致
// phone↔user_id 漂移）。**唯一硬契约依赖 = /v1/me 持续返回 phone**（单点，account 若移除该字段则整条
// 承接机制失效，因此两侧必须同时更新这一契约）。

// accountProfile 是 /v1/me 解析后的最小信号（user_id + phone）。
type accountProfile struct {
	UserID string
	Phone  string
}

// accountProfileResp 对齐 account `GET /v1/me`→GetProfile 真实信封：`{"code":0,"data":{id,phone,...}}`
// （account accountapp/user.go GetProfile 返回本人 Phone，WS0 实测确凿）。任一字段缺失 → 解析失败回 nil。
type accountProfileResp struct {
	Code int `json:"code"`
	Data struct {
		ID    string `json:"id"`
		Phone string `json:"phone"`
	} `json:"data"`
}

func (cfg *Config) accountServiceURL() string {
	if cfg.identityConfig == nil {
		return ""
	}
	return cfg.identityConfig.AccountServiceURL()
}

// fetchAccountIdentity 拉本人 /v1/me，返回 id 与规范化后的 phone（phone 可为空）。
// 任何一步没能确认账号（未配置 / 不可达 / 非 200 / 解析失败 / code!=0）都返回 errAccountUnavailable（account_sensitive.go 已定义），调用方据此区分「连不上」与「没绑手机」。
func (a *App) fetchAccountIdentity(ctx context.Context, bearer string) (accountProfile, error) {
	bearer = strings.TrimSpace(bearer)
	base := a.cfg.accountServiceURL()
	if bearer == "" || base == "" {
		return accountProfile{}, errAccountUnavailable
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/v1/me", nil)
	if err != nil {
		return accountProfile{}, errAccountUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := a.accountHTTP.Do(req)
	if err != nil {
		a.log.Debug("account /v1/me 不可达", zap.Error(err))
		return accountProfile{}, errAccountUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		a.log.Debug("account /v1/me 非 200", zap.Int("status", resp.StatusCode))
		return accountProfile{}, errAccountUnavailable
	}
	var body accountProfileResp
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		a.log.Debug("account /v1/me 解析失败", zap.Error(err))
		return accountProfile{}, errAccountUnavailable
	}
	if body.Code != 0 {
		a.log.Debug("account /v1/me code!=0", zap.Int("code", body.Code))
		return accountProfile{}, errAccountUnavailable
	}
	return accountProfile{UserID: strings.TrimSpace(body.Data.ID), Phone: normalizePhone(body.Data.Phone)}, nil
}

// fetchAccountProfile best-effort 拉本人 /v1/me（承接时解 phone）。出错或没有 phone → nil（分享路径行为不变）。
func (a *App) fetchAccountProfile(ctx context.Context, bearer string) *accountProfile {
	prof, err := a.fetchAccountIdentity(ctx, bearer)
	if err != nil || prof.Phone == "" {
		return nil
	}
	return &prof
}
