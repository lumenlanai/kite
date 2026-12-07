package wire

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// DSH（DeepSeek Harness）首发契约：只有常量、编号规则与纯函数，不改变任何运行时路由。
// 能力位的声明、承载分流、截止裁决都在后续的包里做；这里只让两端对词表有同一个真相源。

// CapAgentDSHACP 表示 daemon 能以 ACP 承载 DSH。这里只定常量：daemon 的 hello.Caps 不得声明它，
// 直到承载 ACP 的后端合入。没声明它的机器，relay 对 DSH 一律维持旧路径（SessionStart.Transport 为空）。
const CapAgentDSHACP = "agent.dsh.acp.v1"

// DSH 送达的原因码（TermDelivered.Reason）。
const (
	// WaitTurn 是等待码：DSH 正在跑一轮，消息在 daemon 的 FIFO 里等，这一轮结束后发。
	// 与 WaitBusy（回显对不上、稍后重来）语义不同，不能复用。
	WaitTurn = "waiting_turn"

	// DeliverReasonUncertain 挂在 not_confirmed 上：可能已经写出，没能确认。不自动重发。
	DeliverReasonUncertain = "uncertain"
	// DeliverReasonRejected 挂在 failed 上：智能体对这次请求回了协议错误。
	DeliverReasonRejected = "rejected"
	// DeliverReasonNotSent 挂在 failed 上：能证明一个字节都没写出。
	DeliverReasonNotSent = "not_sent"
	// DeliverReasonInvalid 挂在 failed 上：同一个编号重发，但正文与账本里的不一致；账本原条目不动。
	DeliverReasonInvalid = "invalid"
)

// DeliverSourceAskReply 是用户对智能体提问的答复。它是一行送达记录，编号见 ReplyDeliveryID。
const DeliverSourceAskReply = "ask_reply"

const replyDeliveryPrefix = "reply:"

// ErrReplyDeliveryID 表示送达编号不是 reply:<waitId>:<n> 的合法形态。
var ErrReplyDeliveryID = errors.New("invalid reply delivery id")

// ReplyDeliveryID 构造答复的送达编号 reply:<waitId>:<n>。n 是第几次尝试，从 1 开始。
// waitId accepts opaque DSH identifiers and namespaced PTY q:<callId>; whitespace/control are forbidden.
func ReplyDeliveryID(waitID string, n int) (string, error) {
	if !validReplyWaitID(waitID) || n <= 0 {
		return "", ErrReplyDeliveryID
	}
	return replyDeliveryPrefix + waitID + ":" + strconv.Itoa(n), nil
}

// ReplyDeliveryPrefix 是某个提问所有答复尝试共有的编号前缀 reply:<waitId>:。
func ReplyDeliveryPrefix(waitID string) string { return replyDeliveryPrefix + waitID + ":" }

// ParseReplyDeliveryID 是 ReplyDeliveryID 的逆。缺段、多段、n 不是写成十进制的正整数
// （含 0、负数、前导零、正负号、溢出）、waitId 为空，都返回错误。relay 在受理 source=ask_reply 的送达时用它校验编号。
func ParseReplyDeliveryID(id string) (waitID string, n int, err error) {
	rest, ok := strings.CutPrefix(id, replyDeliveryPrefix)
	if !ok {
		return "", 0, ErrReplyDeliveryID
	}
	// The final colon separates the attempt from a possibly namespaced wait ID.
	at := strings.LastIndexByte(rest, ':')
	if at < 0 {
		return "", 0, ErrReplyDeliveryID
	}
	waitID, num := rest[:at], rest[at+1:]
	if !validReplyWaitID(waitID) {
		return "", 0, ErrReplyDeliveryID
	}
	n, convErr := strconv.Atoi(num)
	if convErr != nil {
		return "", 0, ErrReplyDeliveryID
	}
	// 只认标准写法：按解出的 (waitId, n) 重新构造一遍，必须与输入逐字相同。
	// 这一步同时挡掉 0、负数、前导零与正负号。
	if canonical, err := ReplyDeliveryID(waitID, n); err != nil || canonical != id {
		return "", 0, ErrReplyDeliveryID
	}
	return waitID, n, nil
}

func validReplyWaitID(waitID string) bool {
	if waitID == "" {
		return false
	}
	if strings.HasPrefix(waitID, "q:") {
		waitID = strings.TrimPrefix(waitID, "q:")
		if waitID == "" {
			return false
		}
	}
	for _, r := range waitID {
		if r == ':' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// 模型选项状态码（ModelsRead.Code 的取值，进 refresh_model_options / list_action_options 的状态）。
const (
	// DSHKeyMissing：本机没有 DeepSeek 密钥，列不出也选不了模型。
	DSHKeyMissing                 = "dsh_key_missing"
	ModelsCatalogStale            = "catalog_stale"
	ModelsACPNoModelOption        = "acp_no_model_option"
	ModelsProbeSessionUnavailable = "probe_session_unavailable"
	// DSHUpdateRequired：只有 ACP 才有的功能（成员派活、选择模型与深度）落到了没声明 CapAgentDSHACP 的机器上。
	// 普通新建在旧机器上仍走旧路径，不出这个码。
	DSHUpdateRequired = "dsh_update_required"
)

// DeadlineFrom 把 TermDeliver.DeadlineInMs 换算成 daemon 本地的截止时刻：
//
//   - inMs 为 nil：旧 relay，无截止。has=false。
//   - inMs ≤ 0：已到期。has=true、expired=true；daemon 不入 FIFO、不写账本，回 failed(timeout)。
//   - inMs > 0：剩余毫秒数。deadline = receivedAt + inMs，has=true，expired=false。
//
// 不减任何容差：网络传输只会让 daemon 的截止略晚于 relay 的，这一段由 relay 的回执宽限兜住。
// 截止只用收到时刻与剩余量相加，不比较两台机器的墙钟，所以时钟偏差不影响结果。
func DeadlineFrom(receivedAt time.Time, inMs *int64) (deadline time.Time, has bool, expired bool) {
	if inMs == nil {
		return time.Time{}, false, false
	}
	if *inMs <= 0 {
		return receivedAt, true, true
	}
	ms := *inMs
	const maxMs = math.MaxInt64 / int64(time.Millisecond)
	if ms > maxMs {
		ms = maxMs
	}
	return receivedAt.Add(time.Duration(ms) * time.Millisecond), true, false
}
