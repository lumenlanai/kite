package wire

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/agenttext"
)

// ── 智能体申请打开调试页，附路径并接收回执 ──
//
// agent 把服务跑起来之后，想让用户看一眼——但它**只能申请，不能自开**。
//
// 理由不是防它作恶，是这条能力的性质：开一条调试隧道等于把这台机器上的一个端口摆到公网上，
// 该由人来决定。所以 agent 调这个工具时，relay 只做一件事——告诉用户「有个调试页想给你看」，
// 开不开、什么时候开，由用户在控制台点。
//
// 这条路是**一问一答**：daemon 带 reqId 上行，relay 处理完回一帧 result 说清
// 「用户眼前已经弹出来了 / 存进通知中心了但人不在线 / 没送出去以及为什么」。
// 此前是单向 emit，工具永远回「已经告诉用户了」，而 relay 有五处静默 return——
// 2026-09-08 用户在生产上就撞在这句假话上。
const (
	// TypeDebugTunnelRequest —— daemon（代 agent）→ relay：请用户看一眼这个端口。
	TypeDebugTunnelRequest Type = "debug.tunnel.request"
	// TypeDebugTunnelRequestResult —— relay → daemon：这次申请的下落（按 reqId 关联）。
	TypeDebugTunnelRequestResult Type = "debug.tunnel.request.result"
)

// DebugTunnelRequest 是一次申请。
type DebugTunnelRequest struct {
	Shots *ReviewShotsSpec `json:"shots,omitempty"`
	// ReqID 由 daemon 生成，relay 原样带回 result 帧；审计 detail 也记它，便于逐条追踪。
	ReqID string `json:"reqId,omitempty"`
	// SessionID 是提出申请的那个会话——通知里要说清是谁想让你看。
	// 可以为空（本机直接跑的 CLI、一次性调用）：relay 回落到机器 owner，不再静默丢。
	SessionID string `json:"sessionId,omitempty"`
	Port      int    `json:"port"`
	// Path 是打开之后直接落到的站内路径（如 /product/hevesy/spec/v0.1.18/main.html）。
	// 空 = 根路径。形态由 SafeDebugPath 约束，relay 侧为权威。
	Path string `json:"path,omitempty"`
	// Title 是 agent 给这个调试页起的名（如「NMIS 规格预览」），列表里当名称用；空则由 relay
	// 回落到会话标题 / 工作区名。
	Title string `json:"title,omitempty"`
	// Note 是 agent 自己写的一句话（「结算页改完了，看一眼优惠券那块」）。
	// 它会原样出现在通知里，所以长度有上限、控制字符要清掉——这是 agent 写的文本，不是产品文案。
	Note string `json:"note,omitempty"`
	// ReviewFocus 是结构化的评审重点：要用户重点看什么、每条落在哪一页。
	// 没有就是 nil——界面上两处（待决卡、调试面板）都不出现，不画空段。形态由 CleanReviewFocus 约束，relay 侧为权威。
	ReviewFocus *ReviewFocus `json:"reviewFocus,omitempty"`
}

// ReviewFocusItem 是评审重点里的一条：要看什么，以及可选的落点（站内路径）。
type ReviewFocusItem struct {
	Text string `json:"text"`
	Path string `json:"path,omitempty"`
}

// ReviewFocus 是一组评审重点。没有标题字段：重点段的小标题由界面固定给出，
// 智能体填的页面名只会和卡片标题重复。
type ReviewFocus struct {
	Items []ReviewFocusItem `json:"items"`
}

// 评审重点的上限。逐条一句话，不是把整份评审文档塞进卡里。
const (
	ReviewFocusMaxItems = 8
	ReviewFocusMaxText  = 240
)

// CleanReviewFocus 把智能体给的评审重点收成可落库的形态：每条文字去控制字符、超长拒绝，
// 空文字的条目丢掉，路径过 SafeDebugPath。全部为空返回 (nil, "")。
// 不合规返回 ok=false 与人话原因（daemon 工具面原样给智能体看，不替它「修」成别的意思）：
// 条数超限、某条文字超长或路径不合规都拒绝，而不是悄悄少显示几条。
func CleanReviewFocus(f *ReviewFocus) (clean *ReviewFocus, reason string, ok bool) {
	if f == nil {
		return nil, "", true
	}
	if len(f.Items) > ReviewFocusMaxItems {
		return nil, fmt.Sprintf("评审重点最多 %d 条，现在有 %d 条：合并或删掉次要的", ReviewFocusMaxItems, len(f.Items)), false
	}
	out := &ReviewFocus{}
	for i, it := range f.Items {
		text := CleanDebugText(it.Text, len(it.Text))
		if len(text) > ReviewFocusMaxText {
			return nil, fmt.Sprintf("评审重点第 %d 条文字最多 %d 字节，现在有 %d 字节：缩短后再试", i+1, ReviewFocusMaxText, len(text)), false
		}
		if text == "" {
			continue
		}
		path, pok := SafeDebugPath(it.Path)
		if !pok {
			return nil, fmt.Sprintf("评审重点第 %d 条的路径不对：只接受站内路径，以 / 开头，不能带主机名、不能有 // 或 ..", i+1), false
		}
		out.Items = append(out.Items, ReviewFocusItem{Text: text, Path: path})
	}
	if len(out.Items) == 0 {
		return nil, "", true
	}
	return out, "", true
}

// DebugTunnelRequestMaxNote 是那句话的字节上限。
const DebugTunnelRequestMaxNote = 200

// DebugTunnelRequestMaxTitle 是名称的字节上限。
const DebugTunnelRequestMaxTitle = 80

// DebugTunnelPathMaxBytes 是路径的字节上限。
const DebugTunnelPathMaxBytes = 512

// 申请的下落（DebugTunnelRequestResult.Status）。
const (
	// DebugAskDelivered —— 用户在线的网页已经回执「收到」：提示卡已经在他眼前。
	DebugAskDelivered = "delivered"
	// DebugAskStored —— 已经存进通知中心，但没有在线网页回执（人不在线，或网页没来得及回）。
	DebugAskStored = "stored"
	// DebugAskRejected —— 没送出去；Code 说清为什么。
	DebugAskRejected = "rejected"
	// DebugAskMerged —— 同一台机器同一端口已经有一条了：没有新开、也没有再打扰用户，
	// 而是把名称 / 页面更新到那一条上；MergedInto 说是哪一种，已开着的那条还会顺延有效期。
	DebugAskMerged = "merged"
)

// 合并到了哪一种（DebugTunnelRequestResult.MergedInto）。
const (
	// DebugAskMergedTunnel —— 那个端口已经开着调试页：就地更新并续期，用户列表里还是那一条。
	DebugAskMergedTunnel = "tunnel"
	// DebugAskMergedAsk —— 那个端口还有一条用户没处理的请求：就地更新那一条，不再新插一条。
	DebugAskMergedAsk = "ask"
)

// 申请被拒的原因码（DebugTunnelRequestResult.Code）。文案在 daemon 工具面出，relay 只回码。
const (
	DebugAskCodeSessionMismatch = "session_mismatch" // 会话不在这台机器上
	DebugAskCodeNoOwner         = "no_owner"         // 找不到该告诉谁
	DebugAskCodePathInvalid     = "path_invalid"     // 路径形态不对
	// DebugAskCodeFocusInvalid —— 评审重点形态不对（条数超限 / 某条路径不合规）。
	DebugAskCodeFocusInvalid = "review_focus_invalid"
	DebugAskCodeStoreFailed  = "store_failed" // 记录没存下来
	// DebugAskCodeRetryLater —— 上一条请求已过期但正被用户打开，现在既不能终结也不能合并：几秒后再试一次。
	DebugAskCodeRetryLater = "retry_later"
	// 端口类原因码沿用隧道策略：port_invalid / port_privileged / port_blocked。
)

// 申请的结局（DebugTunnelRequestResult.Outcome，第二步数据合并起新增；旧 relay 的结果帧里没有这个字段）。
const (
	// DebugAskOutcomeCreated —— 新建了一条待看记录。
	DebugAskRoutedToHost   = "routed_to_host"
	DebugAskOutcomeCreated = "created"
	// DebugAskOutcomeMergedRequest —— 同一台机器同一端口已经有一条用户还没处理的待看记录：内容更新到那一条上，期限不顺延。
	DebugAskOutcomeMergedRequest = "merged_request"
	// DebugAskOutcomeDuplicate —— 与已有的那一条完全相同：没有再提示。
	DebugAskOutcomeDuplicate = "duplicate"
	// DebugAskOutcomeMergedPage —— 用户正开着这一页：就地更新并按额度续期。
	DebugAskOutcomeMergedPage = "merged_page"
	// DebugAskOutcomeRejected —— 没送出去；Code 说清为什么。
	DebugAskOutcomeRejected = "rejected"
)

// 展示情况（DebugTunnelRequestResult.Delivery，只在 Outcome=created 时有）。
const (
	// DebugAskDeliveryDelivered —— 提醒已出现在用户屏幕上（网页回报了真实的展示），不代表看过这一页。
	DebugAskDeliveryDelivered = "delivered"
	// DebugAskDeliveryStored —— 已存下，等用户下次打开云鸢时看到。
	DebugAskDeliveryStored = "stored"
)

// DebugTunnelRequestResult 是 relay 对一次申请的回话。
//
// 第二步数据合并起，relay 同时填两套字段：Outcome 及其配套字段是新 daemon 读的（结构化结果），
// Status、NotificationID、MergedInto 和 Duplicate 供旧 daemon 读取。
type DebugTunnelRequestResult struct {
	Shots        *ReviewShotsAccepted `json:"shots,omitempty"`
	SubmissionID string               `json:"submissionId,omitempty"`
	ReqID        string               `json:"reqId"`
	Status       string               `json:"status"` // delivered | stored | merged | rejected
	Code         string               `json:"code,omitempty"`
	// Outcome 是新的结构化结局；旧 relay 不填，新 daemon 据此判断对端是不是旧版。
	Outcome string `json:"outcome,omitempty"`
	// DecisionID 是这条待看记录的编号（vw_…），智能体凭它查询 / 撤回。
	DecisionID string `json:"decisionId,omitempty"`
	// Revision 是待看记录的内容版本（每合并一次 +1）。
	Revision uint32 `json:"revision,omitempty"`
	// DecisionExpiresAt 是待看记录的到期时刻（从第一次创建起算，合并不顺延）。
	DecisionExpiresAt *time.Time `json:"decisionExpiresAt,omitempty"`
	// Delivery 只在 Outcome=created 时有：delivered | stored。
	Delivery string `json:"delivery,omitempty"`
	// ShownAt 是提醒真正出现在用户屏幕上的时刻（展示遥测，不是看过的证据）。
	ShownAt *time.Time `json:"shownAt,omitempty"`
	// NotificationID 是这条申请的编号：第二步数据合并起是待看记录的 vw_…（此前是通知中心里的 ntf_…），
	// 旧 daemon 只把它原样写进文本；新 daemon 读 DecisionID。
	NotificationID string `json:"notificationId,omitempty"`
	// Duplicate 表示同一条申请之前已经发过且用户还没处理：没有再插一条，只是再提醒了一次。
	Duplicate bool `json:"duplicate,omitempty"`
	// WebClients 是处理这次申请时该用户在线的网页连接数——「存了但没人在」与「推了但没回执」
	// 由它区分开。
	WebClients int `json:"webClients,omitempty"`
	// MergedInto 只在 Status=merged 时有：tunnel | ask。
	MergedInto string `json:"mergedInto,omitempty"`
	// ExpiresAt 是合并到已开着的调试页之后它新的到期时刻（MergedInto=tunnel 时有）。
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	// ReviewFocusItems 是 relay 实际收下的评审重点条数；0 / 不带 = 没收下（旧 relay 不认这个字段，
	// 或这次申请被拒）。daemon 据此如实告诉智能体评审重点有没有带上，不默认它生效了。
	ReviewFocusItems int `json:"reviewFocusItems,omitempty"`
	// Renewed 为 false 表示合并了但没能续期（额度用尽）：名称与页面照样更新，到期时刻不变。
	Renewed bool `json:"renewed,omitempty"`
}

// SafeDebugPath 把 agent 给的路径收成一个**只能落在这条隧道站内**的绝对路径。
//
// 规则：空 → 根；必须以单个 `/` 开头；不许 `//`（协议相对地址）、反斜杠、`..` 段、空白与控制字符；
// 字节数不超过 DebugTunnelPathMaxBytes。允许 query 与 fragment（调试页常靠它们定位到某个 tab）。
// 不合规返回 ok=false——调用方按码拒绝，不替它「修」出一个别的地址。
func SafeDebugPath(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", true
	}
	if len(p) > DebugTunnelPathMaxBytes || !utf8.ValidString(p) {
		return "", false
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return "", false
	}
	if strings.Contains(p, "\\") || strings.Contains(p, "//") {
		return "", false
	}
	for _, r := range p {
		if r <= 0x20 || r == 0x7f {
			return "", false
		}
	}
	// 只看路径段（query / fragment 之前）里有没有 `..`。
	only := p
	if i := strings.IndexAny(only, "?#"); i >= 0 {
		only = only[:i]
	}
	for _, seg := range strings.Split(only, "/") {
		if seg == ".." {
			return "", false
		}
	}
	return p, true
}

// ClampUTF8 把字符串按**字符边界**截到不超过 max 字节。
//
// 直接 `s[:max]` 会把一个多字节汉字从中间切开，落库后变成乱码——这一版的正文本来就是中文居多。
func ClampUTF8(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// CleanDebugText 把 agent 写的一行文本收拾干净：换行制表变空格、去控制字符、按字符截到 max 字节。
func CleanDebugText(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	return ClampUTF8(strings.TrimSpace(s), max)
}

// ReviewShotsSpec requests capture on user open, never on agent request.
type ReviewShotsSpec struct {
	Viewports []string `json:"viewports"`
	FullPage  *bool    `json:"fullPage,omitempty"`
	WaitFor   string   `json:"waitFor,omitempty"`
}
type ReviewShotsAccepted struct {
	State   string `json:"state"`
	Items   int    `json:"items"`
	Planned int    `json:"planned"`
	Code    string `json:"code,omitempty"`
}

const DebugAskCodeShotsInvalid = "review_shots_invalid"

func CleanReviewShots(in *ReviewShotsSpec) (*ReviewShotsSpec, string, bool) {
	if in == nil {
		return nil, "", true
	}
	if len(in.Viewports) < 1 || len(in.Viewports) > 2 {
		return nil, agenttext.T(agenttext.ZH, "review.debug_tunnel_request.1", nil), false
	}
	out := *in
	out.Viewports = append([]string(nil), in.Viewports...)
	seen := map[string]bool{}
	for _, v := range out.Viewports {
		if (v != "mobile" && v != "desktop") || seen[v] {
			return nil, agenttext.T(agenttext.ZH, "review.debug_tunnel_request.2", nil), false
		}
		seen[v] = true
	}
	if len(out.WaitFor) > 200 || !utf8.ValidString(out.WaitFor) {
		return nil, agenttext.T(agenttext.ZH, "review.debug_tunnel_request.3", nil), false
	}
	for _, r := range out.WaitFor {
		if r < 32 || (r >= 127 && r <= 159) {
			return nil, agenttext.T(agenttext.ZH, "review.debug_tunnel_request.4", nil), false
		}
	}
	return &out, "", true
}
