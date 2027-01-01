package ext

import (
	"context"
	"errors"

	"github.com/gin-gonic/gin"
)

// 逐笔本人确认：应用里的账号本人对「这一张卡、这个动作、这份内容」签名换来一张短票，服务端核对后才办。
// 核心只认接口；没装验票实现时，需要确认的动作一律回 confirm_required。

// ConfirmHeader 是 HTTP 请求带确认票的头。
const ConfirmHeader = "X-Lumenlan-Confirm"

// 确认动作名。
const (
	ConfirmCardAnswer   = "card.answer"
	ConfirmMenuAnswer   = "menu.answer"
	ConfirmAgentKeyStop = "agent_key.stop"
)

// ConfirmOp 是服务端自己算出的「这一次要办什么」：票里写的必须与它逐项相等。
// Digest：HTTP 动作取请求体原始字节的 SHA-256；命令作答取会话、菜单、选项的摘要。
type ConfirmOp struct {
	Action   string
	Resource string
	Digest   [32]byte
}

// ConfirmTicket 是核对通过的票。
type ConfirmTicket struct {
	// JTI 是票号：凭票执行的 HTTP 动作用它保证一张票只执行一次。
	JTI   string
	KeyID string
}

var (
	// ErrConfirmInvalid：票的任何一项不符。
	ErrConfirmInvalid = errors.New("confirm_invalid")
	// ErrConfirmUnavailable：此刻核对不了（公钥集取不到等），不放行。
	ErrConfirmUnavailable = errors.New("confirm_unavailable")
	// ErrConfirmUsed：这张票已经执行过一次。
	ErrConfirmUsed = errors.New("confirm_used")
)

// DeviceConfirmVerifier 由团队版 / 云版插件实现。验票只核对，不核销。
type DeviceConfirmVerifier interface {
	// DeviceConfirmReady：开关已开且核对得了票。为 false 时不公告能力，需要确认的 HTTP 动作回 feature_unavailable。
	DeviceConfirmReady() bool
	// VerifyConfirm 核对 token 是发给 actor、绑定 op 的有效确认票。
	VerifyConfirm(ctx context.Context, token, actor string, op ConfirmOp) (ConfirmTicket, error)
}

// 来访的本人是怎么认出来的。
const (
	OwnerViaWeb = "web"
	OwnerViaApp = "app"
)

// OwnerProof 是「这次请求确实是账号本人」的结论。
type OwnerProof struct {
	Via string
	// KeyID 只在凭确认票时有。
	KeyID string
	// Consume 把确认票记为已用。只读核对全部通过之后、执行之前调用一次；返回错误就不得执行：
	// ErrConfirmUsed → 409 confirm_used，其余 → 503。没凭票时（网页本人、只需写权限的动作）恒返回 nil。
	Consume func(context.Context) error
}

const ctxKeyOwnerProof = "kite.ownerProof"

// SetOwnerProof 由核心在分派给插件之前写入。
func SetOwnerProof(c *gin.Context, p OwnerProof) { c.Set(ctxKeyOwnerProof, p) }

// OwnerProofOf 取本请求的本人结论。
func OwnerProofOf(c *gin.Context) (OwnerProof, bool) {
	v, ok := c.Get(ctxKeyOwnerProof)
	if !ok {
		return OwnerProof{}, false
	}
	p, ok := v.(OwnerProof)
	return p, ok
}

// AppCardRule 是应用里的本人能对一张插件卡做什么。
type AppCardRule string

const (
	AppCardDeny AppCardRule = "deny"
	// AppCardWrite：只要待决写权限。
	AppCardWrite AppCardRule = "write"
	// AppCardConfirm：还要逐笔本人确认。
	AppCardConfirm AppCardRule = "confirm"
)

// AppCardRuler 由带插件卡的插件可选实现；没实现时插件卡只给网页本人。
// answer 是 /decisions/:id/answer 里的答复原文；空串只表示 /decisions/:id/dismiss。
// 服务器访问卡（sa_）由核心直接拒，不会问到这里。
type AppCardRuler interface {
	AppCardRule(id, answer string) AppCardRule
}

// ReleaseCards 由带发布卡（rlc_ rlr_）的插件可选实现，实现在 RelayDecisions 返回的值上；
// 没实现时发布卡在应用里办不了。
type ReleaseCards interface {
	// ReleaseCard 按卡号读；不是这个账号的或没有这张卡回 false，读不到回错误。
	ReleaseCard(ctx context.Context, owner, id string) (DecisionProjection, bool, error)
	// ReleaseCardPreview 回待办卡此刻内容的摘要；已经办过或内容认不全回 false。
	ReleaseCardPreview(ctx context.Context, owner, id string) (string, bool)
	// AnswerReleaseCard 是应用里本人的同意。核心已过演示账号、逐类开关与验票，请求体原样可读
	// （{answer, previewHash}）。实现方用 OwnerProofOf 取结论：核对摘要与其余只读条件后、执行之前
	// 调一次 Consume。
	AnswerReleaseCard(c *gin.Context, owner, id string)
}

// PermissionSwitchCardKey 放在 SwitchPermission 的 context 里：这次换档是哪张卡提的。
type PermissionSwitchCardKey struct{}

// CardPermissionSwitch 的状态。
const (
	CardSwitchAccepted = "accepted"
	CardSwitchApplied  = "applied"
	CardSwitchFailed   = "failed"
	// CardSwitchUnconfirmed：电脑断线等原因，没能确认换没换成。
	CardSwitchUnconfirmed = "unconfirmed"
)

// CardSwitch 是某张卡提的那次换档此刻的状态。
type CardSwitch struct {
	State string
	// Reason 只在 failed 时有。
	Reason string
}
