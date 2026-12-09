package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// 密钥请求与会话交付。
//
// 一次交付涉及会话所在电脑的 daemon、Kite relay、
// 密钥保管应用，以及通过该应用的 iframe 提交值的浏览器。
//
// 本文件只定义 daemon ↔ relay ↔ web 之间的帧。红线：
//   - 值、HPKE 私钥与种子、取件码 P、密文（enc / ct）**永远不出现在任何帧里**；
//   - 公钥 RecipientPK、验证值 Verifier、定位符 Locator 只出现在 SecretRequestCreate 里，
// relay 只转发给密钥保管应用，**不落库、不写日志、不回显给 web 与 MCP**；
//   - 取件地址是 daemon 内置常量，没有任何帧携带它（secret.ready 只带 requestId）；
//   - 所有帧的字符串字段都只能是 id、枚举码、元数据，不得带自由文本形式的秘密。

// ── 帧类型 ──

const (
	// —— daemon → relay ——

	// TypeSecretRequestCreate 请 relay 代为在密钥保管应用建一条密钥请求。relay 回 TypeSecretRequestUpdated
	// （带 CorrelationID）。会话类型与平台判定在 daemon 本地做完才会发，不开放的会话类型根本不发本帧。
	TypeSecretRequestCreate Type = "secret.request.create"
	// TypeSecretDelivered daemon 已从密钥保管应用取件并解开，值处于「待确认」（此时 secret run 还取不到）。
	// relay 在密钥保管应用做 picked→delivered 的条件更新：成功回 TypeSecretLease，失败回 TypeSecretRevoke。
	TypeSecretDelivered Type = "secret.delivered"
	// TypeSecretLeaseRenew daemon 在线时每 SecretLeaseRenewEvery 续一次租约，批量带 id。
	// relay 对每个 id 回 TypeSecretLease 或 TypeSecretRevoke（不认识的 id 一律 revoke）。
	TypeSecretLeaseRenew Type = "secret.lease.renew"
	// TypeSecretUsed 一次 secret run 取值；只报命令基名与退出码，不带参数。
	TypeSecretUsed Type = "secret.used"
	// TypeSecretClosed daemon 本地让一个值作废（租约到期、满 24 小时、会话续接、内存池关闭等）后告知 relay，
	// relay 据此在密钥保管应用 close 并更新镜像。离线时发不出，由 relay 侧租约到期清扫兜底。
	TypeSecretClosed Type = "secret.closed"
	// TypeSecretDaemonReset daemon 重启后第一时间报新的 bootId。relay 只取消 bootId 与之不符的请求
	// （避免乱序误伤重启后新建的请求）。
	TypeSecretDaemonReset Type = "secret.daemon_reset"
	// TypeSecretGuardHit 出口守卫命中一次：只报出口名与会话，不含内容、长度或位置。
	TypeSecretGuardHit Type = "secret.guard_hit"

	// —— relay → daemon ——

	// TypeSecretRequestUpdated 有两种用途：① 回应 TypeSecretRequestCreate（CorrelationID 与之相同，
	// 成功带 RequestID，失败带 ErrorCode / Message）；② 请求状态变化推送（取消 / 拒绝 / 过期等，
	// daemon 据此丢弃种子与取件码）。
	TypeSecretRequestUpdated Type = "secret.request.updated"
	// TypeSecretReady 用户已提交，密文在密钥保管应用等着取。只带 requestId——不带取件地址（常量）。
	TypeSecretReady Type = "secret.ready"
	// TypeSecretLease 租约下发。给的是**时长**不是时间点：daemon 按单调时钟和含睡眠的时钟各自换算截止点。
	TypeSecretLease Type = "secret.lease"
	// TypeSecretRevoke 撤销：daemon 立即清零值并留下墓碑。续租被拒、确认失败也用它回应。
	TypeSecretRevoke Type = "secret.revoke"

	// —— relay → web ——

	// TypeSecretRequestsChanged 账号下某条密钥请求的状态变了（按账号广播）。只是提示，不带载荷里的任何
	// 秘密或元数据细节；网页收到后 GET /v1/secret-requests 纠偏。
	TypeSecretRequestsChanged Type = "secret.requests.changed"
)

// CapSecretDelivery 是双方协商的「密钥交付」能力（同 CapWorkspaceJailV1 的做法）：
//   - daemon 在 hello.Caps 里声明：平台与会话类型受支持，且预锁内存池就绪。没声明（含旧 daemon、池建不起来）
//     → relay 不对这台机器的会话开放 request_secret。
//   - relay 只在「daemon 声明了」且「本 relay 开着这项能力」（配置了密钥保管应用地址 KITE_RELAY_KEYTAIL_API_URL）时
//     在 hello.ack.Caps 里回显。ack 里没有 → daemon 把 request_secret 在本地直接答 SecretErrNotOffered，
//     不生成密钥对、不发 TypeSecretRequestCreate。
//   - relay 这边关着时若仍收到 TypeSecretRequestCreate（旧 ack 之后切了配置、乱序），一律回 SecretErrNotOffered。
const CapSecretDelivery = "secret.delivery.v1"

// CapSecretEligible 是「daemon 按会话给出交付结论」的能力：hello.Caps 里声明了它，
// 表示 SessionStarted.SecretEligible 是 daemon 按「智能体 × 系统 × 权限档 × 版本」的核对记录
// 逐会话判出来的，relay 可以直接信它，不再自己按厂商名与 TUI 猜。
// 旧 daemon 不声明也不报这个字段，relay 沿用旧的厂商 + TUI 规则（能力位只管放开，不改变旧路径）。
const CapSecretEligible = "secret.eligible.v1"

// CapSecretFields 是「成对凭据」能力：relay 在 hello.ack 里回显它，表示认得 SecretRequestCreate.Fields。
// daemon 在 ack 里没看到它时（旧 relay），带 fields 的请求在本地直接答 fields_unsupported，不发帧。
const CapSecretFields = "secret.fields.v1"

// CapSecretValueFormat 表示 relay 认得请求声明的多行格式。
const CapSecretValueFormat = "secret.value_format.v1"

// 租约参数（relay 与 daemon 共用，改动要两边同步）。
const (
	// SecretLeaseSeconds 一期租约 10 分钟。
	SecretLeaseSeconds = 600
	// SecretLeaseRenewEverySeconds daemon 在线时每 3 分钟续一次。
	SecretLeaseRenewEverySeconds = 180
	// SecretHardLimit 一个值最长保留 24 小时，到点不再续。
	SecretHardLimit = 24 * time.Hour
	// SecretPickupWindow 用户提交后 10 分钟内必须取件，否则过期。
	SecretPickupWindow = 10 * time.Minute
	// SecretMinValueBytes / SecretMaxValueBytes 值的长度边界（框内与 daemon 都校验）。
	SecretMinValueBytes = 8
	SecretMaxValueBytes = 8 * 1024
)

// ── 枚举 ──

// SecretKind 请求种类。
type SecretKind string

const (
	SecretKindProvide SecretKind = "provide" // 新值（默认）
	SecretKindRotate  SecretKind = "rotate"  // 给已有密钥换新值
	SecretKindEdit    SecretKind = "edit"    // 改元数据的提议
	SecretKindDelete  SecretKind = "delete"  // 删除提议
)

// Valid 报告 kind 是否在白名单内。
func (k SecretKind) Valid() bool {
	switch k {
	case SecretKindProvide, SecretKindRotate, SecretKindEdit, SecretKindDelete:
		return true
	}
	return false
}

// DeliversByDefault 报告该种类在缺省 deliver 时是否交付给会话（provide / rotate 为真；edit / delete 恒为否）。
func (k SecretKind) DeliversByDefault() bool { return k == SecretKindProvide || k == SecretKindRotate }

// SecretStatus 请求状态（密钥保管应用为权威，云鸢镜像）。
type SecretStatus string

const (
	SecretStatusPending   SecretStatus = "pending"
	SecretStatusFulfilled SecretStatus = "fulfilled"
	SecretStatusPicked    SecretStatus = "picked"
	SecretStatusDelivered SecretStatus = "delivered"
	SecretStatusClosed    SecretStatus = "closed"
	SecretStatusRevoked   SecretStatus = "revoked"
	SecretStatusDeclined  SecretStatus = "declined"
	SecretStatusExpired   SecretStatus = "expired"
	SecretStatusCancelled SecretStatus = "cancelled"
	SecretStatusDone      SecretStatus = "done" // edit / delete / deliver=false 完成
)

// Valid 报告 status 是否在白名单内。
func (s SecretStatus) Valid() bool {
	switch s {
	case SecretStatusPending, SecretStatusFulfilled, SecretStatusPicked, SecretStatusDelivered, SecretStatusClosed,
		SecretStatusRevoked, SecretStatusDeclined, SecretStatusExpired, SecretStatusCancelled, SecretStatusDone:
		return true
	}
	return false
}

// Terminal 报告是否终态（不会再变）。
func (s SecretStatus) Terminal() bool {
	switch s {
	case SecretStatusClosed, SecretStatusRevoked, SecretStatusDeclined, SecretStatusExpired, SecretStatusCancelled, SecretStatusDone:
		return true
	}
	return false
}

// Active 报告该状态下密钥保管应用里还有（或 daemon 里可能还有）交付物：fulfilled / picked / delivered。
func (s SecretStatus) Active() bool {
	return s == SecretStatusFulfilled || s == SecretStatusPicked || s == SecretStatusDelivered
}

// SecretCloseReason 关闭 / 撤销的原因码。前七个与密钥保管应用契约 closeReason 逐值一致；后五个只在云鸢内部流转
// （daemon → relay → 网页 / 发起请求的会话），对密钥保管应用一律折算成 daemon_reset（SecretCloseReason.KeytailValue）。
type SecretCloseReason string

const (
	SecretCloseSessionEnded  SecretCloseReason = "session_ended"
	SecretCloseLeaseExpired  SecretCloseReason = "lease_expired"
	SecretCloseHardExpired   SecretCloseReason = "hard_expired"
	SecretCloseAgentCanceled SecretCloseReason = "agent_cancelled"
	SecretCloseUserStopped   SecretCloseReason = "user_stopped"
	SecretCloseBootMismatch  SecretCloseReason = "boot_mismatch"
	SecretCloseDaemonReset   SecretCloseReason = "daemon_reset"

	// 下面六个是 daemon 在取件之后收口时给出的具体原因。旧 daemon 只会发 daemon_reset，这条兼容路径一直保留：
	// 收到 daemon_reset 就当「电脑这边出了问题，没说具体原因」。
	SecretClosePickupFailed     SecretCloseReason = "pickup_failed"     // 用户提交后，电脑取不到交付物（网络不通 / 已被撤销）
	SecretCloseIdentityMissing  SecretCloseReason = "identity_missing"  // 电脑不知道登录的是哪个账号，没法解开
	SecretCloseDecryptFailed    SecretCloseReason = "decrypt_failed"    // 取到了，但解不开（不是发给这台电脑 / 这个会话的）
	SecretCloseValueInvalid     SecretCloseReason = "value_invalid"     // 解开了，但长度不在允许范围内
	SecretCloseMemoryFull       SecretCloseReason = "memory_full"       // 电脑上放密钥的内存已满
	SecretCloseGuardUnavailable SecretCloseReason = "guard_unavailable" // 这台电脑没法为该值保存指纹；值不交给对话
)

// Valid 报告原因码是否在白名单内（空串不算）。
func (r SecretCloseReason) Valid() bool {
	switch r {
	case SecretCloseSessionEnded, SecretCloseLeaseExpired, SecretCloseHardExpired, SecretCloseAgentCanceled,
		SecretCloseUserStopped, SecretCloseBootMismatch, SecretCloseDaemonReset,
		SecretClosePickupFailed, SecretCloseIdentityMissing, SecretCloseDecryptFailed, SecretCloseValueInvalid, SecretCloseMemoryFull,
		SecretCloseGuardUnavailable:
		return true
	}
	return false
}

// DaemonSpecific 报告是不是 daemon 取件之后给出的六个具体原因之一。
func (r SecretCloseReason) DaemonSpecific() bool {
	switch r {
	case SecretClosePickupFailed, SecretCloseIdentityMissing, SecretCloseDecryptFailed, SecretCloseValueInvalid, SecretCloseMemoryFull,
		SecretCloseGuardUnavailable:
		return true
	}
	return false
}

// KeytailValue 是发给密钥保管应用的取值：密钥保管应用契约只认前七个，六个具体原因对它都是 daemon_reset。
func (r SecretCloseReason) KeytailValue() SecretCloseReason {
	if r.DaemonSpecific() {
		return SecretCloseDaemonReset
	}
	return r
}

// SecretKeep 保留方式。
type SecretKeep string

const (
	SecretKeepVault SecretKeep = "vault" // 保存到密钥保管应用
	SecretKeepOnce  SecretKeep = "once"  // 不保存，只给这个会话
)

// Valid 报告保留方式是否在白名单内（空串不算）。
func (k SecretKeep) Valid() bool { return k == SecretKeepVault || k == SecretKeepOnce }

// SecretErrorCode 失败原因码。relay 与密钥保管应用只回码，面向用户的文案由各端按码查（Message 仅在密钥保管应用给出
// 可读原因时透传，例如保留词拒绝）。
type SecretErrorCode string

const (
	SecretErrUnsupportedSession SecretErrorCode = "unsupported_session"        // 会话不开放：daemon 本地判定密钥投递；relay 建单时复核发起人 / 会话状态 / 投递资格也会回这个码
	SecretErrUnavailable        SecretErrorCode = "unavailable"                // 这台电脑现在没法安全保存密钥（内存池 / 锁页不足）
	SecretErrInvalidRequest     SecretErrorCode = "invalid_request"            // 结构不合法
	SecretErrReservedWord       SecretErrorCode = "reserved_word"              // 名称或用途里有产品名 / PIN / 密码一类的词
	SecretErrInvalidEnvVar      SecretErrorCode = "invalid_env_var"            // 变量名不合法或在禁用表里
	SecretErrInvalidURL         SecretErrorCode = "invalid_url"                // obtainUrl 不合法
	SecretErrAIAccessNone       SecretErrorCode = "ai_access_none"             // 这个密钥不给智能体用
	SecretErrConflictPending    SecretErrorCode = "conflict_pending_request"   // 同会话同变量名已有不同的待处理请求
	SecretErrLocatorConflict    SecretErrorCode = "locator_conflict"           // 取件定位符撞车，daemon 换取件码重发
	SecretErrLimitExceeded      SecretErrorCode = "limit_exceeded"             // 未过期限的待处理：同对话 3 条 / 同账号 20 条
	SecretErrRateLimited        SecretErrorCode = "rate_limited"               // 一小时内没被用户接下的请求太多，或密钥保管应用限流
	SecretErrRecentlyDeclined   SecretErrorCode = "recently_declined"          // 同一项刚被用户拒绝
	SecretErrNotConnected       SecretErrorCode = "keytail_not_connected"      // 用户还没把密钥保管应用连到云鸢 / 连接已断开
	SecretErrKeytailUnavailable SecretErrorCode = "keytail_unavailable"        // 密钥保管应用暂时连不上
	SecretErrNotFound           SecretErrorCode = "not_found"                  // 请求不存在或不属于这个会话
	SecretErrInvalidTransition  SecretErrorCode = "invalid_transition"         // 当前状态不允许这个动作
	SecretErrRemoteDeliverOnly  SecretErrorCode = "remote_deliver_not_allowed" // 远程 MCP 只允许 deliver=false
	SecretErrNotOffered         SecretErrorCode = "not_offered"                // 云鸢这边还没开放这项能力（relay 未配置密钥保管应用）
	SecretErrClosePending       SecretErrorCode = "close_pending"              // close intent saved, not yet confirmed
	SecretErrNeedsLogin         SecretErrorCode = "needs_login"                // 这台电脑不知道登录的是哪个账号，要重新登录一次才能接收密钥
	SecretErrPairFieldsRequired SecretErrorCode = "pair_fields_required"       // 已存目标是一对，必须带完整 fields 重发
	SecretErrFieldsUnsupported  SecretErrorCode = "fields_unsupported"         // 任一端不支持成对字段时直接返回失败，避免拆分交付。
	SecretErrPurposeRequired    SecretErrorCode = "purpose_required"           // 使用已存时没写用途；只在云鸢两端校验，不发给密钥保管应用
	SecretErrInternal           SecretErrorCode = "internal"
)

// SecretErrValueFormatUnsupported 表示当前链路不支持声明多行格式。
const SecretErrValueFormatUnsupported SecretErrorCode = "value_format_unsupported"

// ── 环境变量名 ──

var secretEnvVarRe = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)

// ValidSecretEnvVar 报告 envVar 能否作为交付变量名：格式 ^[A-Z_][A-Z0-9_]{0,63}$，且不在禁用表里。
// 禁用表只防误用，不是安全边界（智能体本来就能给子命令设任何环境变量），不要把它当防线去扩。
func ValidSecretEnvVar(name string) bool {
	if !secretEnvVarRe.MatchString(name) {
		return false
	}
	switch name {
	case "PATH", "HOME", "SHELL", "USER", "NODE_OPTIONS", "BASH_ENV", "ENV", "PROMPT_COMMAND":
		return false
	}
	for _, p := range []string{"LD_", "DYLD_", "PYTHON", "GIT_", "SSH_", "KITE_", "LUMENLAN_"} {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	return true
}

// SecretValueFormat 是单值请求声明的格式，缺省为单行。
type SecretValueFormat string

const (
	SecretValueSingleLine SecretValueFormat = ""
	SecretValueMultiline  SecretValueFormat = "multiline"
	SecretValuePrivateKey SecretValueFormat = "private_key"
	SecretValuePublicKey  SecretValueFormat = "public_key"
)

func (f SecretValueFormat) Valid() bool {
	switch f {
	case SecretValueSingleLine, SecretValueMultiline, SecretValuePrivateKey, SecretValuePublicKey:
		return true
	}
	return false
}

// ValidateSecretValueFormat 核对 daemon 和 relay 共用的单值请求格式规则。
func ValidateSecretValueFormat(format SecretValueFormat, kind SecretKind, credentialID string, hasFields bool) error {
	if !format.Valid() {
		return errors.New("valueFormat must be multiline, private_key, or public_key")
	}
	if format == SecretValueSingleLine {
		return nil
	}
	if hasFields {
		return errors.New("valueFormat cannot be combined with fields")
	}
	if kind != SecretKindRotate && (kind != SecretKindProvide || credentialID != "") {
		return errors.New("valueFormat applies only to provide without credentialId or rotate")
	}
	return nil
}

// ── 成对凭据（一次请求里的多个字段）──

// SecretPairSize 是一次请求里允许的字段数：目前只有"一个公开字段 + 一个机密字段"这一种成对形态
// （例如 AccessKey ID + Secret）。单个值的 API key 不带 fields，照旧。
const SecretPairSize = 2

// SecretField 是成对凭据里的一个字段。
type SecretField struct {
	// EnvVar 是交给会话时用的环境变量名（deliver=true 时必填）。
	EnvVar string `json:"envVar,omitempty"`
	// Label 是弹框里这一项的名字，例如「AccessKey ID」。
	Label string `json:"label,omitempty"`
	// Public 为 true 表示这一项本身不是机密（例如 ID）：存进密钥保管应用时放在公开字段里，不当作密钥遮挡。
	Public bool `json:"public,omitempty"`
}

// SecretFieldLabelMax 是 Label 的长度上限（字符数）。
const SecretFieldLabelMax = 40

// ValidateSecretFields 校验成对字段。deliver=true 时每项必须有合法且互不相同的变量名；
// 无论是否交付，都必须恰好一个公开字段、一个机密字段，且每项有名字。空切片（单个值）恒合法。
func ValidateSecretFields(fields []SecretField, deliver bool) error {
	if len(fields) == 0 {
		return nil
	}
	if len(fields) != SecretPairSize {
		return fmt.Errorf("成对凭据要正好 %d 个字段", SecretPairSize)
	}
	public := 0
	seen := map[string]bool{}
	for _, f := range fields {
		if f.Public {
			public++
		}
		if strings.TrimSpace(f.Label) == "" || utf8.RuneCountInString(f.Label) > SecretFieldLabelMax {
			return errors.New("每个字段都要有名字（不超过 40 个字）")
		}
		if deliver {
			if !ValidSecretEnvVar(f.EnvVar) {
				return errors.New("字段的变量名不合法，或属于不能用的名字")
			}
			if seen[f.EnvVar] {
				return errors.New("两个字段的变量名不能相同")
			}
			seen[f.EnvVar] = true
		}
	}
	if public != 1 {
		return errors.New("成对凭据要有一个公开字段（如 ID）和一个机密字段")
	}
	return nil
}

// SecretPairFormat 是成对请求交付格式的版本，随字段描述一起绑进密文的 AAD：格式换了版本，旧密文打不开。
const SecretPairFormat = "pair/v1"

// SecretFieldsAADEnv 是成对请求在 HPKE 的 AAD 里代替 envVar 的那一段：格式版本，加上各字段「变量名:公开或机密」，
// 按声明顺序用分号连起来，例如 pair/v1;ALIYUN_ACCESS_KEY_ID:public;ALIYUN_ACCESS_KEY_SECRET:secret。
// 变量名里没有分号和冒号，所以不会有歧义。字段的角色（公开 / 机密）也在里面：浏览器按密钥保管应用记录里的角色摆放两个值，
// daemon 按自己登记的角色决定哪个进遮挡守卫——两边角色只要有一处对不上，AAD 就对不上，密文打不开，宁可交付失败。
// 单个值的请求没有字段，沿用它自己的 envVar。
func SecretFieldsAADEnv(fields []SecretField) string {
	var b strings.Builder
	b.WriteString(SecretPairFormat)
	for _, f := range fields {
		role := "secret"
		if f.Public {
			role = "public"
		}
		b.WriteByte(';')
		b.WriteString(f.EnvVar)
		b.WriteByte(':')
		b.WriteString(role)
	}
	return b.String()
}

// 成对请求交付的明文：一个 JSON 字符串数组，顺序与字段声明一致。只有一次密封、一份密文，密钥保管应用的交付结构不变。
// 每项的长度：机密字段与单个值同一个范围；公开字段只要求非空且不超过 SecretMaxPublicFieldBytes。
const SecretMaxPublicFieldBytes = 256

// SecretMaxBundleBytes 是成对请求整份明文（JSON 数组）的长度上限。它和单个字段的上限分开定：
// 单个字段仍是 8 KiB（机密）/ 256 字节（公开），而封装后的 JSON 会因为引号、反斜杠、控制字符被转义而变长，
// 所以要有自己的有界上限；单值请求的上限（SecretMaxValueBytes）不变。网页在提交前用同一个数字预检，
// 免得页面说可以提交、实际却交不出去。
const SecretMaxBundleBytes = 16 * 1024

// DecodeSecretBundle 解出成对请求的各个值，并按字段声明逐项核对长度。返回的切片归调用方清零。
func DecodeSecretBundle(plain []byte, fields []SecretField) ([][]byte, error) {
	if len(plain) > SecretMaxBundleBytes {
		return nil, errors.New("成对凭据的内容太长")
	}
	var items []string
	dec := json.NewDecoder(bytes.NewReader(plain))
	if err := dec.Decode(&items); err != nil || len(items) != len(fields) || dec.More() {
		return nil, errors.New("成对凭据的内容格式不对")
	}
	out := make([][]byte, len(items))
	for i, it := range items {
		b := []byte(it)
		n := len(b)
		if fields[i].Public {
			if n == 0 || n > SecretMaxPublicFieldBytes {
				clearBytes(out)
				clear(b)
				return nil, errors.New("公开字段的长度不在允许范围内")
			}
		} else if n < SecretMinValueBytes || n > SecretMaxValueBytes {
			clearBytes(out)
			clear(b)
			return nil, errors.New("机密字段的长度不在允许范围内")
		}
		out[i] = b
	}
	return out, nil
}

func clearBytes(bs [][]byte) {
	for _, b := range bs {
		clear(b)
	}
}

// ── 公共子结构 ──

// SecretCredentialPatch 是 edit 提议要改的元数据（智能体可以提议放宽 ai，要用户在框内确认才生效）。
type SecretCredentialPatch struct {
	Name        string `json:"name,omitempty"`
	Type        string `json:"type,omitempty"`
	Environment string `json:"environment,omitempty"` // prod / test / dev / 空
	Project     string `json:"project,omitempty"`
	AI          string `json:"ai,omitempty"` // none / approval / direct
}

// ── daemon → relay ──

// SecretRequestCreate 是 TypeSecretRequestCreate 的 payload。
//
// 文本字段都是智能体给的「建议」，按数据处理：密钥保管应用做保留词校验与清洗，relay 只做长度与格式的浅校验。
// 来源（会话名、机器、厂商、工作目录末段、开始时间）**不在这里**——relay 从会话记录里取，不信自报。
type SecretRequestCreate struct {
	// CorrelationID 由 daemon 生成；relay 的 TypeSecretRequestUpdated 回执原样带回。daemon 断线重发时必须沿用。
	CorrelationID string `json:"correlationId"`
	SessionID     string `json:"sessionId"`
	// BootID 是 daemon 本次启动的标识，每条请求都带；confirm 时密钥保管应用核对。
	BootID string `json:"bootId"`

	Kind           SecretKind             `json:"kind"`
	Name           string                 `json:"name"`
	Purpose        string                 `json:"purpose,omitempty"`
	Environment    string                 `json:"environment,omitempty"`
	Project        string                 `json:"project,omitempty"`
	SuggestedScope string                 `json:"suggestedScope,omitempty"`
	ObtainURL      string                 `json:"obtainUrl,omitempty"`
	EnvVar         string                 `json:"envVar,omitempty"`
	CredentialID   string                 `json:"credentialId,omitempty"`
	Keep           SecretKeep             `json:"keep,omitempty"`
	Deliver        bool                   `json:"deliver"`
	Patch          *SecretCredentialPatch `json:"patch,omitempty"`
	TTLMinutes     int                    `json:"ttlMinutes,omitempty"`
	// Fields 是成对凭据的字段（见 ValidateSecretFields）；带了它就不带 EnvVar。旧 relay 不认这个字段，
	// 收到时会当成没有——所以 daemon 只在 relay 声明了 CapSecretFields 时才带。
	Fields []SecretField `json:"fields,omitempty"`
	// ValueFormat 仅在 relay 声明 CapSecretValueFormat 时发送。
	ValueFormat SecretValueFormat `json:"valueFormat,omitempty"`
	// IdempotencyKey 可选；同一会话内同 key 返回同一个 requestId。缺省时 relay 用 CorrelationID。
	IdempotencyKey string `json:"idempotencyKey,omitempty"`

	// 以下三项仅 Deliver=true 时必填，Deliver=false 时不得带。**relay 只转发，不落库、不写日志、
	// 不回显**；Verifier 与 Locator 是取件码 P 的派生值，P 本身永远不离开 daemon。
	RecipientPK string `json:"recipientPk,omitempty"` // base64url 无填充，43 字符
	Verifier    string `json:"verifier,omitempty"`    // base64url 无填充，43 字符
	Locator     string `json:"locator,omitempty"`     // 22 字符
	Blocked     string `json:"blocked,omitempty"`
}

// String 不输出公钥、验证值与定位符，避免被结构化日志 / %v 顺手带出去。
func (c SecretRequestCreate) String() string {
	return fmt.Sprintf("SecretRequestCreate{correlationId:%q session:%q kind:%s envVar:%q deliver:%t}",
		c.CorrelationID, c.SessionID, c.Kind, c.EnvVar, c.Deliver)
}

// GoString 同 String（%#v）。
func (c SecretRequestCreate) GoString() string { return c.String() }

// SecretDelivered 是 TypeSecretDelivered 的 payload。
type SecretDelivered struct {
	RequestID string `json:"requestId"`
	BootID    string `json:"bootId"`
}

// SecretLeaseRenew 是 TypeSecretLeaseRenew 的 payload。
type SecretLeaseRenew struct {
	RequestIDs []string `json:"requestIds"`
	BootID     string   `json:"bootId"`
}

// SecretUsed 是 TypeSecretUsed 的 payload。Cmd 是命令基名（basename(argv[0])），不含参数。
type SecretUsed struct {
	RequestID string `json:"requestId"`
	Cmd       string `json:"cmd,omitempty"`
	ExitCode  int    `json:"exitCode"`
	// AtMs 取值发生的时间（daemon 本机墙钟，Unix 毫秒）；relay 只用来展示「最近一次使用」，缺省用收到时间。
	AtMs int64 `json:"atMs,omitempty"`
}

// SecretClosed 是 TypeSecretClosed 的 payload。
type SecretClosed struct {
	RequestID string            `json:"requestId"`
	Reason    SecretCloseReason `json:"reason"`
}

// SecretDaemonReset 是 TypeSecretDaemonReset 的 payload。
type SecretDaemonReset struct {
	BootID string `json:"bootId"`
}

// SecretGuardHit 是 TypeSecretGuardHit 的 payload。Exit 是出口名（如 enqueueOrdinaryJSON、mcp_args、
// archive、log），不含内容。SessionID 可空（与会话无关的出口）。
type SecretGuardHit struct {
	SessionID string `json:"sessionId,omitempty"`
	Exit      string `json:"exit"`
	RequestID string `json:"requestId,omitempty"`
}

// ── relay → daemon ──

// SecretRequestUpdated 是 TypeSecretRequestUpdated 的 payload。
//
// 作为 create 的回执：CorrelationID 非空；成功时 RequestID + Status=pending + ExpiresAtMs，
// 失败时返回 ErrorCode，限流和刚被拒绝时带 RetryAfterSec，可附带密钥保管应用给出的 Message。此时 RequestID 为空。
// 作为状态推送：CorrelationID 为空，RequestID + Status（+ CloseReason）。
type SecretRequestUpdated struct {
	CorrelationID string            `json:"correlationId,omitempty"`
	RequestID     string            `json:"requestId,omitempty"`
	Status        SecretStatus      `json:"status,omitempty"`
	ExpiresAtMs   int64             `json:"expiresAtMs,omitempty"`
	CloseReason   SecretCloseReason `json:"closeReason,omitempty"`
	ErrorCode     SecretErrorCode   `json:"errorCode,omitempty"`
	RetryAfterSec int               `json:"retryAfterSec,omitempty"`
	// Message 只在密钥保管应用给出可读原因时透传（例如保留词拒绝），不含内部字段。
	Message         string   `json:"message,omitempty"`
	DecisionID      string   `json:"decisionId,omitempty"`
	ReceivableModes []string `json:"receivableModes,omitempty"`
}

// SecretReady 是 TypeSecretReady 的 payload。刻意只有 requestId。
type SecretReady struct {
	RequestID string `json:"requestId"`
}

// SecretLease 是 TypeSecretLease 的 payload：两个都是剩余时长（秒），不是时间点。
// daemon 收到后用单调时钟和含睡眠的时钟各自算本地截止点，任一到期即作废。
type SecretLease struct {
	RequestID string `json:"requestId"`
	// LeaseSeconds 本期租约剩余秒数（一期 SecretLeaseSeconds）。
	LeaseSeconds int `json:"leaseSeconds"`
	// HardRemainingSeconds 距 24 小时上限的剩余秒数；到 0 不再续。
	HardRemainingSeconds int `json:"hardRemainingSeconds"`
}

// SecretRevoke 是 TypeSecretRevoke 的 payload。daemon 收到后清零值并留下墓碑，迟到的取件结果直接丢弃。
type SecretRevoke struct {
	RequestID string            `json:"requestId"`
	Reason    SecretCloseReason `json:"reason,omitempty"`
}

// ── relay → web ──

// SecretRequestsChanged 是 TypeSecretRequestsChanged 的 payload：只提示哪条变了。
type SecretRequestsChanged struct {
	RequestID string       `json:"requestId,omitempty"`
	Status    SecretStatus `json:"status,omitempty"`
}
