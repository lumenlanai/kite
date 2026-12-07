package relay

import (
	"errors"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/lumenlanai/kite/ext"
)

// 行动代号的登记与解析。
//
// 代号 = 用户给一条陪同行动起的短名：作标题、可按名字找回行动。账号内**永久唯一**（已结束的也占着），
// 比较时按规范化后的写法（全角 / 半角、大小写、首尾空白不算区别）；改名后旧代号作别名保留 30 天。

const (
	codenameMinRunes = 1
	codenameMaxRunes = 12
	// codenameAliasTTL：改名 / 删除草稿之后，旧代号继续指向原行动、且不能被别的行动占用的天数。
	codenameAliasTTL = 30 * 24 * time.Hour
	// actionBriefMaxRunes：一句话简介上限（列表悬浮与通知用）。
	actionBriefMaxRunes = 120
	// actionDraftLimit：每个账号最多同时存在的草稿数（智能体建草稿不需用户确认，靠它兜底）。
	actionDraftLimit = ext.ActionDraftLimit
)

// 代号错误码（界面与 MCP 按码出话）。
var (
	errCodenameInvalid   = errors.New("codename_invalid")
	errCodenameTaken     = errors.New("codename_taken")
	errDraftLimit        = ext.ErrDraftLimit
	errDossierConflict   = errors.New("conflict")
	errActionNotFound    = ext.ErrActionNotFound
	errActionState       = errors.New("action_state_invalid")
	errActionNotCodenm   = errors.New("action_not_codename")
	errBriefTooLong      = errors.New("brief_too_long")
	errSecretLikeInDoc   = errors.New("secret_like_content")
	errCompressedContent = errors.New("compressed_content")
	errDocTooLarge       = errors.New("doc_too_large")
	errDossierFull       = errors.New("dossier_full")
	errDocFinalized      = errors.New("doc_finalized")
	errNeedsConfirm      = errors.New("confirmation_required")
	errDocNotFound       = errors.New("doc_not_found")
	errDocPathInvalid    = errors.New("doc_path_invalid")
	errActionNotWritable = errors.New("dossier_not_writable")
	errInvalidArguments  = ext.ErrInvalidArguments
	errMachineDenied     = errors.New("machine_denied")
	errAgentUnavailable  = errors.New("agent_unavailable")
	errTitleInvalid      = errors.New("title_invalid")
)

// codenameTakenError 带上占着这个代号的那条行动，界面可以直接给出链接。
type codenameTakenError struct{ TaskID string }

func (e codenameTakenError) Error() string        { return errCodenameTaken.Error() }
func (e codenameTakenError) Is(target error) bool { return target == errCodenameTaken }

// normalizeCodename 返回展示用写法与比较用的键。
//
// 展示写法：NFKC、去首尾空白、内部连续空白收成一个空格（保留大小写）；键：展示写法再转小写。
// 规则：1–12 个字符；只允许字母（含中文）、数字、空格、`·`、`-`；不能全是数字；不能以编号前缀开头（tk_ / wf_ / ap_）。
func normalizeCodename(raw string) (display, key string, err error) {
	display = strings.Join(strings.Fields(norm.NFKC.String(raw)), " ")
	n := len([]rune(display))
	if n < codenameMinRunes || n > codenameMaxRunes {
		return "", "", errCodenameInvalid
	}
	allDigits := true
	// 只允许汉字、拉丁字母、ASCII 数字（全角形态已被 NFKC 折成半角）：西里尔 / 希腊字母等同形字一律拒绝，
	// 免得「牵线」之外出现一个看起来一模一样的另一个代号。
	for _, r := range display {
		switch {
		case unicode.Is(unicode.Han, r) || (unicode.IsLetter(r) && unicode.Is(unicode.Latin, r)):
			allDigits = false
		case r >= '0' && r <= '9':
		case r == ' ' || r == '·' || r == '-':
			allDigits = false
		default:
			return "", "", errCodenameInvalid
		}
	}
	if allDigits {
		return "", "", errCodenameInvalid
	}
	key = strings.ToLower(display)
	for _, prefix := range []string{"tk_", "wf_", "ap_"} {
		if strings.HasPrefix(key, prefix) {
			return "", "", errCodenameInvalid
		}
	}
	return display, key, nil
}

// 行动生命周期状态（只对带代号的行动有意义；老行动沿用 taskStatusOf 现算）。
const (
	actionStateDraft    = ext.ActionStateDraft    // 定稿未启动：不起会话、不占名额
	actionStateActive   = ext.ActionStateActive   // 进行中：有主对话在主持
	actionStateUnhosted = ext.ActionStateUnhosted // 没人主持：成员照常跑，不自动结束
	actionStateEnded    = ext.ActionStateEnded    // 已结束：档案与代号保留，只读
)

func (t AgentTask) hasCodename() bool { return t.Codename != "" }

// codenameState 是带代号行动此刻的生命周期状态；老行动（无代号）返回空串。
func (t AgentTask) codenameState() string { return ext.AgentTask(t).CodenameState() }
