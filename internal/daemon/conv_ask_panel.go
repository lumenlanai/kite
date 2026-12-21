package daemon

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/mattn/go-runewidth"

	"github.com/lumenlanai/kite/wire"
)

// ── 提问面板的结构解析（只给驱动做送达校验，不给卡提供内容）─────────────────────────
//
// 卡上的题目和选项只来自钩子与会话记录（I1）。屏幕在这里只回答一个问题：「此刻终端停在这一组问题的第几页、
// 光标在哪一行、各行勾没勾」，驱动每按一个键前后各读一次来核对（I2）。
// 解析按结构（页签行、题干、编号行、Next / Submit 行、分隔线、Chat 行、页脚）判定，不按 CLI 版本号白名单（I7）：
// 认不出的形态返回 ok=false，调用方一律走兜底，不试探着按。

type askRow struct {
	n       int // 屏上的编号；Next / Submit 行没有
	label   string
	hint    string // 这一行下面说明行拼起来的 askNorm 结果（只由 Claude 解析填，Codex / OpenCode 不填）
	checked bool
	kind    string // askRowOption / askRowFree / askRowNext / askRowSubmit / askRowChat / askRowNone
}

const (
	askRowOption = "option"
	askRowFree   = "free"
	askRowNext   = "next"
	askRowSubmit = "submit"
	askRowChat   = "chat"
	askRowNone   = "none" // Codex 的「None of the above」
)

type askTab struct {
	header string
	done   bool
	active bool
}

type askReviewItem struct{ question, answer string }

type askReview struct {
	items           []askReviewItem
	submitCursor    bool
	cancelCursor    bool
	hasSubmitCancel bool
	modern          bool
}

// askPanel 是屏幕上一页提问的结构。
type askPanel struct {
	tabs      []askTab // Claude 的页签行（单题单选没有）
	activeTab int      // 当前激活页签下标；-1 认不出，-2 不唯一
	title     string   // 没有页签行时的单题标题
	prompt    string   // 去掉全部空白后的题干，用来和 questions[] 做规范化比较
	multi     bool
	modern    bool // 新版面板（2.1.353 起的题头行 / 页签行写法）
	preview   bool
	rows      []askRow // 屏幕自上而下的顺序 = 方向键导航的顺序
	cursor    int      // rows 里光标所在的行，-1 = 没有
	review    *askReview

	// topCut：面板顶部（页签行 / 标题与题干开头）不在屏上，prompt 只是题面尾段。
	topCut bool
}

// askSubmitGlyphs 是 Submit 前那颗勾的两种字形：真机 2.1.309 / 2.1.310 录到的是 ✔（U+2714），
// 用户截图里见到 ✓（U+2713）。两种都认，别的字形不放开。
const askSubmitGlyphs = "✔✓"

var (
	claudeAskTabRowRE     = regexp.MustCompile(`^←  (.+)  [` + askSubmitGlyphs + `] Submit  →$`)
	claudeAskTabRowNewRE  = regexp.MustCompile(`^  Ask  (.+)   Submit$`)
	askSubmitMentionRE    = regexp.MustCompile(`[` + askSubmitGlyphs + `] Submit`)
	claudeAskTitleRE      = regexp.MustCompile(`^ [☐☑☒] (\S.*)$`)
	claudeAskTitleNewRE   = regexp.MustCompile(`^  Ask · (\S.*)$`)
	claudeAskOptionRE     = regexp.MustCompile(`^(?:  )?(❯| ) (\d{1,2})\.(?: (.*))?$`) // 预览左栏放不下时标签整段折到下一行，编号行只剩「  2.」
	claudeAskMultiRowRE   = regexp.MustCompile(`^\[([ ✔])\] (.*)$`)
	claudeAskAdvanceRE    = regexp.MustCompile(`^(?:  )?(❯| ) +(Next|Submit)$`)
	claudeAskReviewQRE    = regexp.MustCompile(`^● (\S.*)$`)
	claudeAskReviewARE    = regexp.MustCompile(`^→ ?(.*)$`)
	claudeAskTabItemRE    = regexp.MustCompile(`([☐☒☑]) `)
	claudeReviewSummaryRE = regexp.MustCompile(`^  ([^:]+):  (.*)$`)
	claudeReviewRowNewRE  = regexp.MustCompile(`^(?:  )?(❯| ) (\d)\. (Submit answers|Cancel)$`)
)

// askNorm 去掉全部空白：折行、全角空格、对齐用的空格都不影响比较。
func askNorm(s string) string {
	var b strings.Builder
	for _, r := range s {
		if !unicode.IsSpace(r) && r != ' ' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// askSame 比较屏幕上的一段文字和记录里的全文：规范化后相等，或屏幕上是被截断（… 结尾）的前缀。
func askSame(screen, full string) bool {
	a, b := askNorm(screen), askNorm(full)
	if a == b {
		return true
	}
	if strings.HasSuffix(a, "…") {
		return strings.HasPrefix(b, strings.TrimSuffix(a, "…"))
	}
	return false
}

// askHeaderSame tolerates a sufficiently long displayed prefix. The page
// question and every option have already been matched independently.
func askHeaderSame(screen, full string) bool {
	if askSame(screen, full) {
		return true
	}
	a, b := askNorm(screen), askNorm(full)
	return len([]rune(a)) >= 8 && len(a) < len(b) && strings.HasPrefix(b, a)
}

func claudeAskFooter(hint string) bool {
	if strings.HasPrefix(hint, "Enter to select · ") && strings.HasSuffix(hint, "Esc to cancel") && strings.Contains(hint, "to navigate") {
		return true
	}
	return strings.HasPrefix(hint, "↑/↓ to navigate · ") && strings.HasSuffix(hint, "esc to cancel") &&
		(strings.Contains(hint, "enter to select") || strings.Contains(hint, "enter to submit") ||
			strings.Contains(hint, "enter to confirm") || strings.Contains(hint, "space to toggle"))
}

// claudeAskFooterAt joins the trailing, contiguous footer lines. Its start is
// also the exclusive lower bound of the panel content, even when the terminal
// wraps the hint. Blank lines and panel structure cannot become footer text.
func claudeAskFooterAt(lines []string, last int) (start int, ok bool) {
	if last < 0 || last >= len(lines) {
		return -1, false
	}
	for last >= 0 && strings.TrimSpace(lines[last]) == "" {
		last--
	}
	hint := ""
	for start = last; start >= 0; start-- {
		line := strings.TrimSpace(lines[start])
		if line == "" || strings.HasPrefix(line, "│") || isHorizontalRule(line) ||
			claudeAskOptionRE.MatchString(lines[start]) || claudeAskAdvanceRE.MatchString(lines[start]) ||
			claudeAskTabRowRE.MatchString(lines[start]) || claudeAskTabRowNewRE.MatchString(lines[start]) ||
			claudeAskTitleRE.MatchString(lines[start]) || claudeAskTitleNewRE.MatchString(lines[start]) {
			break
		}
		hint = strings.TrimSpace(line + " " + hint)
		if claudeAskFooter(hint) {
			return start, true
		}
	}
	return -1, false
}

// splitClaudeTabs 把页签行里的各页签拆开：`☒ 范围  ☐ 模块  ☐ 排期`。
func splitClaudeTabs(inner string) ([]askTab, bool) {
	idx := claudeAskTabItemRE.FindAllStringSubmatchIndex(inner, -1)
	if len(idx) == 0 || idx[0][0] != 0 {
		return nil, false
	}
	var tabs []askTab
	for k, m := range idx {
		end := len(inner)
		if k+1 < len(idx) {
			end = idx[k+1][0]
			// 下一个框字符前必须是两个空格，否则它是页签名里自带的字符
			if !strings.HasSuffix(inner[:end], "  ") {
				continue
			}
			end -= 2
		}
		raw := inner[m[1]:end]
		active := strings.Contains(raw, askActiveOpen) || strings.Contains(raw, askActiveClose)
		header := strings.TrimSpace(askStripActiveMarks(raw))
		if header == "" {
			return nil, false
		}
		tabs = append(tabs, askTab{header: header, done: inner[m[2]:m[3]] != "☐", active: active})
	}
	return tabs, len(tabs) > 0
}

func askStripActiveMarks(s string) string {
	return strings.NewReplacer(askActiveOpen, "", askActiveClose, "").Replace(s)
}

func splitClaudeTabsNew(inner string) ([]askTab, bool) {
	parts := strings.Split(inner, "   ")
	if len(parts) == 0 {
		return nil, false
	}
	var tabs []askTab
	for _, part := range parts {
		part = strings.TrimSpace(part)
		active := strings.Contains(part, askActiveOpen) || strings.Contains(part, askActiveClose)
		part = strings.TrimSpace(askStripActiveMarks(part))
		done := false
		for _, glyph := range askSubmitGlyphs {
			if strings.HasSuffix(part, " "+string(glyph)) {
				part = strings.TrimSpace(strings.TrimSuffix(part, " "+string(glyph)))
				done = true
				break
			}
		}
		if part == "" || strings.ContainsAny(part, "☐☒☑") {
			return nil, false
		}
		tabs = append(tabs, askTab{header: part, done: done, active: active})
	}
	return tabs, len(tabs) > 0
}

func claudeTabActiveIndex(tabs []askTab) int {
	active := -1
	for i, t := range tabs {
		if !t.active {
			continue
		}
		if active >= 0 {
			return -2
		}
		active = i
	}
	return active
}

// parseClaudeAsk 解析 Claude Code 的提问页（含多题分页和提交前的核对页）。
func parseClaudeAsk(screen string) (askPanel, bool) {
	lines := strings.Split(askWholeScreen(screen), "\n")
	anchor := claudeAskAnchor(lines)
	// 页签行不在屏上的核对页只在可见视口里认：滚进历史的旧核对页不能让面板显得还在。
	view := strings.Split(askViewOnly(screen), "\n")
	if p, ok := parseClaudeReviewNoTabs(view, claudeAskAnchor(view)); ok {
		return p, true
	}
	if anchor < 0 {
		return parseClaudeAskTopCut(lines)
	}
	p := askPanel{cursor: -1, activeTab: -1}
	modern := false
	switch {
	case claudeAskTabRowRE.MatchString(lines[anchor]):
		m := claudeAskTabRowRE.FindStringSubmatch(lines[anchor])
		tabs, ok := splitClaudeTabs(m[1])
		if !ok {
			return askPanel{}, false
		}
		p.tabs = tabs
	case claudeAskTabRowNewRE.MatchString(lines[anchor]):
		m := claudeAskTabRowNewRE.FindStringSubmatch(lines[anchor])
		tabs, ok := splitClaudeTabsNew(m[1])
		if !ok {
			return askPanel{}, false
		}
		p.tabs = tabs
		modern = true
	case claudeAskTitleRE.MatchString(lines[anchor]):
		p.title = strings.TrimSpace(claudeAskTitleRE.FindStringSubmatch(lines[anchor])[1])
	case claudeAskTitleNewRE.MatchString(lines[anchor]):
		p.title = strings.TrimSpace(claudeAskTitleNewRE.FindStringSubmatch(lines[anchor])[1])
		modern = true
	default:
		return askPanel{}, false
	}
	p.activeTab = claudeTabActiveIndex(p.tabs)
	next := anchor + 1
	for next < len(lines) && strings.TrimSpace(lines[next]) == "" {
		next++
	}
	if next < len(lines) && strings.TrimSpace(lines[next]) == "Review your answers" && len(p.tabs) > 0 {
		return parseClaudeReview(p, lines[next+1:])
	}
	footer, ok := claudeAskFooterAt(lines, len(lines)-1)
	if !ok || footer <= anchor {
		return askPanel{}, false
	}
	if modern && len(p.tabs) > 0 {
		if reviewed, ok := parseClaudeReviewModern(p, lines, anchor+1, footer); ok {
			return reviewed, true
		}
	}
	var promptLines []string
	i := anchor + 1
	for ; i < footer; i++ {
		if claudeAskOptionRE.MatchString(lines[i]) {
			break
		}
		promptLines = append(promptLines, lines[i])
	}
	// Claude may draw a vertical frame at the start of each question line.
	// It is presentation, not part of the question supplied by the hook.
	for n, line := range promptLines {
		if modern {
			line = strings.TrimPrefix(line, "  ")
			line = strings.TrimPrefix(line, "│ ")
		}
		promptLines[n] = strings.TrimPrefix(line, "│")
	}
	p.prompt = askNorm(strings.Join(promptLines, ""))
	if p.prompt == "" || i >= footer {
		return askPanel{}, false
	}
	if !parseClaudeAskRows(&p, lines, i, footer, modern) {
		return askPanel{}, false
	}
	p.modern = modern
	return p, true
}

// claudeAskAnchor 取最靠下的那处锚点（页签行或单题标题）：带上历史行后，上面可能还留着已经交出的旧面板的上半截。
// 是不是一个完整、确定的面板，由调用方的页脚与逐行结构校验把关。
// 分隔线刚好被截掉时，第一行非空行本身就是锚点（这条不占「最靠下」的优先级）。
func claudeAskAnchor(lines []string) int {
	first := 0
	for first < len(lines) && strings.TrimSpace(lines[first]) == "" {
		first++
	}
	anchor := -1
	for i, line := range lines {
		if !(i > 0 && isHorizontalRule(lines[i-1])) && i != first {
			continue
		}
		if claudeAskTabRowRE.MatchString(line) || claudeAskTabRowNewRE.MatchString(line) ||
			claudeAskTitleRE.MatchString(line) || claudeAskTitleNewRE.MatchString(line) {
			anchor = i
		}
	}
	return anchor
}

// parseClaudeAskTopCut 认「顶部（页签行 / 标题与题干开头）已经滚出屏幕」的 Claude 提问面板。
// 页脚、竖框、题面尾段与编号行以下的结构逐项对上才认；题面和选项的逐字核对留给 pageMatches
// （I1、I3、T1–T4）。多题时「只对得上一道题」也由 topCutMatches 保证。
func parseClaudeAskTopCut(lines []string) (askPanel, bool) {
	footer, ok := claudeAskFooterAt(lines, len(lines)-1)
	if !ok {
		return askPanel{}, false
	}
	first := 0
	for first < footer && strings.TrimSpace(lines[first]) == "" {
		first++
	}
	if first >= footer {
		return askPanel{}, false
	}
	modern := strings.HasPrefix(lines[first], "  ")
	if !modern && !strings.HasPrefix(lines[first], "│") {
		return askPanel{}, false
	}
	numbered := -1
	for i := first; i < footer; i++ {
		if claudeAskOptionRE.MatchString(lines[i]) {
			numbered = i
			break
		}
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		if modern && !strings.HasPrefix(lines[i], "  ") {
			return askPanel{}, false
		}
		if !modern && !strings.HasPrefix(lines[i], "│") {
			return askPanel{}, false
		}
	}
	if numbered < 0 {
		return askPanel{}, false
	}
	var promptLines []string
	for _, line := range lines[first:numbered] {
		if modern {
			line = strings.TrimPrefix(line, "  ")
			line = strings.TrimPrefix(line, "│ ")
		}
		promptLines = append(promptLines, strings.TrimPrefix(line, "│"))
	}
	p := askPanel{cursor: -1, activeTab: -1, topCut: true}
	p.prompt = askNorm(strings.Join(promptLines, ""))
	if p.prompt == "" {
		return askPanel{}, false
	}
	if !parseClaudeAskRows(&p, lines, numbered, footer, modern) {
		return askPanel{}, false
	}
	return p, true
}

// parseClaudeAskRows 校验第一个编号行到页脚之间的结构：编号行、说明行、Next / Submit 行、
// 唯一一条分隔线、Chat 行、光标、自由填写行。原路径与缺顶解析共用这一套（T4）。
// 说明行会把自己的 askNorm 追加上一个选项行的 hint（T6 用）。
func parseClaudeAskRows(p *askPanel, lines []string, from, footer int, modern bool) bool {
	if column := claudePreviewColumn(lines, from, footer); column >= 0 {
		lines = append([]string(nil), lines...)
		for i := from; i < footer && !(strings.HasPrefix(lines[i], "─") && isHorizontalRule(lines[i])); i++ {
			width, end := 0, len(lines[i])
			for pos, r := range lines[i] {
				if width >= column || width+runewidth.RuneWidth(r) > column {
					end = pos
					break
				}
				width += runewidth.RuneWidth(r)
			}
			lines[i] = strings.TrimRight(lines[i][:end], " ")
		}
		p.preview = true
	}
	chatCursor := false
	if p.preview {
		for i := from; i < footer; i++ {
			if strings.HasPrefix(lines[i], "❯") && strings.TrimSpace(strings.TrimPrefix(lines[i], "❯")) == "Chat about this" {
				chatCursor = true
			}
		}
	}
	separators := 0
	cursors := 0
	for i := from; i < footer; i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			continue
		}
		if isHorizontalRule(line) {
			if modern {
				return false
			}
			separators++
			if separators > 1 || len(p.rows) == 0 {
				return false
			}
			continue
		}
		if p.preview && separators == 1 && (strings.HasPrefix(line, "❯") || strings.HasPrefix(line, " ")) && strings.TrimSpace(strings.TrimPrefix(line, "❯")) == "Chat about this" {
			if chatCursor {
				cursors++
				p.cursor = len(p.rows)
			}
			p.rows = append(p.rows, askRow{kind: askRowChat, label: "Chat about this"})
			continue
		}
		if m := claudeAskAdvanceRE.FindStringSubmatch(line); m != nil && (!modern || lastContentLine(lines, i, footer)) {
			if separators > 0 {
				return false
			}
			if m[1] == "❯" && !chatCursor {
				cursors++
				p.cursor = len(p.rows)
			}
			kind := askRowNext
			if m[2] == "Submit" {
				kind = askRowSubmit
			}
			p.rows = append(p.rows, askRow{kind: kind, label: m[2]})
			continue
		}
		if m := claudeAskOptionRE.FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[2])
			if n != numberedRows(p.rows)+1 {
				return false
			}
			label, checked := m[3], false
			if mm := claudeAskMultiRowRE.FindStringSubmatch(label); mm != nil && separators == 0 && !modern {
				if len(p.rows) == 0 {
					p.multi = true
				}
				checked = mm[1] == "✔"
				label = mm[2]
			} else if p.multi && separators == 0 {
				return false // 多选里每个编号行都带勾选框
			}
			if m[1] == "❯" && !chatCursor {
				cursors++
				p.cursor = len(p.rows)
			}
			kind := askRowOption
			if separators == 1 {
				kind = askRowChat
			}
			p.rows = append(p.rows, askRow{n: n, label: strings.TrimRight(label, " \t"), checked: checked, kind: kind})
			continue
		}
		// 选项说明：缩进比编号行深，挂在上一行下面
		if len(p.rows) == 0 || separators > 0 || !strings.HasPrefix(line, "   ") {
			return false
		}
		row := &p.rows[len(p.rows)-1]
		if p.preview && row.kind == askRowOption {
			// Preview descriptions live in the right pane; indented left-pane
			// text continues the option label, just as in numbered menus.
			row.label = strings.TrimSpace(row.label + " " + strings.TrimSpace(line))
		} else {
			row.hint += askNorm(line)
		}
	}
	if cursors != 1 {
		return false
	}
	if modern {
		return finishModernRows(p, separators)
	}
	if separators != 1 {
		return false
	}
	// 位置决定种类：分隔线下的是 Chat；Next / Submit 行前一行、或（没有 Next / Submit 时）分隔线前最后一个编号行是自由填写。
	chat := len(p.rows) - 1
	if p.rows[chat].kind != askRowChat {
		return false
	}
	advance := -1
	for k, r := range p.rows {
		if r.kind == askRowNext || r.kind == askRowSubmit {
			advance = k
		}
	}
	if p.multi != (advance >= 0) {
		return false
	}
	if p.preview {
		return !p.multi && chat >= 1
	}
	free := chat - 1
	if advance >= 0 {
		if advance != chat-1 {
			return false
		}
		free = advance - 1
	}
	if free < 1 || p.rows[free].kind != askRowOption {
		return false
	}
	p.rows[free].kind = askRowFree
	return true
}

// finishModernRows 收尾新版面板的行。编号行的标签先保留原文；只有末行是独立的 Next / Submit、
// 且所有编号行（含自由填写行）都带勾选框，才算多选：统一剥掉框、取勾选态。
// 末行是 Next / Submit 而框不齐，是结构不完整，不认；没有 Next / Submit 的是单选，标签保持原文。
func finishModernRows(p *askPanel, separators int) bool {
	last := len(p.rows) - 1
	if last >= 1 && (p.rows[last].kind == askRowNext || p.rows[last].kind == askRowSubmit) {
		last--
		for k := 0; k <= last; k++ {
			if claudeAskMultiRowRE.FindStringSubmatch(p.rows[k].label) == nil {
				return false
			}
		}
		for k := 0; k <= last; k++ {
			mm := claudeAskMultiRowRE.FindStringSubmatch(p.rows[k].label)
			p.rows[k].checked, p.rows[k].label = mm[1] == "✔", strings.TrimRight(mm[2], " \t")
		}
		p.multi = true
	}
	if separators != 0 || len(p.rows) < 2 || p.rows[last].kind != askRowOption || p.rows[last].label == "" {
		return false
	}
	p.rows[last].kind = askRowFree
	return true
}

// lastContentLine：第 i 行到页脚之间再没有别的非空行。新版多选的 Next / Submit 行是面板的最后一行，
// 不在最后时同样的字是选项说明里碰巧写的。
func lastContentLine(lines []string, i, footer int) bool {
	for k := i + 1; k < footer; k++ {
		if strings.TrimSpace(lines[k]) != "" {
			return false
		}
	}
	return true
}

func claudePreviewColumn(lines []string, from, footer int) int {
	if from >= footer || footer >= len(lines) || !strings.Contains(lines[footer], " · n to add notes · ") || !claudeAskOptionRE.MatchString(lines[from]) {
		return -1
	}
	pos := strings.Index(lines[from], "┌")
	if pos < 0 {
		return -1
	}
	return runewidth.StringWidth(lines[from][:pos])
}

func numberedRows(rows []askRow) int {
	n := 0
	for _, r := range rows {
		if r.n > 0 {
			n++
		}
	}
	return n
}

// parseClaudeReviewNoTabs 认「页签行不在屏上」的核对页：核对页比视口高时，Claude 从「Review your answers」那一行
// 画起，页签行既不在视口里也不在历史里（2.1.322，80×24 实录）。以标题行为锚点，下面必须是完整的核对结构
// （逐题 ● / →、Ready to submit your answers?、1. Submit answers / 2. Cancel）才认；取最靠下的标题行，
// 且它必须在最后一处页签行 / 标题锚点之后——锚点紧跟着标题的照旧走带页签的路径，锚点在它之后说明核对页已是历史。
// 认出的核对页没有页签，题数只能靠核对项数核对（submitReview）。
func parseClaudeReviewNoTabs(lines []string, anchor int) (askPanel, bool) {
	title := -1
	for i := len(lines) - 1; i > anchor; i-- {
		if strings.TrimSpace(lines[i]) == "Review your answers" {
			title = i
			break
		}
	}
	if title < 0 {
		return askPanel{}, false
	}
	if anchor >= 0 {
		next := anchor + 1
		for next < len(lines) && strings.TrimSpace(lines[next]) == "" {
			next++
		}
		if next == title {
			return askPanel{}, false
		}
	}
	return parseClaudeReview(askPanel{cursor: -1}, lines[title+1:])
}

// parseClaudeReview 解析提交前的核对页（`Review your answers … 1. Submit answers / 2. Cancel`）。
func reviewLine(line string) string {
	return strings.TrimLeft(strings.TrimPrefix(strings.TrimSpace(line), "│"), " \t")
}

func parseClaudeReview(p askPanel, rest []string) (askPanel, bool) {
	r := &askReview{}
	var cur *askReviewItem
	ready := false
	answer := false
	for _, line := range rest {
		t := strings.TrimSpace(line)
		content := reviewLine(line)
		// Newer Claude versions omit the Ready prompt before the submit row.
		if !ready {
			if m := claudeReviewRowRE.FindStringSubmatch(line); m != nil && m[3] == "Submit answers" {
				ready = true
			}
		}
		switch {
		case content == "":
		case claudeAskReviewQRE.MatchString(content) && !ready:
			m := claudeAskReviewQRE.FindStringSubmatch(content)
			r.items = append(r.items, askReviewItem{question: m[1]})
			cur = &r.items[len(r.items)-1]
			answer = false
		case claudeAskReviewARE.MatchString(content) && !ready && cur != nil:
			cur.answer = claudeAskReviewARE.FindStringSubmatch(content)[1]
			answer = true
		case t == "Ready to submit your answers?":
			ready = true
		case ready:
			m := claudeReviewRowRE.FindStringSubmatch(line)
			if m == nil {
				return askPanel{}, false
			}
			switch m[3] {
			case "Submit answers":
				r.submitCursor = m[1] == "❯" && m[2] == "1"
			case "Cancel":
				r.cancelCursor = m[1] == "❯" && m[2] == "2"
				r.hasSubmitCancel = true
			}
		case cur != nil && !ready:
			if answer {
				cur.answer += content
			} else {
				cur.question += content
			}
		default:
			return askPanel{}, false
		}
	}
	if !ready || !r.hasSubmitCancel || r.submitCursor == r.cancelCursor {
		return askPanel{}, false
	}
	p.review = r
	return p, true
}

// parseClaudeReviewModern 解析新版提交页：页签行下方是逐题摘要（页签短名 + 答案），
// 再往下是编号的 Submit answers / Cancel 两行和页脚。不做版本判断，按这组结构逐行认。
func parseClaudeReviewModern(p askPanel, lines []string, from, footer int) (askPanel, bool) {
	r := &askReview{modern: true}
	rows := false
	submitRow := false
	for i := from; i < footer; i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			continue
		}
		if m := claudeReviewRowNewRE.FindStringSubmatch(line); m != nil {
			rows = true
			switch m[3] {
			case "Submit answers":
				if m[2] != "1" {
					return askPanel{}, false
				}
				submitRow = true
				r.submitCursor = m[1] == "❯"
			case "Cancel":
				if m[2] != "2" {
					return askPanel{}, false
				}
				r.cancelCursor = m[1] == "❯"
				r.hasSubmitCancel = true
			}
			continue
		}
		if rows {
			return askPanel{}, false
		}
		if m := claudeReviewSummaryRE.FindStringSubmatch(line); m != nil {
			r.items = append(r.items, askReviewItem{question: strings.TrimSpace(m[1]), answer: strings.TrimSpace(m[2])})
			continue
		}
		if len(r.items) > 0 && strings.HasPrefix(line, "   ") {
			r.items[len(r.items)-1].answer += strings.TrimSpace(line)
			continue
		}
		return askPanel{}, false
	}
	if len(r.items) == 0 || !rows || !submitRow || !r.hasSubmitCancel || r.submitCursor == r.cancelCursor {
		return askPanel{}, false
	}
	p.review = r
	return p, true
}

// ── 与记录里的题面比对 ───────────────────────────────────────────────────────────

// pageMatches：这一页屏幕是不是 questions[i] 那一页。题干、选项名规范化后逐项对上，页签序列对上 questions[].header。
func (p askPanel) pageMatches(vendor string, qs []wire.ConvQuestion, i int) bool {
	if i < 0 || i >= len(qs) || p.review != nil {
		return false
	}
	q := qs[i]
	form := agentRows[vendor].tty.askPanel
	if form != nil && form.previewNotFree && p.preview == q.Free {
		return false
	}
	if p.topCut {
		return p.topCutMatches(qs, i)
	}
	if !askSame(p.prompt, q.Text) || p.multi != q.Multi {
		return false
	}
	opts := 0
	for _, r := range p.rows {
		if r.kind == askRowOption {
			if opts >= len(q.Options) || !askSame(r.label, q.Options[opts].Label) {
				return false
			}
			opts++
		}
	}
	if opts != len(q.Options) {
		return false
	}
	if form != nil && form.singleQuestion {
		return len(qs) == 1 && i == 0 && !q.Multi
	}
	if len(qs) == 1 && (!q.Multi || len(p.tabs) == 0) {
		return len(p.tabs) == 0 && askHeaderSame(p.title, q.Header)
	}
	if len(p.tabs) != len(qs) {
		return false
	}
	for k, t := range p.tabs {
		if !askHeaderSame(t.header, qs[k].Header) {
			return false
		}
	}
	return p.activeTab == i
}

// topCutMatches：缺顶的这一页是不是 questions[i] 那一页。内容对上，且别的题都没有同样对上（T8）——
// 缺顶时题头不在屏上，只能靠「只对得上一道题」来定位。
func (p askPanel) topCutMatches(qs []wire.ConvQuestion, i int) bool {
	if !p.topCutContent(qs[i]) {
		return false
	}
	for j := range qs {
		if j != i && p.topCutContent(qs[j]) {
			return false
		}
	}
	return true
}

// topCutContent：缺顶的一页与一道题的内容是否对得上：题面尾段、全部选项名、全部选项说明、单选 / 多选（T3、T5–T7）。
func (p askPanel) topCutContent(q wire.ConvQuestion) bool {
	if p.prompt == "" || !strings.HasSuffix(askNorm(q.Text), p.prompt) || p.multi != q.Multi {
		return false
	}
	opts := 0
	for _, r := range p.rows {
		if r.kind != askRowOption {
			continue
		}
		if opts >= len(q.Options) || !askSame(r.label, q.Options[opts].Label) || !askSame(r.hint, q.Options[opts].Hint) {
			return false
		}
		opts++
	}
	return opts == len(q.Options)
}

// firstRow 取某种行在 rows 里的下标。
func (p askPanel) rowOf(kind string) int {
	for k, r := range p.rows {
		if r.kind == kind {
			return k
		}
	}
	return -1
}

// optionRow 是第 k 个普通选项在 rows 里的下标（普通选项在最前面，下标相同）。
func (p askPanel) optionRow(k int) int {
	n := 0
	for idx, r := range p.rows {
		if r.kind == askRowOption {
			if n == k {
				return idx
			}
			n++
		}
	}
	return -1
}
