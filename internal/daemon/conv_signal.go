package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// convToolCall 是 PermissionRequest 钩子带来的工具名与入参（Bash、提问之外的工具）。入参只经本机 socket
// 进内存，不落事件文件（stripTUIEventBody）。Params 每行一个 `键: JSON 值`，与确认框里参数那一块同一种写法。
type convToolCall struct {
	Name   string `json:"name"`
	Params string `json:"params,omitempty"`
}

func newConvToolCall(name string, input json.RawMessage) *convToolCall {
	if name == "" {
		return nil
	}
	call := &convToolCall{Name: name}
	if params, ok := convToolParams(input); ok && len(input) <= 64<<10 {
		call.Params = params // 超长或不是对象：只知道工具名，不给按钮
	}
	return call
}

// convToolParams 把工具入参写成每行一个 `键: JSON 值`；不是对象或有说不清的参数名时返回 false。
func convToolParams(input json.RawMessage) (string, bool) {
	d := json.NewDecoder(bytes.NewReader(input))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return "", false
	}
	var rows []string
	for d.More() {
		key, err := d.Token()
		var value json.RawMessage
		var compact bytes.Buffer
		if err != nil || d.Decode(&value) != nil || json.Compact(&compact, value) != nil {
			return "", false
		}
		// 这样的参数名在屏上和排版分不开：不给按钮。
		if name, _ := key.(string); strings.ContainsFunc(name, unicode.IsControl) || strings.HasPrefix(name, "│") || strings.TrimLeftFunc(name, unicode.IsSpace) != name {
			return "", false
		}
		rows = append(rows, fmt.Sprintf("%s: %s", key, compact.String()))
	}
	return strings.Join(rows, "\n"), true
}

// titled：屏上「Tool use」框的标题（「服务名 — 标题 Tool: (MCP)」）说的是不是这个工具。两段各自按顺序逐词比，
// 标题里只容许多出冠词和 this；参数相同的两个工具靠它分开。
func (c *convToolCall) titled(screen string) bool {
	lines := strings.Split(screen, "\n")
	at := convApprovalTitle(lines)
	if at < 0 || at+1 >= len(lines) || strings.TrimSpace(lines[at]) != convToolTitle {
		return false
	}
	title, marked := strings.CutSuffix(strings.TrimSpace(lines[at+1]), " Tool: (MCP)")
	server, label, split := strings.Cut(title, " — ")
	full, mcp := strings.CutPrefix(c.Name, "mcp__")
	wantServer, wantTool, named := strings.Cut(full, "__")
	words := func(s string) []string {
		return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	}
	same := func(shown, name string, extra ...string) bool {
		want, i := words(name), 0
		for _, w := range words(shown) {
			if i < len(want) && w == want[i] {
				i++
			} else if !slices.Contains(extra, w) {
				return false
			}
		}
		return len(want) > 0 && i == len(want)
	}
	return marked && split && mcp && named && same(server, wantServer) && same(label, wantTool, "this", "a", "an", "the")
}

// shownIn：参数框里是否逐字就是这次调用的全部参数。2.1.357 实拍两种写法：短参数一行 `键: JSON`；长字符串
// 先一行 `键:`，下面每行 `  │ ` 开头、不带引号、按词折行（只有折行处允许吃掉空格）。值里有引号、反斜杠、
// 换行时怎么显示没有实拍，按对不上处理；被截断、多一项、少一项也都不算。
func (c *convToolCall) shownIn(rows []string) bool {
	at := 0
	for _, param := range strings.Split(c.Params, "\n") {
		if at >= len(rows) {
			return false
		}
		if rows[at] == param {
			at++
			continue
		}
		key, raw, _ := strings.Cut(param, ": ")
		var value string
		if rows[at] != key+":" || json.Unmarshal([]byte(raw), &value) != nil || value == "" || strings.ContainsAny(value, `"\`) || strings.ContainsFunc(value, unicode.IsControl) {
			return false
		}
		rest := value
		for at++; at < len(rows) && strings.HasPrefix(rows[at], "  │ "); at++ {
			part := strings.TrimPrefix(rows[at], "  │ ")
			if rest != value {
				rest = strings.TrimLeft(rest, " ")
			}
			if !strings.HasPrefix(rest, part) {
				return false
			}
			rest = rest[len(part):]
		}
		if rest != "" {
			return false
		}
	}
	return c.Params != "" && at == len(rows)
}

// convToolTitle / convCommandTitle 是两种已核实确认框的标题行。
const (
	convCommandTitle = "Bash command"
	convToolTitle    = "Tool use"
)

// A permission hook commits to the complete native command before discarding
// its body. Only this bounded digest/length travels through the existing private
// event file; commands are never added to that file. A visible command may be
// offered only after an exact byte comparison against this native commitment.
type convSignal struct {
	Kind   string `json:"kind"`
	Digest string `json:"digest,omitempty"`
	Bytes  int    `json:"bytes,omitempty"`
	// ToolUseID 是提问那次工具调用的编号（只有 PreToolUse(AskUserQuestion) 带），提问卡的编号 q:<id> 用它。
	ToolUseID string `json:"toolUseId,omitempty"`
	// AskTool：这份证明来自 AskUserQuestion 的钩子（Notification 之类的提醒没有），只有它能让对话页放出提问卡。
	AskTool bool `json:"askTool,omitempty"`
	// Hook：这份批准证明来自 PermissionRequest 钩子；只有它能在认不出框时开「到终端处理」的卡。
	Hook       bool `json:"hook,omitempty"`
	generation uint64
	eventID    string
	ask        *convAsk      // 钩子带来的题面，只在内存里
	tool       *convToolCall // 钩子带来的工具与参数，只在内存里
}

func convCommandSignal(command string) *convSignal {
	if command == "" || len(command) > 64<<10 || strings.ContainsAny(command, "\x00\x1b\r") {
		return &convSignal{Kind: "approval", Hook: true}
	}
	digest := sha256.Sum256([]byte(command))
	return &convSignal{Kind: "approval", Hook: true, Digest: hex.EncodeToString(digest[:]), Bytes: len(command)}
}

func (s *convSignal) matches(command string) bool {
	if s == nil || s.Kind != "approval" || s.Digest == "" || s.Bytes != len(command) {
		return false
	}
	return convCommandSignal(command).Digest == s.Digest
}

func (s *ptySession) setConvSignal(signal *convSignal, eventID string) {
	if signal == nil {
		s.convSignal.Store(nil)
		if s.convSignalObserver != nil {
			s.convSignalObserver(nil)
		}
		return
	}
	old := s.convSignal.Load()
	if old != nil && old.eventID == eventID && old.Kind == signal.Kind && old.Digest == signal.Digest && old.Bytes == signal.Bytes && old.ToolUseID == signal.ToolUseID {
		return
	}
	next := *signal
	next.generation = s.convSignalGeneration.Add(1)
	next.eventID = eventID
	s.convSignal.Store(&next)
	if s.convSignalObserver != nil {
		s.convSignalObserver(&next)
	}
}

// trustedConvSignalSource：只有智能体自己报出的等待信号才进对话卡片——Claude 的钩子、codex 的官方接口。
func trustedConvSignalSource(vendor, source string) bool {
	return slices.Contains(agentRows[vendor].tty.convSignalSources, source)
}

func (s *ptySession) acceptConvSignal(vendor string, blocked bool, tool, source string, proofs []*convSignal) {
	turnEnded := !blocked && carrierFor(vendor) == carrierClaudeTx && source == "turn-ended"
	if !turnEnded && !trustedConvSignalSource(vendor, source) {
		return
	}
	if !blocked {
		s.setConvSignal(nil, "")
	} else if len(proofs) > 0 && proofs[0] != nil {
		if s.acceptPermissionSignal(proofs[0]) {
			s.syncConvWaiting()
			return
		}
		// Claude 提问面板会连发 PreToolUse 与 PermissionRequest 两个带工具名的 hook，
		// 同一阶段的第二个不能换代次，否则卡片 ID 会在面板刚出现时就变。
		if convSameQuestionStage(vendor, s.convSignal.Load(), proofs[0]) {
			s.syncConvWaiting()
			return
		}
		s.setConvSignal(proofs[0], proofs[0].eventID)
	} else if s.convSignal.Load() == nil {
		kind := "approval"
		if tool == "request_user_input" || tool == "AskUserQuestion" {
			kind = "question"
		}
		// Notifications without native command payload cannot authorize approval.
		s.setConvSignal(&convSignal{Kind: kind}, source+":"+tool)
	}
	s.syncConvWaiting()
}

// convSameQuestionStage: the second Claude hook of one question panel keeps the
// current signal and generation, so the card id is stable from the moment it shows.
func convSameQuestionStage(vendor string, current, next *convSignal) bool {
	if next.ToolUseID != "" && current != nil && current.ToolUseID != "" && next.ToolUseID != current.ToolUseID {
		return false // 另一次提问，不是同一阶段的第二个钩子
	}
	return agentRows[vendor].carrier == carrierClaudeTx && next.Kind == "question" && next.Digest == "" && current != nil && current.Kind == "question"
}

func convInteractionID(m detectedMenu, signal *convSignal) string {
	var generation uint64
	if signal != nil {
		generation = signal.generation
	}
	return fmt.Sprintf("conv:%d:%s", generation, menuSig(m))
}

// A disappeared menu revokes its own signal. A native hook for the next phase
// can race the old panel's final repaint; never revoke that newer generation.
func (s *ptySession) revokeResolvedConvSignal(previousID, currentID string) {
	if previousID == "" || currentID != "" {
		return
	}
	signal := s.convSignal.Load()
	if signal == nil || !strings.HasPrefix(previousID, fmt.Sprintf("conv:%d:", signal.generation)) {
		return
	}
	if s.convSignal.CompareAndSwap(signal, nil) && s.convSignalObserver != nil {
		s.convSignalObserver(nil)
	}
}

func convCanonicalScreen(screen []byte) string {
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(stripANSI(screen), "\r\n", "\n"), "\u00a0", " "), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	return strings.Join(lines, "\n")
}

// Both the translator and the final stale guard use this exact entry point.
func detectTrustedConvMenu(vendor string, screen []byte, signal *convSignal) (detectedMenu, string, bool) {
	m, kind, ok := detectConvMenu(vendor, screen)
	// 提问不再从屏幕认题开卡：题目和选项只来自钩子与会话记录（conv_ask_card.go）。屏幕上认出的只有审批。
	if !ok || kind != "approval" || !convSignalTypeAllowed(kind, signal) {
		return detectedMenu{}, "", false
	}
	if kind == "approval" {
		rows, valid := convApprovalRows(vendor, convCanonicalScreen(screen))
		if !valid {
			return detectedMenu{}, "", false
		}
		if call := signal.tool; call != nil {
			if !call.titled(convCanonicalScreen(screen)) || !call.shownIn(rows) {
				return detectedMenu{}, "", false
			}
			m.prompt = convMaskBeforeClip(call.Params)
		} else {
			command, matched := convVerifiedCommand(rows, signal)
			if !matched {
				return detectedMenu{}, "", false
			}
			// Display only the complete native-verified command, never a model-supplied
			// Reason or a possibly cropped section of the screen.
			m.prompt = command
		}
	}
	return m, kind, true
}

func convSignalTypeAllowed(kind string, signal *convSignal) bool {
	return signal != nil && signal.Kind == kind && kind == "approval"
}

func convUniqueTitle(lines []string, title string) int {
	index := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == title {
			if index >= 0 {
				return -1
			}
			index = i
		}
	}
	return index
}

// convApprovalTitle 找批准框的标题行：只认紧跟在横线下面的那一行，两种标题合起来恰好一处才算。
func convApprovalTitle(lines []string) int {
	at := -1
	for i := 1; i < len(lines); i++ {
		if t := strings.TrimSpace(lines[i]); (t == convCommandTitle || t == convToolTitle) && isHorizontalRule(lines[i-1]) {
			if at >= 0 {
				return -1
			}
			at = i
		}
	}
	return at
}

// convApprovalRows 取出确认框里命令那一块的各行（已去掉框线与缩进前缀）。命令在窄屏里会被折行，
// 屏幕上的行数不等于命令的行数，所以这里只交出「行」，是否就是那条命令由 convVerifiedCommand 对着原生 hook 的摘要核。
func convApprovalRows(vendor, text string) ([]string, bool) {
	lines := strings.Split(text, "\n")
	if agentRows[vendor].carrier == carrierClaudeTx {
		title := convApprovalTitle(lines)
		if title < 0 {
			return nil, false
		}
		start := title + 1
		for start < len(lines) && !strings.HasPrefix(lines[start], "╌") {
			// 2.1.357 实拍：标题、一行说明、一个空行、虚线。只放行这个位置的空行。
			if start == title+2 && lines[start] == "" && start+1 < len(lines) && convCommandBorder(lines[start+1]) {
				start++
				break
			}
			// The verified layout has at most a Tip and two indented description
			// rows directly before the frame. Never scan arbitrary intervening text.
			if start-title > 3 || !strings.HasPrefix(lines[start], " ") || strings.TrimSpace(lines[start]) == "" || isHorizontalRule(lines[start]) || convMenuOptionRE.MatchString(lines[start]) {
				return nil, false
			}
			start++
		}
		if start >= len(lines) || !convCommandBorder(lines[start]) {
			return nil, false
		}
		end := start + 1
		for end < len(lines) && !strings.HasPrefix(lines[end], "╌") {
			end++
		}
		if end >= len(lines) || end == start+1 || !convCommandBorder(lines[end]) {
			return nil, false
		}
		if strings.TrimSpace(lines[title]) != convToolTitle {
			return convClaudeCommandRows(lines[start+1 : end])
		}
		var rows []string // 参数框只去一格缩进，竖线是参数内容的一部分
		for _, line := range lines[start+1 : end] {
			row, ok := strings.CutPrefix(line, " ")
			if !ok {
				return nil, false
			}
			rows = append(rows, row)
		}
		return rows, true
	}
	return nil, false
}

func convCommandBorder(line string) bool {
	return len([]rune(line)) >= 3 && strings.Trim(line, "╌") == ""
}

// convClaudeCommandRows 去掉命令框里每行的前缀。2.1.309 起每行以「 │ 」开头（空行只有「 │」），更早的版本只缩进一格；
// 一块里只允许一种写法，混着来说明这不是已核实的版本形态。
func convClaudeCommandRows(lines []string) ([]string, bool) {
	if len(lines) == 0 {
		return nil, false
	}
	barred := strings.HasPrefix(lines[0], " │")
	rows := make([]string, 0, len(lines))
	for _, line := range lines {
		switch {
		case barred && line == " │":
			rows = append(rows, "")
		case barred && strings.HasPrefix(line, " │ "):
			rows = append(rows, line[len(" │ "):])
		case !barred && strings.HasPrefix(line, " ") && !strings.HasPrefix(line, " │"):
			rows = append(rows, line[1:])
		default:
			return nil, false
		}
	}
	return rows, true
}

// convMaxCommandRows 是还原折行时愿意尝试的最大行数；再长的命令一律回到终端。
const convMaxCommandRows = 24

// convMaxTrailingSpaces 是还原时最多补回的命令末尾空格：它们在屏上看不出来，补得对不对同样只认摘要。
const convMaxTrailingSpaces = 4

// 还原折行是猜测加核对：每个折行处有三种读法，核对一次要算一遍摘要。读法的组合数随折行处指数增长，
// 而这件事跑在终端输出的主路径上（确认框倒计时每秒重绘一次），所以给它三道闸：
// 一次最多核对 convMaxVerifyTries 种组合、一次最多算 convMaxVerifyBytes 字节的摘要、同一屏同一份承诺只算一次。
// 超出上限按「认不出」处理，命令留在终端里答——宁可不出卡，也不能拖住输出。
const (
	convMaxVerifyTries = 4096
	convMaxVerifyBytes = 8 << 20
	convVerifyCacheCap = 64
)

type convVerifyResult struct {
	command string
	ok      bool
}

var (
	convVerifyMu    sync.Mutex
	convVerifyCache = map[[32]byte]convVerifyResult{}
	// convVerifyRuns 记真正跑过多少次还原（缓存命中不算），测试靠它断言「同一屏只算一次」。
	convVerifyRuns atomic.Int64
	// convVerifyLastTries 记最近一次还原核对了多少种组合，测试靠它断言上限。
	convVerifyLastTries atomic.Int64
)

func convVerifyKey(rows []string, signal *convSignal) [32]byte {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d\x00", signal.Digest, signal.Bytes)
	for _, r := range rows {
		fmt.Fprintf(h, "%d\x00%s\x00", len(r), r)
	}
	var k [32]byte
	h.Sum(k[:0])
	return k
}

// convVerifiedCommand 在命令框的各行里还原出原生 hook 承诺过的那条命令。折行处可能是：折行吃掉的一个空格、
// 命令里真有的换行、或按宽度硬切的词中间（什么也没有）。三种读法逐处试，只有逐字节同时满足长度与摘要的才算——
// 还原出的文本与 hook 承诺的命令一字不差，才会拿来展示；找不到就如实认不出，不猜。
func convVerifiedCommand(rows []string, signal *convSignal) (string, bool) {
	if signal == nil || signal.Kind != "approval" || signal.Digest == "" || len(rows) == 0 || len(rows) > convMaxCommandRows {
		return "", false
	}
	key := convVerifyKey(rows, signal)
	convVerifyMu.Lock()
	cached, hit := convVerifyCache[key]
	convVerifyMu.Unlock()
	if hit {
		return cached.command, cached.ok
	}
	command, ok := convRewrapSearch(rows, signal)
	convVerifyMu.Lock()
	if len(convVerifyCache) >= convVerifyCacheCap {
		clear(convVerifyCache)
	}
	convVerifyCache[key] = convVerifyResult{command, ok}
	convVerifyMu.Unlock()
	return command, ok
}

func convRewrapSearch(rows []string, signal *convSignal) (string, bool) {
	convVerifyRuns.Add(1)
	convVerifyLastTries.Store(0)
	total := 0
	widest := 0
	for _, r := range rows {
		total += len(r)
		if w := utf8.RuneCountInString(r); w > widest {
			widest = w
		}
	}
	gaps := len(rows) - 1
	// 每个折行处补 0 或 1 个字节；总长必须正好等于摘要里记的字节数，先按长度剪枝。
	extra := signal.Bytes - total
	if extra < 0 || extra > gaps+convMaxTrailingSpaces {
		return "", false
	}
	tries, maxTries := 0, convMaxVerifyTries
	if signal.Bytes > 0 {
		maxTries = min(maxTries, max(1, convMaxVerifyBytes/signal.Bytes))
	}
	seps := make([]string, gaps)
	tail := 0 // 末尾补回的空格数
	build := func() string {
		var b strings.Builder
		b.Grow(signal.Bytes)
		b.WriteString(rows[0])
		for k, sep := range seps {
			b.WriteString(sep)
			b.WriteString(rows[k+1])
		}
		b.WriteString("    "[:tail])
		return b.String()
	}
	try := func() (string, bool) {
		tries++
		convVerifyLastTries.Store(int64(tries))
		if c := build(); signal.matches(c) {
			return c, true
		}
		return "", false
	}
	// 每处折行的试探顺序：行没写满（明显比最宽的一行短）更像命令里本来的换行，先试换行；写满了更像被折行切断。
	// 这只是排序，不剪枝——摘要核对才是唯一的裁判。
	order := make([][]string, gaps)
	for i := range order {
		if utf8.RuneCountInString(rows[i])*4 < widest*3 {
			order[i] = []string{"\n", " ", ""}
		} else {
			order[i] = []string{"", " ", "\n"}
		}
	}
	var walk func(i, left int) (string, bool)
	walk = func(i, left int) (string, bool) {
		if left > gaps-i {
			return "", false
		}
		if i == gaps {
			return try()
		}
		for _, sep := range order[i] {
			if tries >= maxTries {
				return "", false
			}
			cost := len(sep)
			if left < cost || (sep == "" && left == gaps-i) { // 补不起，或者这一处必须补
				continue
			}
			seps[i] = sep
			if c, ok := walk(i+1, left-cost); ok {
				return c, true
			}
		}
		return "", false
	}
	for ; tail <= min(extra, convMaxTrailingSpaces); tail++ {
		left := extra - tail // 折行处要补的字节数
		// 先试两种最常见的读法：整段都是命令里本来的换行（heredoc、多行脚本），整段都是折行吃掉的空格。
		if left == gaps {
			for _, sep := range []string{"\n", " "} {
				for i := range seps {
					seps[i] = sep
				}
				if c, ok := try(); ok {
					return c, true
				}
			}
		}
		if c, ok := walk(0, left); ok {
			return c, true
		}
	}
	return "", false
}

// convMenuOptionRE 认 Claude 确认框里的编号选项行（命令块之前出现就说明不是命令框）。
var convMenuOptionRE = regexp.MustCompile(`^\s*[❯›>]?\s*\d{1,2}\.\s+`)
