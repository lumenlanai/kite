package daemonext

import (
	"context"
	"time"
)

// AccountClient runs the account service's device authorization flow.
type AccountClient interface {
	StartDeviceCode(ctx context.Context, scopes []string, meta DeviceStartMeta) (*DeviceCodeStart, error)
	WaitDeviceAuthorized(ctx context.Context, deviceCode string, interval, deadline time.Duration) (*TokenPair, error)
	Refresh(ctx context.Context, refreshToken string) (*TokenPair, error)
}

// DeviceCodeStart 是 device/code 返回。
type DeviceCodeStart struct {
	DeviceCode              string `json:"deviceCode"`
	UserCode                string `json:"userCode"`
	VerificationURI         string `json:"verificationUri"`
	VerificationURIComplete string `json:"verificationUriComplete"`
	ExpiresIn               int    `json:"expiresIn"`
	Interval                int    `json:"interval"`
}

// DeviceStartMeta 是 device code 发起方的短时机器元数据，供 account 批准页展示目标机器，并在
// 标记 approved 前调用 Kite 入册预检。字段不含凭证；fingerprint 是 daemon 已有的不可逆稳定摘要。
// 新字段对旧 account 向后兼容：Go JSON binder 会忽略它尚未认识的字段。
type DeviceStartMeta struct {
	MachineID   string `json:"machineId,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Hostname    string `json:"hostname,omitempty"`
	OS          string `json:"os,omitempty"`
	Platform    string `json:"platform,omitempty"`
}

// TokenPair 是 device/token / token/refresh 返回的 account 凭证对。
type TokenPair struct {
	AccessToken      string `json:"accessToken"`
	ExpiresIn        int    `json:"expiresIn"`
	RefreshToken     string `json:"refreshToken,omitempty"`
	RefreshExpiresIn int    `json:"refreshExpiresIn,omitempty"`
}
