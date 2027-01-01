package daemon

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// A recognized native panel owns its whole region even when its contents cannot
// be offered. Neither conversation nor the terminal bypass may fall back then.
type claudePanelResult struct {
	present, ok bool
	kind        string
	menu        detectedMenu
	regionTop   int
}

var claudeQuestionTitleRE = regexp.MustCompile(`^ [☐☑] \S`)

// 单问题多选的页签行：`←  ☐ 范围  ✔ Submit  →`（勾过之后 ☐ 变 ☒；Submit 前的勾 ✔ / ✓ 两种字形都认）。
// 页签里只能有这一个问题；多问题页签（`←  ☐ 甲  ☐ 乙  ✔ Submit  →`）的页签文字里还会带框字符，
// 认不出就不接，卡上如实说去终端。
var claudeMultiTitleRE = regexp.MustCompile(`^←  [☐☒☑] (\S.*?)  [` + askSubmitGlyphs + `] Submit  →$`)
var claudeQuestionOptionRE = regexp.MustCompile(`^(?:  )?(❯| ) (\d{1,2})\. (\S.*)$`)
var claudeMultiOptionRE = regexp.MustCompile(`^(?:  )?(❯| ) (\d{1,2})\. \[([ ✔])\] (\S.*)$`)
var claudeSubmitRowRE = regexp.MustCompile(`^(?:  )?(❯| ) +Submit$`)

// 菜单页脚：光标停在「自由输入」行时多出一段 `ctrl+g to edit in Vim`，两头不变。
func claudeQuestionFooter(hint string) bool {
	if strings.HasPrefix(hint, "Enter to select · ↑/↓ to navigate") && strings.HasSuffix(hint, "Esc to cancel") {
		return true
	}
	return strings.HasPrefix(hint, "↑/↓ to navigate · ") && strings.HasSuffix(hint, "esc to cancel") &&
		(strings.Contains(hint, "enter to select") || strings.Contains(hint, "enter to submit"))
}

// claudeApprovalFooter：Claude 确认框的末行页脚（第二种是 2.1.357 实拍）。
func claudeApprovalFooter(hint string) bool {
	return strings.HasPrefix(hint, "Esc to cancel") || strings.HasPrefix(hint, "tab to amend · ") && strings.HasSuffix(hint, "esc to cancel")
}

// claudeMultiTitle 认单问题多选的页签行；页签里还有别的问题（带框字符）就不认。
func claudeMultiTitle(line string) bool {
	m := claudeMultiTitleRE.FindStringSubmatch(line)
	return m != nil && !strings.ContainsAny(m[1], "☐☒☑"+askSubmitGlyphs)
}

var claudeApprovalOptionRE = regexp.MustCompile(`^\s*(❯)?\s*(\d)\.\s+(\S.*)$`)

// 「Tool use」确认框的选项可以没有编号（2.1.357 实拍：No 在前且默认选中）。第二组恒空，占编号的位置。
var claudeToolOptionRE = regexp.MustCompile(`^ {0,1}(❯| ) ()(\S.*)$`)

func claudePanel(screen []byte) (result claudePanelResult) {
	text := convCanonicalScreen(screen)
	lines := strings.Split(text, "\n")
	footer := len(lines) - 1
	for footer >= 0 && strings.TrimSpace(lines[footer]) == "" {
		footer--
	}
	p := claudePanelResult{regionTop: 0}
	if footer < 0 {
		return p
	}
	hint := strings.TrimSpace(lines[footer])
	switch {
	case claudeQuestionFooter(hint):
		p.kind = "question"
	case strings.HasPrefix(hint, "Esc to cancel"):
		p.kind = "approval"
	case claudeApprovalFooter(hint): // 2.1.357 实拍
		p.kind = "approval"
		// 认不全时只有光标停在带编号的选项上才交给通用菜单识别；无编号的框只收用户本人点选，不能从别的识别口漏出去。
		defer func() {
			above := strings.Join(lines[:footer], "\n")
			row, _, _ := strings.Cut(above[max(strings.LastIndex(above, "❯"), 0):], "\n")
			if !result.ok && strings.HasPrefix(row, "❯") && claudeApprovalOptionRE.MatchString(row) {
				result = claudePanelResult{}
			}
		}()
	default:
		return p
	}
	if _, input := tuiInputBox("claude-code", []byte(text)); input {
		return claudePanelResult{}
	}
	p.present = true
	start, optionStart := -1, -1
	re, style := claudeQuestionOptionRE, wire.TermMenuStyleArrow
	modern, unnumbered := false, false
	if p.kind == "question" {
		titles, multi := 0, false
		for i, line := range lines[:footer] {
			single := claudeQuestionTitleRE.MatchString(line)
			singleNew := claudeAskTitleNewRE.MatchString(line)
			tabOld := strings.HasPrefix(line, "←")
			tabNew := claudeAskTabRowNewRE.MatchString(line)
			if single || singleNew || tabOld || tabNew {
				titles++
				if start < 0 {
					start = i
					multi = !single && !singleNew
					modern = singleNew || tabNew
					if i > 0 && isHorizontalRule(lines[i-1]) {
						p.regionTop = i - 1
					}
				}
			}
		}
		if titles != 1 || start < 1 || !isHorizontalRule(lines[start-1]) {
			return p
		}
		title := lines[start]
		if multi {
			if modern {
				m := claudeAskTabRowNewRE.FindStringSubmatch(title)
				if _, ok := splitClaudeTabsNew(m[1]); !ok {
					return p
				}
			} else {
				if !claudeMultiTitle(title) {
					return p
				}
				re = claudeMultiOptionRE
				p.menu.multi = true
			}
		}
		if modern {
			if strings.ContainsAny(title, "☐☑☒") {
				return p
			}
		} else if strings.Count(text, "☐")+strings.Count(text, "☑")+strings.Count(text, "☒") != 1 || (!multi && (strings.ContainsAny(title, "←→") || askSubmitMentionRE.MatchString(title))) {
			return p
		}
		for i := start + 1; i < footer; i++ {
			if re.MatchString(lines[i]) {
				optionStart = i
				break
			}
		}
		if optionStart < 0 {
			return p
		}
		// 题干上方那条横线的宽度就是终端列宽，据此把被终端折断的行接回去（conv_question_text.go）。
		p.menu.prompt = cleanQuestionText(lines[start+1:optionStart], ansi.StringWidth(lines[start-1]))
		if strings.TrimSpace(p.menu.prompt) == "" {
			return p
		}
	} else {
		start = convApprovalTitle(lines)
		if start > 0 {
			p.regionTop = start - 1
		}
		if _, valid := convApprovalRows("claude-code", text); !valid {
			return p
		}
		question := convUniqueTitle(lines, "Do you want to proceed?")
		if question <= start {
			return p
		}
		// The question must follow the command's closing frame, not occur inside it.
		commandEnd := lastCommandBorder(lines[:question])
		if commandEnd <= start {
			return p
		}
		p.menu.approval = claudeWarningArea(lines[commandEnd+1:question], strings.TrimSpace(lines[start]) == convCommandTitle)
		p.menu.prompt = strings.TrimSpace(lines[question])
		optionStart = question + 1
		re = claudeApprovalOptionRE
		style = wire.TermMenuStyleNumbered
		if strings.TrimSpace(lines[start]) == convToolTitle {
			first := optionStart
			for first < footer && strings.TrimSpace(lines[first]) == "" {
				first++
			}
			if first < footer && !re.MatchString(lines[first]) {
				re, style, unnumbered = claudeToolOptionRE, wire.TermMenuStyleArrow, true
				p.menu.userOnly = true
			}
		}
	}
	m := p.menu
	m.style = style
	m.highlightIndex = -1
	m.regionTop = p.regionTop
	cursors, separators, labelColumn, numbered := 0, 0, 0, 0
	separatorPending := false
	chatAt, submitAt := -1, -1
	for _, line := range lines[optionStart:footer] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if isHorizontalRule(line) {
			if len(m.options) == 0 || separatorPending {
				return p
			}
			separators++
			if separators > 1 {
				return p
			}
			separatorPending = true
			continue
		}
		// 多选的 Submit 行没有编号：它占一个导航位置，但不是用户的选项。
		if m.multi && separators == 0 && submitAt < 0 && claudeSubmitRowRE.MatchString(line) {
			match := claudeSubmitRowRE.FindStringSubmatch(line)
			if match[1] == "❯" {
				cursors++
				m.highlightIndex = len(m.options)
			}
			submitAt = len(m.options)
			m.options = append(m.options, menuOpt{index: submitAt, label: "Submit", kind: wire.ConvOptionSubmit})
			continue
		}
		rowRE, checkedGroup, labelGroup := re, 0, 3
		if m.multi && separators == 0 {
			rowRE, checkedGroup, labelGroup = claudeMultiOptionRE, 3, 4
		} else if m.multi {
			rowRE = claudeQuestionOptionRE // 分隔线下面的 Chat about this 不带勾选框
		}
		match := rowRE.FindStringSubmatch(line)
		if match != nil && submitAt < 0 || match != nil && separators == 1 {
			if !unnumbered && positiveQuestionCount(match[2]) != numbered+1 || len(m.options) >= 10 {
				return p
			}
			numbered++
			index := len(m.options)
			if match[1] == "❯" {
				cursors++
				m.highlightIndex = index
			}
			key := ""
			if style == wire.TermMenuStyleNumbered {
				key = match[2]
			}
			label := strings.TrimRight(match[labelGroup], " \t")
			opt := menuOpt{index: index, key: key, label: label, freeText: isFreeTextPlaceholder(label) || label == "Chat about this"}
			if checkedGroup > 0 {
				opt.checked = match[checkedGroup] == "✔"
			}
			if separators == 1 && separatorPending {
				chatAt = index
			}
			m.options = append(m.options, opt)
			// Regex submatch offsets are byte offsets; terminal columns here are runes.
			positions := rowRE.FindStringSubmatchIndex(line)
			labelColumn = utf8.RuneCountInString(line[:positions[2*labelGroup]])
			separatorPending = false
			continue
		}
		indentation := len(line) - len(strings.TrimLeft(line, " "))
		if len(m.options) == 0 || separatorPending || indentation < labelColumn || m.options[len(m.options)-1].kind == wire.ConvOptionSubmit {
			return p
		}
		option := &m.options[len(m.options)-1]
		if p.kind == "approval" {
			option.label += " " + strings.TrimSpace(line)
			continue
		}
		if option.hint != "" {
			option.hint += "\n"
		}
		option.hint += strings.TrimSpace(line)
	}
	if len(m.options) < 2 || cursors != 1 || separatorPending {
		return p
	}
	if p.kind == "question" {
		// 位置决定种类，不看文字：自由输入行里敲进去的字会顶掉「Type something.」，那一行仍是自由输入行。
		freeAt := len(m.options) - 1
		if chatAt >= 0 {
			freeAt = chatAt - 1
		}
		if submitAt >= 0 {
			freeAt = submitAt - 1
		}
		if chatAt >= 0 {
			m.options[chatAt].kind = wire.ConvOptionChat
			m.options[chatAt].freeText = true
		}
		reviewPage := modern && len(m.options) >= 2 && m.options[len(m.options)-1].label == "Cancel" && m.options[len(m.options)-2].label == "Submit answers"
		markFree := freeAt >= 0 && freeAt < len(m.options) && (chatAt >= 0 || submitAt >= 0 || modern)
		if reviewPage {
			markFree = false
		}
		if markFree {
			m.options[freeAt].kind = wire.ConvOptionFreeText
			m.options[freeAt].freeText = true
		}
		if reviewPage {
			// 新版核对页只由提问驱动处理，普通菜单不能点选。
			p.menu = m
			return p
		}
	}
	p.menu = m
	p.ok = true
	return p
}

func convClickableMenu(m detectedMenu) detectedMenu {
	options := make([]menuOpt, 0, len(m.options))
	for _, o := range m.options {
		if !o.freeText {
			options = append(options, o)
		}
	}
	m.options = options
	return m
}

// claudeReviewRowRE 是多选提交前二次确认页（`Review your answers … 1. Submit answers / 2. Cancel`）的选项行；
// 确认页没有菜单页脚、不是一张卡，由提问驱动（conv_ask_panel.go）自己认。
var claudeReviewRowRE = regexp.MustCompile(`^(❯| ) (\d)\. (Submit answers|Cancel)$`)

func positiveQuestionCount(text string) int {
	var n int
	_, _ = fmt.Sscan(text, &n)
	if n < 1 || n > 64 {
		return 0
	}
	return n
}

func claudeAskPanelGone(screen string) bool {
	lines := strings.Split(askViewOnly(screen), "\n")
	for i, l := range lines {
		if _, ok := claudeAskFooterAt(lines, i); ok {
			return false
		}
		if i > 0 && isHorizontalRule(lines[i-1]) && (claudeAskTabRowRE.MatchString(l) || claudeAskTabRowNewRE.MatchString(l) || claudeAskTitleRE.MatchString(l) || claudeAskTitleNewRE.MatchString(l)) {
			return false
		}
	}
	return true
}

var claudeSpinnerRow = regexp.MustCompile(`^\s*[^\p{L}\p{N}\s]\s+(\p{L}[^…]*…)`)

// claudeCompactScreen 只认输入框上方的状态行。
func claudeCompactScreen(screen string) convproj.CompactScreen {
	rows := strings.Split(screen, "\n")
	start, _, ok := inputBoxRows("claude-code", rows)
	if !ok {
		return convproj.CompactScreenUnknown
	}
	for i := start - 2; i >= 0; i-- {
		row := strings.TrimSpace(rows[i])
		if row == "" || strings.HasPrefix(row, "⎿") {
			continue
		}
		match := claudeSpinnerRow.FindStringSubmatch(row)
		if match == nil {
			return convproj.CompactScreenUnknown
		}
		if strings.EqualFold(match[1], "compacting conversation…") {
			return convproj.CompactScreenCompacting
		}
		return convproj.CompactScreenOther
	}
	return convproj.CompactScreenUnknown
}

// The native Chat row can resolve the same question as either declined or
// clarify. Both are record-confirmed withdrawals; cancelled/answered/vanished
// screens are not evidence that this dismissal succeeded.
func claudeQuestionDismissed(item wire.ConvItem) bool {
	return item.State == wire.ConvWaitWithdrawn && (item.Answer == wire.ConvAnswerDeclined || item.Answer == wire.ConvAnswerClarify)
}

// dismissClaudeQuestion is called by delivery with deliveryMu held. It never
// interprets a vanished screen as success: the native record must confirm the withdrawal.
func dismissClaudeQuestion(ps *ptySession) error {
	if ps == nil || ps.convVendor != convproj.VendorClaude || ps.sup == nil || ps.convProj == nil {
		return errors.New("question dismissal unavailable")
	}
	ps.convMu.Lock()
	card := ps.ask
	if card == nil {
		ps.convMu.Unlock()
		return errors.New("question dismissal unavailable")
	}
	menuID := card.menuID
	driver := card.dismissDriver
	ps.convMu.Unlock()
	if driver != nil {
		// AnswerConv owns the menu lock; each native key takes its own input
		// epoch. Its request and replay result remain authoritative.
		return driver.discuss()
	}
	deadline := time.Now().Add(3 * time.Second)
	// The driver's key writes acquire the input epoch themselves. Holding it
	// around AnswerConv would deadlock at the first native Chat-row key.
	result := ps.AnswerConv(wire.ConvAnswer{SessionID: ps.sessionID, WaitID: menuID, RequestID: newUUID(), Discuss: true})
	if result.Result != wire.ConvAnswerApplied {
		return errors.New("question dismissal failed: " + result.Reason)
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if item, ok := ps.convProj.QuestionItem(menuID); ok && claudeQuestionDismissed(item) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errors.New("question dismissal not confirmed")
		}
		<-ticker.C
	}
}
