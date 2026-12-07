package daemon

import (
	"strings"
	"unicode/utf8"
)

// claudeInputView 读 Claude 输入框此刻露出来的正文：下边框是屏上最后一条横线，上边框是它上面最近的一条横线；
// 上边框不在屏上（框顶被挤出屏幕）时从屏顶算起，此时 clipped=true，且屏顶第一行必须有字、整块里不能出现提示符。
// 边框带滚动提示（框内滚动，框顶那行提示符被滚走）也按 clipped 读，从边框下一行算起。
func claudeInputView(raw []byte, rows int) (visible string, n int, clipped, ok bool) {
	lines := splitVisibleLines(stripMemberPlaceholder("claude-code", raw))
	if rows > 0 && len(lines) > rows {
		lines = lines[len(lines)-rows:] // 只看当前屏：快照前面带着主屏的回滚历史
	}
	if len(lines) > 0 {
		lines[0].text = strings.TrimPrefix(lines[0].text, "\x18") // 快照开头的 CAN 属于前导，不是屏顶的字
	}
	bottom := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if isHorizontalRule(lines[i].text) || claudeScrolledRule(lines[i].text) {
			bottom = i
			break
		}
	}
	if bottom <= 0 {
		return "", 0, false, false
	}
	top, scrolled := -1, false
	for i := bottom - 1; i >= 0; i-- {
		if isHorizontalRule(lines[i].text) || claudeScrolledRule(lines[i].text) {
			top, scrolled = i, claudeScrolledRule(lines[i].text)
			break
		}
	}
	first := top + 1
	if first >= bottom {
		return "", 0, false, false
	}
	clipped = top < 0 || scrolled
	var b strings.Builder
	for i := first; i < bottom; i++ {
		text := strings.TrimSpace(lines[i].text)
		if i == first && !clipped {
			if !strings.HasPrefix(text, "❯") {
				return "", 0, false, false
			}
			text = strings.TrimPrefix(text, "❯")
		} else if strings.HasPrefix(text, "❯") {
			return "", 0, false, false
		}
		if clipped && i == first && text == "" {
			return "", 0, false, false
		}
		b.WriteString(text)
	}
	return squeezeSpaces(b.String()), bottom - first, clipped, true
}

// claudeClippedEcho：此刻输入框露出来的是 want 的一段被滚走开头的后缀（三条判据见上）。返回露出来的那段。
func claudeClippedEcho(raw []byte, rows int, want string) (string, bool) {
	visible, n, _, ok := claudeInputView(raw, rows)
	if !ok || visible == want || n < claudeClippedMinRows || utf8.RuneCountInString(visible) < claudeClippedMinRunes {
		return "", false
	}
	return visible, strings.HasSuffix(want, visible)
}

// tuiShellInputBox 读 Claude 处在命令模式（bash 模式）时的输入框：提示符是「!」而不是「❯」，其余布局相同
// （上下各一条横线）。回的是含「!」的整段（去掉全部空白），与送达的正文 "!命令" 逐字可比。
// 只在用户命令的送达事务里用（ptySession.shellEcho）：别处的输入框认不出命令模式，认不出就等，一个字节不写。
func tuiShellInputBox(raw []byte) (string, bool) {
	lines := splitVisibleLines(stripMemberPlaceholder("claude-code", raw))
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1].text) == "" {
		lines = lines[:len(lines)-1]
	}
	for i := len(lines) - 1; i > 0; i-- {
		text := strings.TrimSpace(lines[i].text)
		// 与常规输入框同一组判据：在一条横线下面、下面还有一条闭合的横线；转录里回显的「! 命令」两边没有这对横线。
		if !strings.HasPrefix(text, "!") || !isHorizontalRule(lines[i-1].text) || !ruleBelow(lines, i) {
			continue
		}
		var box strings.Builder
		box.WriteString(text)
		for j := i + 1; j < len(lines); j++ {
			next := strings.TrimSpace(lines[j].text)
			if strings.HasPrefix(next, "─") || strings.HasPrefix(next, "╰") {
				break
			}
			box.WriteString(next)
		}
		return squeezeSpaces(box.String()), true
	}
	return "", false
}

// tuiShellEchoVisible matches a command in the transcript above Claude's normal input box.
func tuiShellEchoVisible(raw []byte, text string) bool {
	lines := splitVisibleLines(stripMemberPlaceholder("claude-code", raw))
	want := strings.TrimPrefix(squeezeSpaces(strings.TrimSpace(text)), "!")
	if want == "" {
		return false
	}
	for i := len(lines) - 1; i > 0; i-- {
		if !strings.HasPrefix(strings.TrimSpace(lines[i].text), "❯") ||
			!isHorizontalRule(lines[i-1].text) || !ruleBelow(lines, i) {
			continue
		}
		for j := i - 2; j >= 0; j-- {
			line := squeezeSpaces(strings.TrimSpace(lines[j].text))
			if echo, ok := strings.CutPrefix(line, "!"); ok && echo == want {
				return true
			}
		}
		break
	}
	return false
}
