package daemon

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// ── 确认卡由授权钩子作答 ─────────────────────────────────────────────────────
//
// Claude Code 弹确认时，PermissionRequest 钩子经本机 socket 连着 daemon 等答复：卡片内容来自钩子载荷，
// 「允许 / 拒绝」由钩子回给 Claude Code，不读屏、不按键；屏幕只用来补额外选项和判断框还在不在。
// daemon 只有两种出口会让钩子输出决定：写出完整的一行 allow / deny。其余一切（关连接、退出、崩溃）钩子
// 都是空输出，终端确认框照常可用。没接住或放手之后走原来的识别路径；两条路只在 ptySession.permWait
// 是否非空处分叉。permWait 及其字段由 convMu 保护；锁序是送达 latch → convMu → 叶子锁。持 p.mu 时不拿 convMu。

const (
	permissionRecognizeWait = 500 * time.Millisecond
	permissionOpenLimit     = 5 * time.Second
	// permissionHoldLimit 比钩子超时短 60 秒，保证 daemon 先放手。
	permissionHoldLimit   = 12 * time.Hour
	permissionHookTimeout = int((permissionHoldLimit + time.Minute) / time.Second)
	permissionWaitCap     = 64
	permissionPayloadMax  = 256 << 10
	permissionDropCap     = 8
	permissionSocketWait  = 2 * time.Second
	permissionWriteWait   = time.Second
)

const (
	permissionAllowOutput = `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"allow"}}}` + "\n"
	permissionDenyOutput  = `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"deny","message":"The user declined this.","interrupt":true}}}` + "\n"
)

type permissionWait struct {
	id      string // conv:hook:<随机串>，每次等待新生成
	conn    net.Conn
	record  tuiCompletionRecord // 由原始载荷得出，含 EventID、ConvSignal
	detail  string
	options []wire.ConvOption     // 开卡时冻结
	offered []wire.TermMenuOption // 允许代答的项
	// 审批标记与对话卡上的风险，和选项一起在开卡时定下。
	approval       *wire.TermApproval
	risk, riskNote string
	autoDenyAt     int64 // 首次看到倒计时时换算
	opened         bool
	taken          bool // 已经作答
	lost           bool // 钩子的连接断了
	// eventSeen：这次确认自己的 blocked 事件已经到过；dropNoted：已记进待丢弃表。
	eventSeen, dropNoted bool
	otherSignal          bool      // 等待期间来过别的确认信号
	boxSince             time.Time // 第一帧没有输入框的画面
	goneAt               time.Time // 输入框回来、连接断开或答复写出的时刻
	goneByInput          bool      // goneAt 只因输入框回来记下，框又出现就撤销

	recognize, openLimit, settle, hold *time.Timer
}

// ── 钩子一侧 ─────────────────────────────────────────────────────────────────

type permissionHold struct {
	conn net.Conn
	r    *bufio.Reader
}

// requestPermissionWait 把这次确认交给 daemon。2 秒内没有收到「接住了」就返回 nil。
func requestPermissionWait(socket, sessionID, sessionKey, token string, payload []byte) *permissionHold {
	if socket == "" || sessionID == "" || sessionKey == "" || len(payload) > permissionPayloadMax {
		return nil
	}
	line, err := json.Marshal(map[string]any{"kitePermission": map[string]any{
		"sessionId": sessionID, "sessionKey": sessionKey, "token": token, "payload": payload,
	}})
	if err != nil {
		return nil
	}
	conn, err := net.DialTimeout("unix", socket, permissionSocketWait)
	if err != nil {
		return nil
	}
	h := &permissionHold{conn: conn, r: bufio.NewReader(conn)}
	_ = conn.SetDeadline(time.Now().Add(permissionSocketWait))
	var reply struct {
		Held bool `json:"held"`
	}
	if _, err = conn.Write(append(line, '\n')); err == nil {
		var got []byte
		if got, err = h.r.ReadBytes('\n'); err == nil {
			err = json.Unmarshal(got, &reply)
		}
	}
	if err != nil || !reply.Held || conn.SetDeadline(time.Time{}) != nil {
		_ = conn.Close()
		return nil
	}
	return h
}

// answer 等 daemon 的答复。只有完整的一行 allow / deny 才一次性写出决定，其余什么都不写。
func (h *permissionHold) answer(out io.Writer) {
	if h == nil {
		return
	}
	defer h.conn.Close()
	line, err := h.r.ReadBytes('\n')
	var reply struct {
		Decision string `json:"decision"`
	}
	if err != nil || json.Unmarshal(line, &reply) != nil {
		return
	}
	switch reply.Decision {
	case "allow":
		_, _ = io.WriteString(out, permissionAllowOutput)
	case "deny":
		_, _ = io.WriteString(out, permissionDenyOutput)
	}
}

// ── 本机 socket ──────────────────────────────────────────────────────────────

type permissionAsk struct {
	sessionID  string
	sessionKey string
	payload    []byte
}

func parsePermissionAsk(line []byte) (permissionAsk, bool) {
	var request struct {
		Ask *struct {
			SessionID  string `json:"sessionId"`
			SessionKey string `json:"sessionKey"`
			Payload    []byte `json:"payload"`
		} `json:"kitePermission"`
	}
	if err := json.Unmarshal(line, &request); err != nil || request.Ask == nil {
		return permissionAsk{}, false
	}
	a := request.Ask
	return permissionAsk{sessionID: strings.TrimSpace(a.SessionID), sessionKey: strings.TrimSpace(a.SessionKey), payload: a.Payload}, true
}

// permissionWaitSink 由 RelayLink 实现（转给 supervisor）。
type permissionWaitSink interface {
	servePermissionWait(conn net.Conn, sessionID string, payload []byte)
}

// servePermission 身份核对（与 hello 同一套，含进程树）通过才受理；不受理就直接关连接。
func (srv *mcpServer) servePermission(conn net.Conn, ask permissionAsk, acceptedAt time.Time) {
	if _, err := srv.identities.verifyAt(ask.sessionID, ask.sessionKey, conn, acceptedAt); err != nil {
		return
	}
	if sink, ok := srv.del.(permissionWaitSink); ok && len(ask.payload) <= permissionPayloadMax {
		sink.servePermissionWait(conn, ask.sessionID, ask.payload)
	}
}

func (l *RelayLink) servePermissionWait(conn net.Conn, sessionID string, payload []byte) {
	if l != nil && l.sup != nil {
		l.sup.servePermissionWait(conn, sessionID, payload)
	}
}

// servePermissionWait 接住一次确认，之后阻塞读连接直到断开。不持锁等。
func (p *ProcSupervisor) servePermissionWait(conn net.Conn, sessionID string, payload []byte) {
	p.mu.Lock()
	ps, _ := p.sessions[sessionID].(*ptySession)
	meta := p.sessMeta[sessionID]
	p.mu.Unlock()
	if ps == nil || ps.convProj == nil || carrierExact(ps.convVendor) != carrierClaudeTx {
		return
	}
	w, ok := newPermissionWait(wire.VendorOf(meta.vendor), payload)
	if !ok || !ps.attachPermissionWait(w, conn) {
		return
	}
	ps.syncConvWaiting()
	_, _ = io.Copy(io.Discard, conn)
	ps.convMu.Lock()
	defer ps.convMu.Unlock()
	if ps.permWait == w {
		w.lost = true
		ps.syncPermissionLocked()
	}
}

// newPermissionWait 从原始载荷独立构造这次等待；任一资格不满足就不接住。
func newPermissionWait(vendor string, payload []byte) (*permissionWait, bool) {
	var event struct {
		HookEventName string          `json:"hook_event_name"`
		AgentID       string          `json:"agent_id"`
		ToolName      string          `json:"tool_name"`
		ToolInput     json.RawMessage `json:"tool_input"`
	}
	if !utf8.Valid(payload) || json.Unmarshal(payload, &event) != nil || event.HookEventName != "PermissionRequest" || event.AgentID != "" {
		return nil, false
	}
	record, ok := normalizeVendorWaitOutcome(vendor, "blocked", payload)
	if !ok || record.ConvSignal == nil {
		return nil, false
	}
	detail, ok := permissionDetail(event.ToolName, event.ToolInput)
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil || !ok {
		return nil, false
	}
	record.ObservedAtMs = time.Now().UnixMilli()
	proof := *record.ConvSignal
	proof.eventID, proof.tool = record.EventID, record.ToolCall
	record.ConvSignal = &proof
	w := &permissionWait{id: wire.ConvPermissionMenuPrefix + hex.EncodeToString(random[:]), record: record, detail: detail}
	return w, true
}

// permissionField 是工具入参里非字符串字段的类型；没登记的字段按字符串。
type permissionField uint8

const (
	fieldNumber permissionField = iota + 1
	fieldBool
	fieldTexts
)

type permissionShape struct {
	required, optional []string
}

var permissionShapes = map[string]permissionShape{
	"Bash":         {required: []string{"command"}, optional: []string{"description", "timeout", "run_in_background"}},
	"Edit":         {required: []string{"file_path", "old_string", "new_string"}, optional: []string{"replace_all"}},
	"Write":        {required: []string{"file_path", "content"}},
	"NotebookEdit": {required: []string{"notebook_path", "new_source"}, optional: []string{"cell_id", "cell_type", "edit_mode"}},
	"Read":         {required: []string{"file_path"}, optional: []string{"offset", "limit", "pages"}},
	"WebFetch":     {required: []string{"url", "prompt"}},
	"WebSearch":    {required: []string{"query"}, optional: []string{"allowed_domains", "blocked_domains"}},
}

var permissionFields = map[string]permissionField{
	"timeout": fieldNumber, "offset": fieldNumber, "limit": fieldNumber,
	"run_in_background": fieldBool, "replace_all": fieldBool,
	"allowed_domains": fieldTexts, "blocked_domains": fieldTexts,
}

func permissionText(s string) bool {
	return !strings.ContainsAny(s, "\x00\x1b") && !strings.Contains(strings.ReplaceAll(s, "\r\n", "\n"), "\r")
}

// permissionDetail 给出卡片上要展示的完整内容。表外工具、缺字段、多字段、类型不对、超长都返回 false：
// 卡上有「允许」时，卡里一定是完整内容。命令不遮盖（与原来一样），其余先遮再量长度。
func permissionDetail(tool string, raw json.RawMessage) (string, bool) {
	var input map[string]json.RawMessage
	if json.Unmarshal(raw, &input) != nil || input == nil {
		return "", false
	}
	var detail string
	if strings.HasPrefix(tool, "mcp__") {
		params, ok := convToolParams(raw)
		if !ok {
			return "", false
		}
		detail = params
	} else {
		shape, known := permissionShapes[tool]
		if !known {
			return "", false
		}
		for _, name := range shape.required {
			if _, ok := input[name]; !ok {
				return "", false
			}
		}
		text := map[string]string{}
		for name, value := range input {
			if !slices.Contains(shape.required, name) && !slices.Contains(shape.optional, name) {
				return "", false
			}
			var decoded any
			if json.Unmarshal(value, &decoded) != nil {
				return "", false
			}
			ok := false
			switch permissionFields[name] {
			case fieldNumber:
				_, ok = decoded.(float64)
			case fieldBool:
				_, ok = decoded.(bool)
			case fieldTexts:
				var list []any
				list, ok = decoded.([]any)
				for _, item := range list {
					s, is := item.(string)
					ok = ok && is && permissionText(s)
				}
			default:
				var s string
				s, ok = decoded.(string)
				ok = ok && permissionText(s)
				text[name] = s
			}
			if !ok {
				return "", false
			}
		}
		// rest 把可有的参数各列一行。
		rest := func() (rows []string) {
			for _, name := range shape.optional {
				value, present := input[name]
				if !present {
					continue
				}
				var compact bytes.Buffer
				if json.Compact(&compact, value) == nil {
					rows = append(rows, name+": "+compact.String())
				}
			}
			return rows
		}
		prefixed := func(mark, s string) string { return mark + strings.ReplaceAll(s, "\n", "\n"+mark) }
		switch tool {
		case "Bash":
			detail = text["command"]
			if detail == "" {
				return "", false
			}
		case "Edit":
			rows := []string{text["file_path"], prefixed("- ", text["old_string"]), prefixed("+ ", text["new_string"])}
			if string(bytes.TrimSpace(input["replace_all"])) == "true" {
				rows = append(rows, "replace_all: true")
			}
			detail = strings.Join(rows, "\n")
		case "Write":
			detail = text["file_path"] + "\n" + text["content"]
		case "NotebookEdit":
			detail = strings.Join(append(append([]string{text["notebook_path"]}, rest()...), text["new_source"]), "\n")
		case "Read":
			detail = strings.Join(append([]string{text["file_path"]}, rest()...), "\n")
		case "WebFetch":
			detail = text["url"] + "\n" + text["prompt"]
		case "WebSearch":
			detail = strings.Join(append([]string{text["query"]}, rest()...), "\n")
		}
	}
	if tool != "Bash" {
		detail = convMaskBeforeClip(detail)
	}
	if len(detail) > convproj.MaxWaitDetail {
		return "", false
	}
	return detail, true
}

// ── 登记与放手 ───────────────────────────────────────────────────────────────

// attachPermissionWait 登记这次等待并回「接住了」。新的主对话钩子到来说明上一次已经结束：旧的按已回答收。
func (s *ptySession) attachPermissionWait(w *permissionWait, conn net.Conn) bool {
	s.convMu.Lock()
	defer s.convMu.Unlock()
	if s.closed.Load() || s.doneReported.Load() {
		return false
	}
	if s.permWait != nil {
		s.closePermissionAnsweredLocked()
	}
	if s.sup.permWaits.Add(1) > permissionWaitCap {
		s.sup.permWaits.Add(-1)
		return false
	}
	w.conn = conn
	s.permWait = w
	s.permHeld.Store(true)
	// 同一条命令再问一次时事件号相同，上一次留下的丢弃登记不能吞掉这一次的事件。
	s.takeDroppedPermission(w.record.EventID)
	// poll-ok: 屏幕与记录驱动开卡；到点仍没开出来才移交
	w.openLimit = s.permissionTimer(w, permissionOpenLimit, func() {
		if !w.opened {
			s.handOverPermissionLocked()
		}
	})
	// poll-ok: 钩子连接断开；到点是钩子超时之前的上限
	w.hold = s.permissionTimer(w, permissionHoldLimit, s.handOverPermissionLocked)
	_ = conn.SetWriteDeadline(time.Now().Add(permissionWriteWait))
	if _, err := conn.Write([]byte(`{"held":true}` + "\n")); err != nil {
		w.eventSeen = true // 钩子当作没接住，它的事件照常处理
		s.releasePermissionLocked()
		return false
	}
	return true
}

// permissionTimer 到点在 convMu 内执行 fn；这次等待已经放手就什么都不做。
func (s *ptySession) permissionTimer(w *permissionWait, d time.Duration, fn func()) *time.Timer {
	// poll-ok: 屏幕、记录与连接断开各自触发重算；这里只兜住到点的上限
	return time.AfterFunc(d, func() {
		s.convMu.Lock()
		defer s.convMu.Unlock()
		if s.permWait == w {
			fn()
		}
	})
}

// releasePermissionLocked 停计时、关连接（钩子空返回）、清 permWait、归还名额（持 convMu）。
func (s *ptySession) releasePermissionLocked() {
	w := s.permWait
	if w == nil {
		return
	}
	s.notePermissionDrop(w)
	s.permWait = nil
	s.permHeld.Store(false)
	for _, timer := range []*time.Timer{w.recognize, w.openLimit, w.settle, w.hold} {
		if timer != nil {
			timer.Stop()
		}
	}
	_ = w.conn.Close()
	s.sup.permWaits.Add(-1)
	// 接着的这段时间没发过别的菜单帧：清掉去抖签名，屏上另有菜单就重新探测出来。
	s.menuMu.Lock()
	s.lastMenuSig = ""
	s.menuMu.Unlock()
	s.emitMenu(detectedMenu{}, false)
	go s.detectMenuScreen(nil)
	if s.convWaitID == w.id {
		s.convWaitClosedLocked()
	}
	if w.otherSignal && !s.closed.Load() && !s.doneReported.Load() {
		go s.syncConvWaiting() // 别的确认已经到了而画面可能不再变：放开 convMu 后补算一次
	}
}

func (s *ptySession) releasePermission() {
	s.convMu.Lock()
	defer s.convMu.Unlock()
	s.releasePermissionLocked()
}

// releasePermissionLater 给关停路径用：调用方可能持着 p.mu，而持 convMu 的投影回调会回头拿 p.mu，
// 所以不能在这里等 convMu。没有钩子在等就什么锁都不拿。
func (s *ptySession) releasePermissionLater() {
	if s.permHeld.Load() {
		go s.releasePermission()
	}
}

func (s *ptySession) closePermissionAnsweredLocked() {
	if w := s.permWait; w != nil && w.opened {
		s.convProj.CloseAnsweredWaiting(w.id)
	}
	s.releasePermissionLocked()
}

// handOverPermissionLocked 撤掉这张卡、放手，让原来的识别路径接着处理这次确认。它要拿送达 latch，
// 而调用方可能正处在 latch 里，所以一律另起 goroutine、在 convMu 之外调用。
func (s *ptySession) handOverPermissionLocked() {
	w := s.permWait
	if w == nil {
		return
	}
	if w.opened {
		s.convProj.DropWaiting(w.id)
	}
	s.releasePermissionLocked()
	s.takeDroppedPermission(w.record.EventID) // 不能把移交本身丢掉
	go s.sup.handOverPermission(s, w.record)
}

// handOverPermission 等同于这条 blocked 事件此刻才到。取快照到拿到 latch 之间阶段被推进时它会被当作过期丢掉：
// 画面上框还在就重取一次快照再试。
func (p *ProcSupervisor) handOverPermission(s *ptySession, record tuiCompletionRecord) {
	p.mu.Lock()
	current := p.sessions[s.sessionID] == termSession(s)
	vendor := p.sessMeta[s.sessionID].vendor
	p.mu.Unlock()
	if !current {
		return
	}
	for try := 0; try < 2; try++ {
		if try > 0 {
			if screen, syncing := s.readConvScreen(); !syncing && permissionScreen(s.convVendor, screen) == permissionAtInput {
				return
			}
		}
		if _, stale := p.applyTUIBlocked(s.sessionID, vendor, true, record.Tool, record.Source, record.Message, record.ObservedAtMs, record.ConvSignal); !stale {
			return
		}
	}
}

// menuKeys 是在菜单 m 上选第 optIndex 项要按的键。
func menuKeys(m detectedMenu, optIndex int) []byte {
	if key := m.options[optIndex].key; key != "" { // 编号菜单：数字 + 回车（最稳，design-spec c）
		return append([]byte(key), '\r')
	}
	// 箭头高亮菜单：算高亮→目标步数，方向键 + 回车
	var seq []byte
	delta := optIndex - m.highlightIndex
	down, up := []byte{0x1b, '[', 'B'}, []byte{0x1b, '[', 'A'}
	for i := 0; i < delta; i++ {
		seq = append(seq, down...)
	}
	for i := 0; i < -delta; i++ {
		seq = append(seq, up...)
	}
	return append(seq, '\r')
}

// ── 晚到的 blocked 事件 ──────────────────────────────────────────────────────

// notePermissionDrop：作答或收卡时自己的 blocked 事件还没到，记下它，到了整条丢弃。
func (s *ptySession) notePermissionDrop(w *permissionWait) {
	if w.eventSeen || w.dropNoted {
		return
	}
	w.dropNoted = true
	s.permDropMu.Lock()
	defer s.permDropMu.Unlock()
	s.permDrop = append(s.permDrop, w.record.EventID)
	if len(s.permDrop) > permissionDropCap {
		s.permDrop = s.permDrop[1:]
	}
}

// takeDroppedPermission 查到就消掉这一条。
func (s *ptySession) takeDroppedPermission(eventID string) bool {
	s.permDropMu.Lock()
	defer s.permDropMu.Unlock()
	i := slices.Index(s.permDrop, eventID)
	if i < 0 {
		return false
	}
	s.permDrop = slices.Delete(s.permDrop, i, i+1)
	return true
}

// acceptPermissionSignal 报告这个确认信号是不是正接着的这一次自己的；是的话只记到过，不进旧路径。
func (s *ptySession) acceptPermissionSignal(signal *convSignal) bool {
	s.convMu.Lock()
	defer s.convMu.Unlock()
	w := s.permWait
	if w == nil {
		return false
	}
	if signal.eventID == w.record.EventID {
		w.eventSeen = true
		return true
	}
	if signal.Kind == "approval" {
		w.otherSignal = true
	}
	return false
}

// ── 开卡与收卡 ───────────────────────────────────────────────────────────────

type permissionScreenKind uint8

const (
	permissionUnknown permissionScreenKind = iota // 认不出（或还没有画面）
	permissionAtInput                             // 输入框在
	permissionAtBox                               // 确认框在
)

func permissionScreen(vendor string, screen []byte) permissionScreenKind {
	text := convCanonicalScreen(screen)
	if _, input := tuiInputBox(vendor, []byte(text)); input {
		return permissionAtInput
	}
	trimmed := strings.TrimSpace(text)
	if claudeApprovalFooter(strings.TrimSpace(trimmed[strings.LastIndexByte(trimmed, '\n')+1:])) {
		return permissionAtBox
	}
	return permissionUnknown
}

// permissionBox 认出屏上这一框，且内容与钩子载荷一致。只认 Bash 命令框与「Tool use」框。
func (s *ptySession) permissionBox(w *permissionWait, screen []byte) (detectedMenu, bool) {
	m, kind, ok := detectConvMenu(s.convVendor, screen)
	if !ok || kind != "approval" {
		return detectedMenu{}, false
	}
	text := convCanonicalScreen(screen)
	rows, valid := convApprovalRows(s.convVendor, text)
	if !valid {
		return detectedMenu{}, false
	}
	if w.record.Tool == "Bash" {
		lines := strings.Split(text, "\n")
		at := convApprovalTitle(lines)
		squash := func(v string) string { return strings.Join(strings.Fields(v), "") }
		if at < 0 || strings.TrimSpace(lines[at]) != convCommandTitle || squash(strings.Join(rows, "\n")) != squash(w.detail) /* Bash 的展示内容就是命令原文 */ {
			return detectedMenu{}, false
		}
	} else if call := w.record.ToolCall; call == nil || !call.titled(text) || !call.shownIn(rows) {
		return detectedMenu{}, false
	}
	markUserOnlyOptions(m)
	return m, true
}

// freezePermissionOptions 定下卡上的选项。认得出屏幕就带上额外选项；认不出只给 Yes / No，且只收本人点选。
// 返回 false 表示这一帧定不下来。
func (s *ptySession) freezePermissionOptions(w *permissionWait, screen []byte) bool {
	m, ok := s.permissionBox(w, screen)
	collapsed := false
	if !ok && w.record.Tool == "Bash" && !w.otherSignal && carrierExact(s.convVendor) == carrierClaudeTx {
		m, ok = claudeCollapsedBox(screen, w.detail)
		collapsed = ok
	}
	if !ok || m.approval == nil {
		return false
	}
	var options []wire.ConvOption
	allow, deny := 0, 0
	for _, o := range m.options {
		option := wire.ConvOption{Index: o.index, Label: o.label, Hint: o.hint, Hotkey: o.key, Current: o.index == m.highlightIndex}
		switch {
		case o.label == "Yes":
			option.Decision, allow = wire.DecisionAllowOnce, allow+1
		case o.label == "No" || strings.HasPrefix(o.label, "No, "):
			option.Decision, deny = wire.DecisionDenyOnce, deny+1
		}
		options = append(options, option)
	}
	if allow != 1 || deny != 1 {
		return false
	}
	w.options = options
	w.approval = termApproval(m.approval, m, collapsed)
	w.setApproval(m.approval)
	w.offered, _ = offeredMenuOptions(m)
	// 服务端不认得审批标记时，收起的框仍按认不出发：不能让它多出智能体点得动的项。
	if collapsed && !s.sup.menuApprovalAck.Load() {
		w.offered = []wire.TermMenuOption{}
	}
	return true
}

// syncPermissionLocked 开卡、收卡（持 convMu）。半帧画面不引起任何状态变化。
func (s *ptySession) syncPermissionLocked() {
	w := s.permWait
	if w.opened && !s.convProj.WaitingOpen(w.id) {
		s.releasePermissionLocked() // 记录给出结果或本轮结束
		return
	}
	if w.opened && (w.lost || w.taken) {
		s.markPermissionGoneLocked(w, false)
	}
	screen, syncing := s.readConvScreen()
	if syncing || len(bytes.TrimSpace(screen)) == 0 {
		// 到点的重算不能白过，再排一次。
		if w.settle != nil && !w.goneAt.IsZero() {
			w.settle.Reset(max(time.Until(w.goneAt.Add(convWaitGrace))+100*time.Millisecond, permissionRecognizeWait))
		}
		if w.recognize != nil && !w.opened {
			w.recognize.Reset(permissionRecognizeWait)
		}
		return
	}
	kind := permissionScreen(s.convVendor, screen)
	if !w.opened {
		switch {
		case w.lost && kind == permissionAtInput:
			s.releasePermissionLocked()
		case w.lost:
			s.handOverPermissionLocked()
		case kind != permissionAtInput:
			s.openPermissionLocked(w, screen)
		}
		return
	}
	if kind == permissionAtBox && w.goneAt.IsZero() {
		s.noteCountdownLocked(w, screen)
	}
	switch {
	case kind == permissionAtInput && w.goneAt.IsZero():
		s.markPermissionGoneLocked(w, true)
	case kind == permissionAtBox && w.goneByInput && !w.goneAt.IsZero():
		// 期间来过别的确认信号时，回来的框可能是别人的：认得出是本框才撤销宽限。没有别的信号时，
		// 本框内容认不全也算回来了。
		if _, same := s.permissionBox(w, screen); same || !w.otherSignal {
			w.goneAt, w.goneByInput = time.Time{}, false
			w.settle.Stop()
			s.convProj.MenuBack(w.id)
		}
	}
	if w.goneAt.IsZero() || time.Since(w.goneAt) < convWaitGrace {
		return
	}
	switch kind {
	case permissionAtInput:
		s.closePermissionAnsweredLocked()
	case permissionAtBox:
		if _, same := s.permissionBox(w, screen); !same && w.otherSignal {
			s.closePermissionAnsweredLocked() // 是别人的框，旧路径处理那一框
		} else {
			s.handOverPermissionLocked() // 答了没有生效，或没人答就断了
		}
	case permissionUnknown:
		if w.lost && !w.taken {
			s.handOverPermissionLocked()
		}
	}
}

func (s *ptySession) markPermissionGoneLocked(w *permissionWait, byInput bool) {
	if !w.goneAt.IsZero() {
		if !byInput {
			w.goneByInput = false
		}
		return
	}
	w.goneAt, w.goneByInput = time.Now(), byInput
	s.convProj.MenuGone(w.id)
	if w.settle != nil {
		w.settle.Stop()
	}
	// poll-ok: 屏幕与记录；宽限到点时画面可能静止
	w.settle = s.permissionTimer(w, convWaitGrace+100*time.Millisecond, s.syncPermissionLocked)
}

// openPermissionLocked：认得出选项就立即开卡，否则等满 500 毫秒按认不出开。
func (s *ptySession) openPermissionLocked(w *permissionWait, screen []byte) {
	if w.boxSince.IsZero() {
		w.boxSince = time.Now()
		// poll-ok: 屏幕重绘；认不出的画面静止时到点开卡
		w.recognize = s.permissionTimer(w, permissionRecognizeWait, s.syncPermissionLocked)
	}
	if w.options == nil && !s.freezePermissionOptions(w, screen) {
		if time.Since(w.boxSince) < permissionRecognizeWait {
			return
		}
		w.options = []wire.ConvOption{
			{Index: 0, Label: "Yes", Decision: wire.DecisionAllowOnce},
			{Index: 1, Label: "No", Decision: wire.DecisionDenyOnce},
		}
		w.offered = []wire.TermMenuOption{}
		deny := 1
		w.approval = &wire.TermApproval{Risk: wire.ApprovalRiskUnknown, OwnerOnly: true, DenyIndex: &deny}
		w.risk = wire.ApprovalRiskUnknown
	}
	// 先发菜单帧、后开卡：relay 按这一帧判谁能答。
	if f, err := wire.NewFrame(wire.TypeTermMenu, wire.TermMenu{SessionID: s.sessionID, MenuID: w.id, Style: wire.TermMenuStyleNumbered,
		Prompt: truncateACPRunes(w.record.Tool+"\n"+w.detail, 499), Options: w.offered, HighlightIndex: -1, Approval: w.approval}); err == nil {
		s.sup.emit(f)
	}
	if !s.convProj.OpenWaiting(w.spec()) {
		return // 这一轮的记录还没读到，下一次重算再开
	}
	if s.convWaitID != "" && s.convWaitID != w.id {
		s.convProj.SupersedeWaiting(s.convWaitID, w.id, false)
	}
	w.opened = true
	w.openLimit.Stop()
	s.convWaitID, s.convWaitGone = w.id, time.Time{}
}

func (w *permissionWait) spec() convproj.WaitingSpec {
	spec := convproj.WaitingSpec{Kind: wire.ConvWaitApproval, MenuID: w.id, Detail: w.detail, Options: w.options,
		Risk: w.risk, RiskNote: w.riskNote, AutoDenyAt: w.autoDenyAt}
	if w.record.Tool != "Bash" {
		spec.Tool = w.record.Tool
	}
	return spec
}

// noteCountdownLocked：开卡时还没有倒计时、后来才出现的，补到卡上；风险仍是开卡时那一档（持 convMu）。
func (s *ptySession) noteCountdownLocked(w *permissionWait, screen []byte) {
	if w.autoDenyAt != 0 || w.otherSignal || w.taken {
		return
	}
	text := strings.Join(strings.Fields(convCanonicalScreen(screen)), " ")
	if !approvalCountdownRE.MatchString(text) {
		return
	}
	w.setApproval(&menuApproval{risk: w.risk, note: w.riskNote, autoDeny: claudeWarningArea([]string{text}, false).autoDeny})
	s.convProj.OpenWaiting(w.spec())
}

// ── 作答 ─────────────────────────────────────────────────────────────────────

func permissionMenuErr(code, key string) error {
	return menuErr(code, agenttext.T(agenttext.ZH, key, nil))
}

// answerPermission 受理对钩子卡的一次点选（也挡住等待期间对别的编号的点选）。调用方持 menuAnswerMu，
// 并处在送达 latch 内。
func (s *ptySession) answerPermission(menuID string, a menuAnswer) error {
	s.convMu.Lock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.convMu.Unlock()
		}
	}
	defer unlock()
	w := s.permWait
	if w == nil || w.id != menuID || !w.opened {
		return permissionMenuErr(wire.MenuReasonChanged, "menu.changed")
	}
	screen, syncing := s.readConvScreen()
	if w.taken || w.goneByInput || !syncing && permissionScreen(s.convVendor, screen) == permissionAtInput {
		return permissionMenuErr(wire.MenuReasonAnswerTaken, "menu.answer_taken")
	}
	switch {
	case w.lost:
		return permissionMenuErr(wire.MenuReasonChanged, "menu.changed")
	case a.index < 0 || a.index >= len(w.options):
		return permissionMenuErr(wire.MenuReasonOutOfRange, "menu.out_of_range")
	case len(a.picks) > 0:
		return permissionMenuErr(wire.MenuReasonPicksInvalid, "menu.single_choice")
	case a.text != "":
		return permissionMenuErr(wire.MenuReasonTextRejected, "menu.no_text")
	}
	var reply string
	switch w.options[a.index].Decision {
	case wire.DecisionAllowOnce:
		reply = `{"decision":"allow"}` + "\n"
	case wire.DecisionDenyOnce:
		reply = `{"decision":"deny"}` + "\n"
	}
	if reply == "" {
		return s.pressPermissionOptionLocked(w, a.index, screen, syncing)
	}
	w.taken = true
	s.notePermissionDrop(w)
	s.markPermissionGoneLocked(w, false)
	conn := w.conn
	unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(permissionWriteWait))
	if _, err := conn.Write([]byte(reply)); err != nil {
		// 钩子没有拿到完整一行，不会输出决定：确定没送出，撤掉这张卡换出新的。
		s.convMu.Lock()
		defer s.convMu.Unlock()
		if s.permWait == w {
			s.handOverPermissionLocked()
		}
		return permissionMenuErr(wire.MenuReasonNotWritten, "menu.reply_failed")
	}
	return nil
}

// pressPermissionOptionLocked 答一个额外选项：屏上仍是这一框、同一组选项才按键，之后关连接让钩子空返回。
func (s *ptySession) pressPermissionOptionLocked(w *permissionWait, index int, screen []byte, syncing bool) error {
	if syncing {
		return permissionMenuErr(wire.MenuReasonBusy, "menu.redrawing")
	}
	m, ok := s.permissionBox(w, screen)
	if !ok || !slices.EqualFunc(m.options, w.options, func(o menuOpt, c wire.ConvOption) bool { return o.index == c.Index && o.label == c.Label }) {
		return permissionMenuErr(wire.MenuReasonChanged, "menu.changed")
	}
	s.noteInput()
	// 先记后写：写失败时可能已经按进去一半，不许重写；宽限过后框还在就移交给读屏那条路。
	w.taken = true
	s.notePermissionDrop(w)
	s.markPermissionGoneLocked(w, false)
	_, err := s.backend().Write(menuKeys(m, index))
	_ = w.conn.Close()
	if err != nil {
		return permissionMenuErr(wire.MenuReasonWriteFailed, "menu.key_failed")
	}
	return nil
}
