package relay

import (
	"errors"

	"github.com/lumenlanai/kite/ext"
)

const stepUpTicketHeader = "X-Lumenlan-Stepup" // 受理头（沿 account 消费样板 DELETE /v1/me/devices 惯例）

// step-up 票据校验失败分类。客户端信封统一回 op_password_required（不破坏旧客户端）；分类仅用于审计标注 +
// 单测断言，便于运营辨别「无凭据 vs 跨用途 vs 越权 vs 重放」。
var (
	// ErrStepUpAudience：aud 不含 stepup（防把 access / 委托 token 当票据用）。
	ErrStepUpAudience = ext.ErrStepUpAudience
	// ErrStepUpAMR：amr 不含受理因子（biometric | sms）。
	ErrStepUpAMR = ext.ErrStepUpAMR
	// ErrStepUpSubjectMismatch：sub != 当前操作用户（越权：B 用户票据打 A 资源的门）。
	ErrStepUpSubjectMismatch = ext.ErrStepUpSubjectMismatch
	// ErrStepUpReplay：jti 已在 TTL 内被消费过（重放 / 复用票）。
	ErrStepUpReplay = ext.ErrStepUpReplay
)

// StepUpTicket 是经完整校验后的票据主体（供审计标注）。
type StepUpTicket = ext.StepUpTicket

// stepUpReason 把校验失败分类为审计原因串（供 Detail 标注 + 单测断言）。
func stepUpReason(err error) string {
	switch {
	case errors.Is(err, ErrStepUpAudience):
		return "audience"
	case errors.Is(err, ErrStepUpAMR):
		return "amr"
	case errors.Is(err, ErrStepUpSubjectMismatch):
		return "subject_mismatch"
	case errors.Is(err, ErrStepUpReplay):
		return "replay"
	default:
		return "invalid"
	}
}
