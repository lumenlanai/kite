package relay

import (
	"context"
	"errors"

	"github.com/lumenlanai/kite/ext"
)

// ErrWebAuthnDisabled 表示未配置 account JWKS（无法校验），仅 dev 逃生开关下才允许。
var ErrWebAuthnDisabled = errors.New("kite: web account JWT 校验未配置")

// ErrWebTokenInvalid / ErrWebTokenExpired 的值只在 ext 里建一次（团队插件也返回它们），这里是同一个值，
// errors.Is 与 == 的结果不变。含义见 ext。
var (
	ErrWebTokenInvalid = ext.ErrWebTokenInvalid
	ErrWebTokenExpired = ext.ErrWebTokenExpired
)

type Identity = ext.Principal

const (
	credentialWeb       = ext.CredentialWeb
	credentialDevice    = ext.CredentialDevice
	credentialDelegated = ext.CredentialDelegated
)

// disabledWebAuthn 是 dev 逃生实现：不校验，Enabled()=false，调用方退回 header/默认 actor。
type disabledWebAuthn struct{}

func (disabledWebAuthn) VerifyIdentity(context.Context, string) (Identity, error) {
	return Identity{}, ErrWebAuthnDisabled
}
func (disabledWebAuthn) Enabled() bool        { return false }
func (disabledWebAuthn) MountAuth(ext.Router) {}
func (disabledWebAuthn) Caps() ext.IdentityCaps {
	return ext.IdentityCaps{MultiUser: true, StepUp: true}
}
