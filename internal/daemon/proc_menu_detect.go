package daemon

import (
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

// ── CLI 选项菜单只读旁路探测────────────────────────────────────────────────────────
//
// 转向真 TUI 后，三家 agent 的选项菜单（claude 计划模式 / AskUserQuestion / 权限确认）全以裸 ANSI
// 渲进 PTY，daemon 不解析。本文件**只读**地从已有的 PTY 输出字节（scrollback ring 尾）里识别结构化
// 菜单 → 上报 term.menu 帧 → web 渲大号 chips（移动端点选远比戳箭头准）。
//
// TUI 菜单是选项的唯一来源，网页按钮只辅助输入。置信度不足时
// 一律不报（错 chips 比没有更危险）；③ 识别失败回落 M1 虚拟键条，诚实可用。当前 Claude/Kimi
// 登记可靠探测器；其余无可靠契约的 vendor 留 nil → 无探测、回落键条。

// menuDetectTailBytes 是探测器消费的 ring 尾窗口（只读拷贝，不另起旁路读 PTY）。
const menuDetectTailBytes = 8 * 1024

// menuDetectFn 是某 vendor 的真 TUI 菜单旁路探测器：只读 ring 尾字节、识别结构化选项菜单。
type menuDetectFn func(tail []byte) (detectedMenu, bool)

// menuOpt 探测到的一个菜单项（index=0 基序号；key=可直接按下跳选的字符，编号菜单 "1".."9"、箭头菜单 ""；label=去 ANSI 文案）。
type menuOpt struct {
	index    int
	key      string
	label    string
	hint     string
	freeText bool
	// kind：wire.ConvOptionFreeText / Chat / Submit，普通选项为空。freeText 是它的旧口径（含 codex 按文字认出的几种）。
	kind    string
	checked bool // 多选：当前是否已勾上
	// userOnly：这一项只收用户本人点选（切到自动档的选项）。终端菜单帧不带它。
	userOnly bool
}

// detectedMenu 是探测器的结构化结果（daemon 内部态；emit/校验时映射成 wire.TermMenu）。
type detectedMenu struct {
	style          string // wire.TermMenuStyleNumbered | wire.TermMenuStyleArrow
	prompt         string
	options        []menuOpt
	regionTop      int  // native panel start in the visible screen
	highlightIndex int  // arrow 风格当前高亮项；numbered/未知 = -1
	multi          bool // 单问题多选：选项带勾选框，末尾有 Submit 行
	// userOnly：无编号的工具确认框，只收用户本人在对话卡上的点选。终端菜单帧不带可点项。
	userOnly bool
	// approval：命令审批框；普通提问与其他菜单为 nil。
	approval *menuApproval
}

// 编号菜单行：可选高亮标记（❯ / >）+ 1~2 位数字 + . 或 ) + 空格 + 非空文案。
// 数字被 .) 锚定，故高亮标记接受 ❯/> 均安全（与裸 > 提示符不混淆）。
// 可滚动的长菜单在可见窗首尾项前画 ↑ / ↓ 表示「上 / 下还有」，它们也是选项行（此前不认，
// 带 ↓ 的那一项把整列截断：真机 /model 菜单 8 个可见项只认出 7 个）。
var numberedMenuRe = regexp.MustCompile(`^\s*([❯>↓↑])?\s*(\d{1,2})[.)]\s+(\S.*?)\s*$`)

// Kimi Code 官方 pi-tui 的两类等待面板：
//   - approval：`▶ 1. Approve once` / `  2. ...`，底部固定 `↑/↓ select … ↵ confirm`；
//   - question：`→ [1] label` / `[2] ...`，底部固定 `↑↓ select … esc cancel`。
//
// 数字键在 Kimi 中会立即确认；不能复用 Kite 编号菜单的「数字+回车」（会多送一次回车）。因此解析为
// arrow 风格，按 ▶/→ 钉当前高亮，web 点选只发送方向键 + 单次回车。单看编号行极易撞普通输出，
// detectKimiMenu 还要求整块官方 header + hint + 上下边框同时存在。
var (
	kimiApprovalOptionRe = regexp.MustCompile(`^\s*(?:(▶)\s*)?(\d{1,2})[.)]\s+(\S.*?)\s*$`)
	kimiQuestionOptionRe = regexp.MustCompile(`^\s*(?:(→)\s*)?\[(\d{1,2})\]\s+(\S.*?)\s*$`)
)

// csiOrOscRe 粗剥 ANSI：CSI（ESC [ ... 终止字节）/ OSC（ESC ] ... BEL 或 ST）/ 其它单字符 ESC 序列。
var csiOrOscRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// visLine 是一条 ANSI 剥离后的可视行（text=可读文本，highlighted=该行含反显 SGR(7m)）。
type visLine struct {
	text        string
	highlighted bool
}

// stripANSI 去掉一段字节里的 ANSI 控制序列，返回可读文本。
func stripANSI(b []byte) string {
	return csiOrOscRe.ReplaceAllString(string(b), "")
}

// hasReverseVideo 报告一段原始字节里是否出现反显 SGR（CSI ... 7 ... m）——claude 也用反显标高亮行。
func hasReverseVideo(raw []byte) bool {
	s := string(raw)
	for {
		i := strings.Index(s, "\x1b[")
		if i < 0 {
			return false
		}
		j := i + 2
		for j < len(s) && (s[j] == ';' || s[j] == '?' || (s[j] >= '0' && s[j] <= '9')) {
			j++
		}
		if j < len(s) && s[j] == 'm' {
			for _, p := range strings.Split(s[i+2:j], ";") {
				if p == "7" {
					return true
				}
			}
		}
		s = s[i+2:]
	}
}

// splitVisibleLines 把 tail 拆成可视行：按 \n 切；每段若含 \r（光标回车重写，如 spinner）取最后一次
// 写入（last-write-wins）；ANSI 剥离 + 反显高亮标记。
func splitVisibleLines(tail []byte) []visLine {
	segs := strings.Split(string(tail), "\n")
	out := make([]visLine, 0, len(segs))
	for _, seg := range segs {
		// 行尾的 \r 是 CRLF 的一半，不是「回车后覆写」：先去掉，再取最后一次覆写后的内容。
		// 快照改由屏幕模型渲染后每行都以 \r\n 结尾，不先去掉的话每一行都被截成空串，
		// 菜单识别对所有菜单都失效（实验场真机门实撞：Claude 的引导菜单停在屏上，列表里没有 waiting）。
		raw := strings.TrimRight(seg, "\r")
		if i := strings.LastIndex(raw, "\r"); i >= 0 {
			raw = raw[i+1:]
		}
		out = append(out, visLine{
			text:        strings.TrimRight(stripANSI([]byte(raw)), " \t"),
			highlighted: hasReverseVideo([]byte(raw)),
		})
	}
	return out
}

// hasControlRunes 报告字符串含控制字符（< 0x20 或 DEL）——去 ANSI 后仍含控制字符 = 解析不干净，不报。
func hasControlRunes(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// detectClaudeMenu 从 ring 尾字节里保守识别 claude 的结构化选项菜单（纯函数、可单测）。
// 先试编号风格（最稳）、再试箭头高亮风格；置信门任一不满足即返回 (_, false)（红线 ③ 识别不出不报）。
func detectClaudeMenu(tail []byte) (m detectedMenu, ok bool) {
	p := claudePanel(tail)
	defer func() {
		if p.kind != "question" { // 提问的选项是智能体自己写的，不是换权限
			markUserOnlyOptions(m)
		}
	}()
	if p.present {
		// 多选的勾选 / 提交不是「点一下就答」的选项，不进按钮式菜单（对话页的提问卡自己处理多选）。
		if p.menu.multi {
			return detectedMenu{}, false
		}
		return convClickableMenu(p.menu), p.ok
	}
	lines := splitVisibleLines(tail)
	m, ok = detectNumbered(lines)
	if !ok {
		m, ok = detectArrow(lines)
	}
	// 确认框的页脚在、框却没认全（被收起、无标题）：仍是命令审批，风险认不出。
	text := strings.TrimRight(convCanonicalScreen(tail), " \n")
	if ok && claudeApprovalFooter(strings.TrimSpace(text[strings.LastIndexByte(text, '\n')+1:])) {
		m.approval = &menuApproval{risk: wire.ApprovalRiskUnknown}
	}
	return m, ok
}

// detectClaudeMenuFull 是给智能体与作答流程看的完整菜单：提问面板里的自由输入行、Chat 行、多选与提交行都在，
// 各行带 kind / 勾选态。旧式按钮（网页按钮条、手机键条）仍用 detectClaudeMenu，只认「点一下就答」的普通项。
func detectClaudeMenuFull(tail []byte) (detectedMenu, bool) {
	if p := claudePanel(tail); p.present {
		if p.kind != "question" {
			markUserOnlyOptions(p.menu)
		}
		return p.menu, p.ok
	}
	return detectClaudeMenu(tail)
}

// claudeAutoModeOptionRE 认「同意并切到自动档」那一项（命令框与方案确认框的两种写法）。
// Yes 之后只许接连接词和固定短语再到切换动词，不跨过「don't ask again for: …」去匹配命令正文。
var claudeAutoModeOptionRE = regexp.MustCompile(`(?i)^yes,?\s+(?:(?:and|clear context and)\s+)?(?:(?:switch to|use|enable|enter|turn on)\s+)?auto[- ]?mode\b`)

// offeredMenuOptions 是终端菜单帧里可点的项与高亮位：只收本人点选的框或项不带，高亮正好停在那一项上记 -1。
func offeredMenuOptions(m detectedMenu) ([]wire.TermMenuOption, int) {
	offered, highlight := []wire.TermMenuOption{}, m.highlightIndex
	for _, o := range m.options {
		if m.userOnly || o.userOnly {
			if o.index == highlight {
				highlight = -1
			}
			continue
		}
		widens := m.approval != nil && approvalWidensRE.MatchString(o.label)
		offered = append(offered, wire.TermMenuOption{Index: o.index, Key: o.key, Label: o.label, Kind: o.kind, Checked: o.checked, Widens: widens})
	}
	if m.userOnly {
		highlight = -1
	}
	return offered, highlight
}

// markUserOnlyOptions：智能体换权限只能申请、本人同意才换，这一项不能由它代选。
func markUserOnlyOptions(m detectedMenu) {
	for i := range m.options {
		m.options[i].userOnly = claudeAutoModeOptionRE.MatchString(m.options[i].label)
	}
}

// detectKimiMenu 保守识别 Kimi Code 官方 ApprovalPanelComponent / QuestionDialogComponent。
// 解析只接受固定 UI 结构，不从 agent 自然语言里的问句或编号列表猜 blocked；未知版本/残缺刷新 fail-closed。
func detectKimiMenu(tail []byte) (detectedMenu, bool) {
	lines := splitVisibleLines(tail)
	if len(lines) < 6 {
		return detectedMenu{}, false
	}
	borderCount := 0
	approvalHint, questionHint := false, false
	approvalHeader, questionHeader := "", false
	questionPrompt := ""
	for _, line := range lines {
		text := strings.TrimSpace(line.text)
		if strings.Contains(text, "────") {
			borderCount++
		}
		if strings.Contains(text, "↑/↓ select") && strings.Contains(text, "↵ confirm") {
			approvalHint = true
		}
		if strings.Contains(text, "↑↓ select") && strings.Contains(text, "esc cancel") {
			questionHint = true
		}
		trimmedHeader := strings.TrimSpace(strings.TrimPrefix(text, "▶"))
		if isKimiApprovalHeader(trimmedHeader) {
			approvalHeader = trimmedHeader
		}
		if text == "question" {
			questionHeader = true
		}
		if strings.HasPrefix(text, "?") && len(strings.TrimSpace(strings.TrimPrefix(text, "?"))) > 0 {
			questionPrompt = strings.TrimSpace(strings.TrimPrefix(text, "?"))
		}
	}
	if borderCount < 2 {
		return detectedMenu{}, false
	}
	switch {
	case approvalHint && approvalHeader != "":
		m, ok := collectKimiNumbered(lines, kimiApprovalOptionRe, approvalHeader)
		m.approval = &menuApproval{risk: wire.ApprovalRiskNormal} // Kimi 的审批没有警示区
		return m, ok
	case questionHint && questionHeader && questionPrompt != "":
		return collectKimiNumbered(lines, kimiQuestionOptionRe, questionPrompt)
	default:
		return detectedMenu{}, false
	}
}

func isKimiApprovalHeader(text string) bool {
	switch text {
	case "Run this command?", "Write this file?", "Apply these edits?", "Stop this task?", "Ready to build with this plan?":
		return true
	default:
		return strings.HasPrefix(text, "Approve ") && strings.HasSuffix(text, "?") && len(text) > len("Approve ?")
	}
}

func collectKimiNumbered(lines []visLine, re *regexp.Regexp, prompt string) (detectedMenu, bool) {
	options := make([]menuOpt, 0, 4)
	highlight := -1
	for _, line := range lines {
		match := re.FindStringSubmatch(line.text)
		if match == nil {
			continue
		}
		num, err := strconv.Atoi(match[2])
		label := strings.TrimSpace(match[3])
		if err != nil || num != len(options)+1 || label == "" || hasControlRunes(label) || num > 9 {
			return detectedMenu{}, false
		}
		if match[1] != "" {
			if highlight >= 0 {
				return detectedMenu{}, false
			}
			highlight = num - 1
		}
		options = append(options, menuOpt{index: num - 1, label: label})
	}
	if len(options) < 2 || len(options) > 9 || highlight < 0 {
		return detectedMenu{}, false
	}
	return detectedMenu{
		style: wire.TermMenuStyleArrow, prompt: prompt, options: options, highlightIndex: highlight,
	}, true
}

// detectNumbered 找尾部连续的编号选项块（行号连续、编号 1..n 递增无缺口、2≤n≤9、label 干净）。
//
// 🔴 光有「编号连续」不够：智能体回答里的「1. … 2. …」也满足，于是它干着活、列表里却显示
// 「等你」（2026-10-02 生产实拍，夹具 testdata/claude_f18_*）。编号菜单还必须：
//   - 块内**恰有一行**带选择光标（❯ 或反色高亮）——真菜单的光标只停在一项上，正文列表一行都没有；
//   - 屏幕状态不与「在等选择」矛盾（claudeScreenContradictsMenu：下方有空闲输入框 / 屏底在工作）。
func detectNumbered(lines []visLine) (detectedMenu, bool) {
	type item struct {
		lineIdx int
		lastIdx int // last line of the option, including wrapped continuation lines
		num     int
		label   string
		col     int // display column where the label starts
		cursor  bool
	}
	var items []item
	for i, ln := range lines {
		m := numberedMenuRe.FindStringSubmatchIndex(ln.text)
		if m == nil {
			continue
		}
		num, err := strconv.Atoi(ln.text[m[4]:m[5]])
		if err != nil {
			continue
		}
		cursor := m[2] >= 0 && ln.text[m[2]:m[3]] == "❯"
		items = append(items, item{lineIdx: i, lastIdx: i, num: num, label: strings.TrimSpace(ln.text[m[6]:m[7]]),
			col: utf8.RuneCountInString(ln.text[:m[6]]), cursor: cursor || ln.highlighted})
	}
	if len(items) < 2 {
		return detectedMenu{}, false
	}
	// A long option wraps onto lines indented to (at least) its label column, e.g.
	// Claude's "2. Yes, and always allow access to" + "   <long workspace path> from this project".
	// Such lines belong to the option above; anything else (blank, hint, prose) ends the option.
	for k := range items {
		limit := len(lines)
		if k+1 < len(items) {
			limit = items[k+1].lineIdx
		}
		for j := items[k].lineIdx + 1; j < limit; j++ {
			text := lines[j].text
			trimmed := strings.TrimLeft(text, " ")
			indent := utf8.RuneCountInString(text) - utf8.RuneCountInString(trimmed)
			if trimmed == "" || indent < items[k].col || lines[j].highlighted {
				break
			}
			items[k].label += " " + strings.TrimSpace(trimmed)
			items[k].lastIdx = j
		}
	}
	// 取最靠底部、行号连续（续行算在所属选项内）的一段。
	end := len(items) - 1
	start := end
	for start > 0 && items[start-1].lastIdx == items[start].lineIdx-1 {
		start--
	}
	run := items[start : end+1]
	if len(run) < 2 || len(run) > 9 {
		return detectedMenu{}, false
	}
	opts := make([]menuOpt, 0, len(run))
	cursors := 0
	for k, it := range run {
		if it.num != k+1 { // 编号须 1,2,3… 连续无缺口
			return detectedMenu{}, false
		}
		if it.label == "" || hasControlRunes(it.label) {
			return detectedMenu{}, false
		}
		if it.cursor {
			cursors++
		}
		opts = append(opts, menuOpt{index: k, key: strconv.Itoa(it.num), label: it.label})
	}
	if cursors != 1 {
		return detectedMenu{}, false
	}
	if claudeScreenContradictsMenu(lines, run[0].lineIdx, run[len(run)-1].lastIdx) {
		return detectedMenu{}, false
	}
	return detectedMenu{
		style:          wire.TermMenuStyleNumbered,
		prompt:         promptAbove(lines, run[0].lineIdx, false),
		options:        opts,
		highlightIndex: -1, // 编号风格按数字跳选、不算方向键步数
	}, true
}

// detectArrow 找箭头高亮菜单：全 tail 恰有一个 ❯ 高亮行作锚，向上下扩展相邻的缩进选项行（非编号、非空），
// 块长 2..9。多个/零个高亮 → 不报（红线 ③ 定位不到恰一高亮即不报）。
func detectArrow(lines []visLine) (detectedMenu, bool) {
	anchor := -1
	markers := 0
	for i, ln := range lines {
		if _, _, isMarker, ok := classifyArrowLine(ln.text); ok && isMarker {
			markers++
			anchor = i
		}
	}
	if markers != 1 {
		return detectedMenu{}, false
	}
	start, end := anchor, anchor
	for start > 0 {
		if _, _, isMarker, ok := classifyArrowLine(lines[start-1].text); ok && !isMarker {
			start--
		} else {
			break
		}
	}
	for end < len(lines)-1 {
		if _, _, isMarker, ok := classifyArrowLine(lines[end+1].text); ok && !isMarker {
			end++
		} else {
			break
		}
	}
	if end-start+1 < 2 || end-start+1 > 9 {
		return detectedMenu{}, false
	}
	opts := make([]menuOpt, 0, end-start+1)
	hi := -1
	for i := start; i <= end; i++ {
		label, _, isMarker, _ := classifyArrowLine(lines[i].text)
		if label == "" || hasControlRunes(label) {
			return detectedMenu{}, false
		}
		idx := i - start
		opts = append(opts, menuOpt{index: idx, key: "", label: label})
		if isMarker {
			hi = idx
		}
	}
	if hi < 0 {
		return detectedMenu{}, false
	}
	// 与编号菜单同一道屏幕状态门：记录里回显的用户输入「❯ 第一行 / 续行」同样长得像
	// 一个箭头菜单，编号那条路收紧之后，它会从这里漏出来。
	if claudeScreenContradictsMenu(lines, start, end) {
		return detectedMenu{}, false
	}
	return detectedMenu{
		style:          wire.TermMenuStyleArrow,
		prompt:         promptAbove(lines, start, true),
		options:        opts,
		highlightIndex: hi,
	}, true
}

// classifyArrowLine 把一条可视行分类为箭头菜单选项行：
//   - 高亮行：去前导空格后以 ❯ 开头（claude 真实光标 glyph，唯一接受的高亮标记——裸 > 在终端里太常见，
//     收紧防误报）。返回 isMarker=true。
//   - 普通行：以 ≥1 空格缩进 + 非空文本（缩进过滤顶格 prose）。返回 isMarker=false。
//
// 编号行（numberedMenuRe 命中）一律不归箭头（防缺号断档的编号菜单被误读成箭头），ok=false。
func classifyArrowLine(text string) (label string, indent int, isMarker bool, ok bool) {
	if text == "" {
		return "", 0, false, false
	}
	if numberedMenuRe.MatchString(text) {
		return "", 0, false, false
	}
	r := []rune(text)
	i := 0
	for i < len(r) && r[i] == ' ' {
		i++
	}
	if i >= len(r) {
		return "", 0, false, false
	}
	if r[i] == '❯' {
		j := i + 1
		for j < len(r) && r[j] == ' ' {
			j++
		}
		if j >= len(r) {
			return "", 0, false, false
		}
		return strings.TrimSpace(string(r[j:])), i, true, true
	}
	if i < 1 { // 顶格非标记行 = prose，不收
		return "", 0, false, false
	}
	return strings.TrimSpace(string(r[i:])), i, false, true
}

// promptAbove 取选项块上方最近一行非空、非选项、可读的文本作 prompt（best-effort，无则空）。
//
// skipIndented 只给箭头菜单用：箭头菜单的选项就是缩进行，上方的缩进行可能是同一块的选项。编号菜单的选项
// 有编号时，上方的缩进行就是问句。Claude 的编号菜单中，问句通常缩进一两格，
// 于是取到的是更上面的随便哪一行正文（它会进「等你」的摘要）。
func promptAbove(lines []visLine, blockStart int, skipIndented bool) string {
	for i := blockStart - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i].text)
		if t == "" {
			continue
		}
		if numberedMenuRe.MatchString(lines[i].text) {
			continue
		}
		if _, _, _, ok := classifyArrowLine(lines[i].text); ok && skipIndented {
			continue
		}
		if isBoxDrawingLine(t) { // 纯框线不是提示语（Claude 的菜单上方常隔一条分隔线）
			continue
		}
		if hasControlRunes(t) {
			return ""
		}
		return t
	}
	return ""
}

// isBoxDrawingLine 判一行是否只由框线与块状字符（U+2500–U+259F）与空白组成。
func isBoxDrawingLine(s string) bool {
	seen := false
	for _, r := range s {
		switch {
		case r >= 0x2500 && r <= 0x259f: // 框线 + 块状横线（Claude 菜单上沿用 ▔）
			seen = true
		case r == ' ' || r == '\t' || r == 0xa0:
		default:
			return false
		}
	}
	return seen
}

// ── 屏幕状态门 ─────────────────────────────────────────────────────────────────────────
//
// 一块长得像菜单的行，屏幕的其余部分可能明说「这时候没人在等选择」。Claude Code 的屏底结构是固定的：
//
//	──────────          ← 输入框上沿
//	❯ <用户正在打的字>  ← 输入框
//	──────────          ← 输入框下沿
//	  ⏵⏵ … · esc to interrupt   ← 状态行；智能体在干活时带「esc to interrupt」
//
// 权限确认与提问选择器出现时**替换**掉输入框；只有少数对话框（如引导菜单）贴在输入框正上方。
// 所以：块下方出现输入框、且两者之间夹着别的内容 → 块在记录里，不是此刻的菜单；块下方的屏底带着
// 「esc to interrupt」→ 智能体正在干活，没在等选择；块本身就是输入框（❯ 行紧贴一条上沿）→ 那是用户
// 正在打的字。

// Claude 2.1.303 omits the old interrupt footer. Its live spinner keeps a
// stable glyph + activity + ellipsis shape; completed turns use past-tense
// text without an ellipsis. Match structure, not the rotating verb or counters.
var claudeWorkingSpinner = regexp.MustCompile(`^[·✢✳✶✻✽*]\s+[A-Za-z][A-Za-z-]*ing…(?:\s+\([^\r\n]*\))?$`)

func claudeWorkingLine(text string) bool {
	text = strings.TrimSpace(text)
	return strings.Contains(strings.ToLower(text), "esc to interrupt") || claudeWorkingSpinner.MatchString(text)
}

// claudeInputReady 检查最后一个输入框及其上下的工作标志。输入框可能占多行。
func claudeInputReady(lines []visLine) bool {
	for prompt := len(lines) - 1; prompt > 0; prompt-- {
		if !isInputPromptLine(lines, prompt) {
			continue
		}
		for _, line := range lines[prompt:] {
			if claudeWorkingLine(line.text) {
				return false
			}
		}
		seen := 0
		for i := prompt - 2; i >= 0 && seen < 4; i-- {
			if strings.TrimSpace(lines[i].text) == "" {
				continue
			}
			seen++
			if claudeWorkingLine(lines[i].text) {
				return false
			}
		}
		return true
	}
	return false
}

// claudeBusyWindow 是屏底往上找「正在工作」标志的非空行数：状态行、输入框三行、转圈行与提示行都在这里面。
const claudeBusyWindow = 8

// claudeScreenContradictsMenu 报告屏幕状态与「[start,end] 这块是此刻在等选择的菜单」矛盾。
func claudeScreenContradictsMenu(lines []visLine, start, end int) bool {
	if isInputPromptLine(lines, start) {
		return true // 块的首行就是输入框：用户正在打的字
	}
	firstRule := true
	for k := end + 1; k < len(lines); k++ {
		if isInputPromptLine(lines, k) && !dialogAttachedAbove(lines, end, k-1) {
			return true // 下方有输入框、中间隔着别的内容：块在记录里
		}
		// 权限对话框会顶替输入框：记录里回显的「❯ 用户输入」下方先是工具输出、再是对话框
		// 上沿横线。块与它下方第一条横线之间隔着别的内容 = 块在记录里，不是可应答的菜单。
		// 只看第一条：真对话框贴着的那条横线之后本来就还有输入框与状态行。
		if firstRule && isHorizontalRule(lines[k].text) {
			firstRule = false
			if !dialogAttachedAbove(lines, end, k) || !isInputPromptLine(lines, k+1) {
				return true
			}
		}
	}
	return claudeBusyBelow(lines, end)
}

// claudeBusyBelow 报告块下方、屏底最后几行非空行里有没有「正在工作」标志。只看块下方：
// 权限确认出现时转圈行可能还留在对话框上方，那不说明对话框不在等。
func claudeBusyBelow(lines []visLine, end int) bool {
	seen := 0
	for k := len(lines) - 1; k > end && seen < claudeBusyWindow; k-- {
		t := strings.TrimSpace(lines[k].text)
		if t == "" {
			continue
		}
		seen++
		if claudeWorkingLine(t) {
			return true
		}
	}
	return false
}

// isInputPromptLine 判第 i 行是不是 Claude 的输入框：以 ❯ 开头（空的或带着正在打的字），且紧贴一条横线上沿。
func isInputPromptLine(lines []visLine, i int) bool {
	if i <= 0 || i >= len(lines) {
		return false
	}
	if !strings.HasPrefix(strings.TrimLeft(lines[i].text, " "), "❯") {
		return false
	}
	return isHorizontalRule(lines[i-1].text)
}

// dialogAttachedAbove 报告块尾（blockEnd）与输入框上沿（ruleIdx）之间是否只有空行和对话框的按键提示行
// ——即这块是贴在输入框正上方的对话框（引导菜单就是这样），而不是记录里的一段内容。
func dialogAttachedAbove(lines []visLine, blockEnd, ruleIdx int) bool {
	for k := blockEnd + 1; k < ruleIdx; k++ {
		t := strings.TrimSpace(lines[k].text)
		if t == "" || isDialogHintLine(t) {
			continue
		}
		return false
	}
	return true
}

// isDialogHintLine 认对话框底部的按键提示（「Enter to confirm · Esc to cancel」一类）。
func isDialogHintLine(t string) bool {
	l := strings.ToLower(t)
	return strings.Contains(l, "esc to cancel") || strings.Contains(l, "enter to ") || strings.Contains(l, "to navigate")
}

// isHorizontalRule 判一行是不是横线（框线字符里含 ─）。
func isHorizontalRule(s string) bool {
	return strings.ContainsRune(s, '─') && isBoxDrawingLine(strings.TrimSpace(s))
}

// menuSig 是菜单的稳定短哈希（fnv64a hex）：style + prompt + 各 label。探测 emit 与回选校验共用，保口径一致。
//
// 它只回答「这是哪一个问题」，所以哈希的是身份而不是屏幕：题干去掉空白与终端引用竖线（终端宽度变了折行就变，
// 但还是同一个问题），标签去掉多选的勾选框（勾一下不是换了一个菜单），自由输入行恒为占位（打进去的字不是换了一个菜单）。
func menuSig(m detectedMenu) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(m.style))
	_, _ = h.Write([]byte("\n"))
	_, _ = h.Write([]byte(menuIdentityText(m.prompt)))
	for _, o := range m.options {
		_, _ = h.Write([]byte("\n"))
		if o.freeText {
			_, _ = h.Write([]byte("\x00free"))
			continue
		}
		_, _ = h.Write([]byte(menuLabelBase(o.label)))
	}
	return strconv.FormatUint(h.Sum64(), 16)
}

// menuStateSig 是菜单「会变但不算换题」的那部分：多选的勾选态。term.menu 要在勾选变化时重发，让智能体读到最新。
func menuStateSig(m detectedMenu) string {
	var b strings.Builder
	for _, o := range m.options {
		if o.checked {
			b.WriteByte('1')
		} else {
			b.WriteByte('0')
		}
	}
	return b.String()
}

// detectEmitMenu 是 term.menu 帧与作答流程共用的识别入口：有完整版探测器就用它，否则用按钮式探测器。
func (s *ptySession) detectEmitMenu(tail []byte) (detectedMenu, bool) {
	if s.tty.menuDetectFull != nil {
		return s.tty.menuDetectFull(tail)
	}
	return s.tty.menuDetect(tail)
}

// menuIdentityText 去掉空白与终端引用竖线 │：折行位置、缩进不属于题干的身份。
func menuIdentityText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '│' || unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

var menuCheckboxRE = regexp.MustCompile(`^\[[ ✔]\]\s+`)

// menuLabelBase 去掉多选标签前的勾选框。
func menuLabelBase(label string) string {
	return menuCheckboxRE.ReplaceAllString(label, "")
}
