package daemon

import (
	"strings"
	"time"
	"unicode"

	"github.com/lumenlanai/kite/wire"
)

// ── 点选菜单：审批与普通选项 ──────────────────────────────────────────────
//
// 「点一下就答」的普通选项走这里（一次写入，不读回）。提问（多选、自己填写、聊聊这个问题、几道题分页）不在这里：
// 提问卡的作答是 conv_ask_drive.go 的驱动（每一步读屏核对再按键）。屏上停着提问菜单时，这里一律不按键，
// 回 unsupported，让调用方改走提问卡或到极客模式里回答。

// menuAnswer 是一次点选：点哪一项。text / picks 只是给调用方一个明确的拒绝口径（普通选项不收内容、不收勾选）。
type menuAnswer struct {
	index int
	text  string
	picks []int
}

const (
	// menuStepWait 是一步按键后等屏幕反映出来的上限；Claude 重绘一般在几十毫秒内。
	menuStepWait = 1500 * time.Millisecond
	// menuReviewWait 是多选 Submit 之后等确认页出现的上限。
	menuReviewWait = 2500 * time.Millisecond
	// menuTextMax 是自由输入的字数上限（行内输入不是写文章的地方）；超长整组拒收，不截断。
	menuTextMax = 500
)

// isFreeTextPlaceholder 判自由输入行是不是还是占位（旧版画「Type something.」，新版画「Type something else」）。
func isFreeTextPlaceholder(label string) bool {
	s := strings.TrimSuffix(strings.TrimSpace(label), ".")
	return s == "Type something" || s == "Type something else"
}

var (
	menuKeyDown  = []byte{0x1b, '[', 'B'}
	menuKeyUp    = []byte{0x1b, '[', 'A'}
	menuKeyEnter = []byte{'\r'}
	menuKeySpace = []byte{' '}
)

func menuErr(code, msg string) error { return &menuSelectError{code: code, msg: msg} }

// normalizeMenuText 把自由输入收成行内能收的样子：换行 / 制表换成空格、去掉其它控制字符、压掉首尾空白。
// 不限长：超长由校验整组拒收（validateAnswers），这里不静默截断。
func normalizeMenuText(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteRune(' ')
		case unicode.IsControl(r):
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// AnswerMenu 受理一次点选。只有普通选项（含审批）会按键；提问菜单（多选、自己填写、聊聊）一律不按，回 unsupported。
func (s *ptySession) AnswerMenu(menuID string, a menuAnswer) error {
	if strings.HasPrefix(menuID, codexApprovalMenuPrefix) {
		return s.answerCodexApproval(menuID, a) // 不按键：回给 codex 的授权请求
	}
	if !strings.HasPrefix(menuID, "conv:") && s.tty.menuDetect == nil {
		return menuErr(wire.MenuReasonUnsupported, "该 vendor 无菜单探测，忽略点选")
	}
	if !s.menuAnswerMu.TryLock() {
		return menuErr(wire.MenuReasonBusy, "上一次作答还没走完")
	}
	defer s.menuAnswerMu.Unlock()
	if strings.HasPrefix(menuID, runAnywayMenuPrefix) {
		return s.answerRunAnyway(menuID, a)
	}
	// 授权钩子接着一次确认时只认它那张卡；没有接着时，它用过的编号一律作废。
	s.convMu.Lock()
	held := s.permWait != nil
	s.convMu.Unlock()
	if held || strings.HasPrefix(menuID, wire.ConvPermissionMenuPrefix) {
		return s.answerPermission(menuID, a)
	}
	m, err := s.convMenuForAnswer(menuID)
	if err != nil {
		return err
	}
	if a.index < 0 || a.index >= len(m.options) || m.options[a.index].kind == wire.ConvOptionSubmit {
		return menuErr(wire.MenuReasonOutOfRange, "点选越界")
	}
	switch opt := m.options[a.index]; {
	case m.multi || opt.kind == wire.ConvOptionFreeText || opt.kind == wire.ConvOptionChat:
		return menuErr(wire.MenuReasonUnsupported, "提问请用提问卡作答，或到极客模式里回答")
	case len(a.picks) > 0:
		return menuErr(wire.MenuReasonPicksInvalid, "这是单选，不收勾选")
	case a.text != "":
		return menuErr(wire.MenuReasonTextRejected, "这一项不收内容")
	}
	return s.selectPlain(menuID, a.index)
}

// menuNow 取屏上此刻的菜单，current 表示它仍是 menuID 那一张。对话页的卡（conv:）按对话口径、要有「有人在等」的证明；
// 智能体读到的 term.menu 与旧式按钮则按终端探测口径。
func (s *ptySession) menuNow(menuID string) (m detectedMenu, current bool) {
	if strings.HasPrefix(menuID, "conv:") {
		var ok bool
		m, ok = s.detectConversationMenu(s.conversationScreen())
		return m, convMenuCurrent(ok, convInteractionID(m, s.convSignal.Load()), menuID)
	}
	tail := s.menuScreen()
	if len(tail) > menuDetectTailBytes {
		tail = tail[len(tail)-menuDetectTailBytes:]
	}
	m, ok := s.detectEmitMenu(tail)
	return m, convMenuCurrent(ok, menuSig(m), menuID)
}

// convMenuForAnswer 核对屏上还是这张卡；不是了就清去抖签名、发空 term.menu 让网页回落，并回报「菜单已变更」。
func (s *ptySession) convMenuForAnswer(menuID string) (detectedMenu, error) {
	m, current := s.menuNow(menuID)
	if !current {
		s.menuMu.Lock()
		s.lastMenuSig = ""
		s.menuMu.Unlock()
		s.emitMenu(detectedMenu{}, false)
		return detectedMenu{}, menuErr(wire.MenuReasonChanged, "菜单已变更，点选作废")
	}
	return m, nil
}

// textPrefix 取读回要对的那一段：行内显示可能折行 / 截断，只对开头。
func textPrefix(text string) string {
	r := []rune(text)
	if len(r) > 12 {
		r = r[:12]
	}
	return string(r)
}
