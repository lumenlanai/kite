package daemon

// tui_input_box.go —— 从终端画面上认出各家的输入框（读屏）。
//
// 用到它的：Claude Code / OpenCode 的送达事务（term_deliver_tx.go），以及仍在读屏的切模型、提问卡与
// 权限菜单。codex 的消息送达走官方接口（codex_proto_deliver.go），不经过这里；codex 的识别只留给
// 仍在读屏的切模型（term_switch_model.go）与提问作答。

import (
	"slices"
	"strings"
	"unicode/utf8"
)

type composerFrame uint8

const (
	frameNone composerFrame = iota
	frameRules
	frameBox
	frameStatusEditor
	frameGutter
)

type composerReady struct {
	glyphs               []string
	frame                composerFrame
	startupMarkers       []string
	placeholders         []string
	placeholderSGR       string
	cursorSuffix         string
	topRulePrefix        string
	gutter               string
	footers              []string
	previousLinePrefixes []string
}

func (r composerReady) isPlaceholder(raw []byte, line int, body string) bool {
	if !slices.Contains(r.placeholders, strings.TrimSpace(body)) {
		return false
	}
	rawLine := strings.Split(string(raw), "\n")[line]
	_, painted, found := strings.Cut(rawLine, r.placeholderSGR)
	return found && strings.TrimSpace(string(stripANSI([]byte(painted)))) == strings.TrimSpace(body)
}

func composerGlyph(text string, glyphs []string) string {
	for _, glyph := range glyphs {
		if strings.HasPrefix(text, glyph) {
			return glyph
		}
	}
	return ""
}

// tuiInputBox 取输入框里的文字（去掉全部空白后的一行）。ok=false 表示这家智能体的屏幕认不出输入框
// （没登记的 vendor、停在菜单上、布局变了）——调用方据此如实回报「无法确认」，绝不猜。
func tuiInputBox(vendor string, raw []byte) (string, bool) {
	ready := ttySpecFor(vendor).composerReady
	switch ready.frame {
	case frameBox:
		return openCodeInputBox(raw)
	case frameStatusEditor:
		return statusEditorInputBox(raw)
	case frameGutter:
		return gutterInputBox(raw, ready)
	case frameNone, frameRules:
	}
	if len(ready.glyphs) == 0 {
		return "", false
	}
	codexComposer := carrierFor(vendor) == carrierCodexProto
	var prompt string
	lines := splitVisibleLines(stripMemberPlaceholder(vendor, raw))
	if codexComposer {
		if box, ok := codexScrolledInput(lines); ok {
			return box, true
		}
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1].text) == "" {
		lines = lines[:len(lines)-1]
	}
	// 不设行数窗口：快照是整块可见屏幕，窄终端里一段长正文自己就能折成二十几行，固定窗口会把输入框那一行挤出去、
	// 误报 no_echo。从最下面往上找第一行带提示符的（Claude 还要求它在横线下面），输入框总是最靠下的那个。
	at := -1
	for i := len(lines) - 1; i >= 0; i-- {
		text := strings.TrimSpace(lines[i].text)
		if prompt = composerGlyph(text, ready.glyphs); prompt == "" {
			continue
		}
		if len(ready.previousLinePrefixes) > 0 &&
			(i == 0 || composerGlyph(strings.TrimSpace(lines[i-1].text), ready.previousLinePrefixes) == "") {
			continue
		}
		// Claude 的输入框总在一条横线下面；别处的「❯ …」是转录里回显的已发消息，不是输入框。
		if ready.frame == frameRules {
			if i == 0 {
				continue
			}
			top := strings.TrimSpace(lines[i-1].text)
			labeledRule := ready.topRulePrefix != "" && strings.HasPrefix(top, ready.topRulePrefix) && strings.HasSuffix(top, "─")
			if !isHorizontalRule(top) && !labeledRule {
				continue
			}
		}
		// 而且它下面还有一条闭合的横线。键入「/」之后输入框下方弹出的命令菜单，首项「❯ /compact …」紧贴在下横线后面，
		// 上面同样是一条横线——没有下面这条闭合横线才能把它和真正的输入框分开（否则菜单项被当成输入框，内容对不上）。
		if ready.frame == frameRules && !ruleBelow(lines, i) {
			continue
		}
		at = i
		break
	}
	if at < 0 {
		return "", false
	}
	if codexComposer {
		first := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[at].text), prompt))
		if strings.HasPrefix(first, "1.") && at+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[at+1].text), "2.") {
			return "", false
		}
		if !strings.Contains(first, "Ask Codex to do anything") && !codexFooterBelow(lines, at) {
			return "", false
		}
	}
	var box strings.Builder
	box.WriteString(strings.TrimPrefix(strings.TrimSpace(lines[at].text), prompt))
	end := len(lines) - 1
	if codexComposer {
		end = codexInputEnd(lines, at)
	}
	for j := at + 1; j <= end; j++ {
		text := strings.TrimSpace(lines[j].text)
		if strings.HasPrefix(text, "─") || strings.HasPrefix(text, "╰") {
			break
		}
		box.WriteString(text)
	}
	body := strings.TrimSuffix(box.String(), ready.cursorSuffix)
	if ready.isPlaceholder(raw, at, body) {
		return "", true
	}
	return squeezeSpaces(body), true
}

// The editor has no prompt glyph. Its closing rule sits above the working
// directory and context usage footer, which distinguish it from a menu.
func statusEditorInputBox(raw []byte) (string, bool) {
	lines := splitVisibleLines(raw)
	last := len(lines) - 1
	for last >= 0 && strings.TrimSpace(lines[last].text) == "" {
		last--
	}
	if last < 4 || !isHorizontalRule(lines[last-2].text) {
		return "", false
	}
	status := lines[last].text
	if !strings.Contains(status, "%/") && !strings.Contains(status, "?/") {
		return "", false
	}
	bottom := last - 2
	for top := bottom - 2; top >= 0; top-- {
		if !isHorizontalRule(lines[top].text) {
			continue
		}
		var draft strings.Builder
		for _, line := range lines[top+1 : bottom] {
			draft.WriteString(line.text)
		}
		return squeezeSpaces(draft.String()), true
	}
	return "", false
}

func gutterInputBox(raw []byte, ready composerReady) (string, bool) {
	lines := splitVisibleLines(raw)
	footer := len(lines) - 1
	for footer >= 0 && strings.TrimSpace(lines[footer].text) == "" {
		footer--
	}
	if footer < 0 || !slices.ContainsFunc(ready.footers, func(prefix string) bool {
		return strings.HasPrefix(strings.TrimSpace(lines[footer].text), prefix)
	}) {
		return "", false
	}
	last := footer - 1
	for last >= 0 && strings.TrimSpace(lines[last].text) == "" {
		last--
	}
	first := last
	for first >= 0 && strings.HasPrefix(strings.TrimSpace(lines[first].text), ready.gutter) {
		first--
	}
	if first < 0 || first == last {
		return "", false
	}
	line := strings.TrimSpace(lines[first].text)
	glyph := composerGlyph(line, ready.glyphs)
	if glyph == "" {
		return "", false
	}
	var continuation strings.Builder
	for i := first + 1; i <= last; i++ {
		continuation.WriteString(strings.TrimPrefix(strings.TrimSpace(lines[i].text), ready.gutter))
	}
	body := strings.TrimSpace(strings.TrimPrefix(line, glyph))
	// A draft may match the hint text, so only discard the hint in its distinct style.
	if strings.TrimSpace(continuation.String()) == "" && ready.isPlaceholder(raw, first, body) {
		return "", true
	}
	return squeezeSpaces(body + continuation.String()), true
}

// codexFooterBelow 只认紧贴在屏底的页脚：页脚起点在提示行之下，且从页脚到屏底最多 codexFooterMaxRows 行、
// 没有一行是转录。Codex 把自动审批的警告画进转录、行首也是「⚠」；改尺寸后屏底没有输入框时，
// 屏顶固定显示的用户原话（同样以「›」开头）加上转录里这一行，曾被认成「输入框 + 页脚」。
func codexFooterBelow(lines []visLine, at int) bool {
	footer := codexFooterStart(lines)
	if footer <= at {
		return false
	}
	rows := 0
	for _, l := range lines[footer:] {
		text := strings.TrimSpace(l.text)
		if text == "" {
			continue
		}
		if rows++; rows > codexFooterMaxRows || codexTranscriptRow(text) {
			return false
		}
	}
	return true
}

// 页脚最多四行：状态行可在提示行之上至多三行（见 codexFooterStart）。
const codexFooterMaxRows = 4

// codexTranscriptRow 认转录条目的行首记号：条目「•」、工具输出「└」、中断「■」、拒绝或超时「✗」、排队「↳」、提示「›」。
func codexTranscriptRow(text string) bool {
	for _, mark := range []string{"•", "└", "■", "✗", "↳", "›"} {
		if strings.HasPrefix(text, mark) {
			return true
		}
	}
	return false
}

func codexInputEnd(lines []visLine, at int) int {
	footer := codexFooterStart(lines)
	if footer < 0 || footer <= at {
		return at
	}
	end := footer - 1
	for end > at && strings.TrimSpace(lines[end].text) == "" {
		end--
	}
	return end
}

// The scroll indicator belongs to the first visible input row. Restrict the
// search to the rows directly above the footer, and never borrow an older ›
// from the transcript when the prompt itself has scrolled out of view.
func codexScrolledBounds(lines []visLine) (int, int, bool) {
	footer := codexFooterStart(lines)
	if footer < 0 {
		return 0, 0, false
	}
	end := footer - 1
	for end >= 0 && strings.TrimSpace(lines[end].text) == "" {
		end--
	}
	for i := end; i >= 0 && i >= end-40; i-- {
		line := strings.TrimSpace(lines[i].text)
		if strings.HasSuffix(line, "↑") {
			return i, end, true
		}
		if strings.HasPrefix(line, "›") {
			break
		}
	}
	return 0, 0, false
}

// The native prompt and the scroll marker can share the first visible row.
// Remove UI chrome only there; subsequent rows remain message content.
func codexInputFirstLine(line string, scrolled bool) string {
	line = strings.TrimSpace(strings.TrimPrefix(line, "›"))
	if scrolled {
		line = strings.TrimSpace(strings.TrimSuffix(line, "↑"))
	}
	return line
}

func codexScrolledInput(lines []visLine) (string, bool) {
	start, end, ok := codexScrolledBounds(lines)
	if !ok {
		return "", false
	}
	var box strings.Builder
	for i := start; i <= end; i++ {
		line := strings.TrimSpace(lines[i].text)
		if i == start {
			line = codexInputFirstLine(line, true)
		}
		box.WriteString(line)
	}
	visible := squeezeSpaces(box.String())
	return visible, visible != ""
}

// deliveryInputBox 读这家终端输入框里现在的内容（只有认得出输入框的家才有意义）。
func (s *ptySession) deliveryInputBox(vendor string) (string, bool) {
	raw := s.inputScreen()
	box, ok := tuiInputBox(vendor, raw)
	if !ok && s.shellEcho.Load() && carrierFor(vendor) == carrierClaudeTx {
		box, ok = tuiShellInputBox(raw)
	}
	// 输入框文字会进锁日志与送达账本：命中密钥就当认不出，这些字不进任何留存（只读检查，这里不是出口）。
	if box != "" && secretEgressActive() {
		if _, n := secretEgressGuard().TextIn(s.sessionID, []byte(box)); n > 0 {
			return "", false
		}
	}
	return box, ok
}

// A startup marker can block input even while the composer is already visible.
// 标记与屏幕都转小写再比；输入框就绪过（composerSeen）之后，信任类标记只是历史文字，不再算数。
func startingUp(vendor string, raw []byte, composerSeen bool) bool {
	markers := ttySpecFor(vendor).composerReady.startupMarkers
	if len(markers) == 0 {
		return false
	}
	screen := strings.ToLower(string(stripANSI(raw)))
	for _, marker := range markers {
		if composerSeen && isTrustMarker(marker) {
			continue
		}
		if strings.Contains(screen, strings.ToLower(marker)) {
			return true
		}
	}
	return false
}

func (s *ptySession) startingUpNow(vendor string) bool {
	return startingUp(vendor, s.screenRaw(), s.composerSeenReady.Load())
}

// inputCursorAfter 数输入框里光标后面还有几个字符（切模型放回草稿后用 ← 复位）。
// 取自屏幕模型的光标位置；模型不可用或光标不在输入框里就当作在末尾（0）。
// 「[Image #k]」占位在 TUI 里是一个字符，换行也算一个。
func (s *ptySession) inputCursorAfter(vendor string) int {
	s.emuMu.Lock()
	defer s.emuMu.Unlock()
	if s.emu == nil {
		return 0
	}
	w, h := s.emu.Width(), s.emu.Height()
	rows := make([]string, h)
	colRune := make([][]int, h) // 每行：列号 → 该行第几个 rune
	for y := 0; y < h; y++ {
		var b strings.Builder
		cr := make([]int, w+1)
		n := 0
		for x := 0; x < w; x++ {
			cr[x] = n
			if c := s.emu.CellAt(x, y); c != nil && c.Content != "" {
				b.WriteString(c.Content)
				n += utf8.RuneCountInString(c.Content)
			} else if c == nil || c.Width != 0 {
				b.WriteByte(' ')
				n++
			}
		}
		cr[w] = n
		rows[y] = b.String()
		colRune[y] = cr
	}
	start, end, ok := inputBoxRows(vendor, rows)
	if !ok {
		return 0
	}
	cur := s.emu.CursorPosition()
	if cur.Y < start || cur.Y > end {
		return 0
	}
	count := 0
	for y := cur.Y; y <= end; y++ {
		runes := []rune(rows[y])
		seg := runes
		if y == cur.Y {
			from := min(colRune[y][min(cur.X, w)], len(runes))
			seg = runes[from:]
		}
		line := strings.TrimRight(string(seg), " ")
		if y > cur.Y {
			line = strings.TrimLeft(line, " ")
			count++ // 行与行之间的换行
		}
		count += utf8.RuneCountInString(imagePlaceholderAt.ReplaceAllString(line, "x"))
	}
	return count
}

// inputBoxRows 在整屏文本行里找输入框占的行区间 [start,end]，判据与 tuiInputBox 一致。
func inputBoxRows(vendor string, rows []string) (start, end int, ok bool) {
	ready := ttySpecFor(vendor).composerReady
	glyphs := ready.glyphs
	if len(glyphs) == 0 {
		glyphs = []string{"❯"}
	}
	codexComposer := carrierFor(vendor) == carrierCodexProto
	lines := make([]visLine, len(rows))
	for i, r := range rows {
		lines[i] = visLine{text: strings.TrimRight(r, " \t")}
	}
	if codexComposer {
		if start, end, ok := codexScrolledBounds(lines); ok {
			return start, end, true
		}
	}
	at := -1
	for i := len(lines) - 1; i >= 0; i-- {
		text := strings.TrimSpace(lines[i].text)
		if composerGlyph(text, glyphs) == "" {
			continue
		}
		if ready.frame == frameRules && (i == 0 || !isHorizontalRule(lines[i-1].text) || !ruleBelow(lines, i)) {
			continue
		}
		at = i
		break
	}
	if at < 0 {
		return 0, 0, false
	}
	if codexComposer {
		return at, codexInputEnd(lines, at), true
	}
	end = at
	for j := at + 1; j < len(lines); j++ {
		text := strings.TrimSpace(lines[j].text)
		if strings.HasPrefix(text, "─") || strings.HasPrefix(text, "╰") {
			break
		}
		end = j
	}
	return at, end, true
}
