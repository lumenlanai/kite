package daemon

import (
	"bufio"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// `tui-event` 通过本机套接字将正文交给 daemon。
//
// 完成 / 等待事件原来整条追加进会话的私有事件文件，正文（本轮末条回复的摘要、等待内容、后台任务简述）
// 因此落在磁盘上。现在：
//   - 钩子先带会话密钥连本机 socket，把正文交给 daemon（daemon 只放在内存里，按会话 + token + 事件号对上）；
//   - 再往事件文件追加**不带正文**的记录——到达顺序、去重与仲裁仍按原来的文件流程走，一处不改；
//   - socket 连不上就只有不带正文的记录（提醒照常，只是没有摘要；完成摘要另有 transcript 旁路兜底）。
//
// 正文离开 daemon 时与别的上行一样经出口守卫（enqueueOrdinaryJSON / eventOutbox）。

const (
	tuiEventSocketWait = time.Second
	// tuiEventBodyCap 是内存里最多留多少条正文（先进先出）：文件里的记录可能因仲裁被重读几次，所以读到不删。
	tuiEventBodyCap = 256
)

// tuiEventBody 是只走 socket、不落盘的那部分。
type tuiEventBody struct {
	ConvPart         json.RawMessage       `json:"convPart,omitempty"`
	Message          string                `json:"message,omitempty"`
	ModelStopExcerpt string                `json:"modelStopExcerpt,omitempty"`
	Background       []wire.BackgroundTask `json:"background,omitempty"`
	Ask              *convAsk              `json:"ask,omitempty"`
	ToolCall         *convToolCall         `json:"toolCall,omitempty"`
}

type tuiEventAsk struct {
	sessionID  string
	sessionKey string
	token      string
	eventID    string
	body       tuiEventBody
}

func parseTUIEventAsk(line []byte) (tuiEventAsk, bool) {
	var payload struct {
		Ask *struct {
			SessionID  string       `json:"sessionId"`
			SessionKey string       `json:"sessionKey"`
			Token      string       `json:"token"`
			EventID    string       `json:"eventId"`
			Body       tuiEventBody `json:"body"`
		} `json:"kiteTUIEvent"`
	}
	if err := json.Unmarshal(line, &payload); err != nil || payload.Ask == nil {
		return tuiEventAsk{}, false
	}
	a := payload.Ask
	return tuiEventAsk{
		sessionID: strings.TrimSpace(a.SessionID), sessionKey: strings.TrimSpace(a.SessionKey),
		token: strings.TrimSpace(a.Token), eventID: strings.TrimSpace(a.EventID), body: a.Body,
	}, true
}

// tuiEventBodySink 由 RelayLink 实现（转给 supervisor）。
type tuiEventBodySink interface {
	stashTUIEventBody(sessionID, token, eventID string, body tuiEventBody)
}

func (l *RelayLink) stashTUIEventBody(sessionID, token, eventID string, body tuiEventBody) {
	if l != nil && l.sup != nil {
		if len(body.ConvPart) > 0 {
			l.sup.observeOpenCodeConv(sessionID, body.ConvPart)
			return
		}
		l.sup.tuiBodies.put(sessionID, token, eventID, body)
		l.sup.checkSubtaskBackground(sessionID, body.Background)
	}
}

// serveTUIEvent 收一条正文：会话身份核对（与 hello 同一套，含进程树）通过才收。一问一答即收尾。
func (srv *mcpServer) serveTUIEvent(conn net.Conn, ask tuiEventAsk, acceptedAt time.Time) {
	reply := []byte(`{"ok":false}` + "\n")
	if ask.token != "" && ask.eventID != "" {
		if _, err := srv.identities.verifyAt(ask.sessionID, ask.sessionKey, conn, acceptedAt); err == nil {
			if sink, ok := srv.del.(tuiEventBodySink); ok {
				body := ask.body
				body.Message = tuiSummaryText(body.Message, tuiSummaryMaxRunes)
				if len(body.Background) > 10 {
					body.Background = body.Background[:10]
				}
				sink.stashTUIEventBody(ask.sessionID, ask.token, ask.eventID, body)
				reply = []byte(`{"ok":true}` + "\n")
			}
		}
	}
	_ = conn.SetWriteDeadline(time.Now().Add(tuiEventSocketWait))
	_, _ = conn.Write(reply)
}

// ── OpenCode 2.x 插件桥：每个会话一条常驻连接 ──
//
// 问候帧 `{"kiteTUIBridge":{sessionId, sessionKey, token}}` 核对身份（与 kiteTUIEvent 同一套）后，
// 连接上一行一条：插件 → daemon 是 conv-part / switch-result，daemon → 插件是 switch-model 命令。

type tuiBridgeAsk struct {
	sessionID  string
	sessionKey string
	token      string
}

func parseTUIBridgeAsk(line []byte) (tuiBridgeAsk, bool) {
	var payload struct {
		Ask *struct {
			SessionID  string `json:"sessionId"`
			SessionKey string `json:"sessionKey"`
			Token      string `json:"token"`
		} `json:"kiteTUIBridge"`
	}
	if err := json.Unmarshal(line, &payload); err != nil || payload.Ask == nil {
		return tuiBridgeAsk{}, false
	}
	a := payload.Ask
	return tuiBridgeAsk{sessionID: strings.TrimSpace(a.SessionID), sessionKey: strings.TrimSpace(a.SessionKey), token: strings.TrimSpace(a.Token)}, true
}

// tuiBridgeSink 由 RelayLink 实现（转给 supervisor）。
type tuiBridgeSink interface {
	attachOpenCodeBridge(sessionID string, b *openCodeBridge) bool
	openCodeBridgeLine(sessionID string, b *openCodeBridge, line []byte)
	detachOpenCodeBridge(sessionID string, b *openCodeBridge)
}

func (l *RelayLink) attachOpenCodeBridge(sessionID string, b *openCodeBridge) bool {
	return l != nil && l.sup != nil && l.sup.attachOpenCodeBridge(sessionID, b)
}

func (l *RelayLink) openCodeBridgeLine(sessionID string, b *openCodeBridge, line []byte) {
	if l != nil && l.sup != nil {
		l.sup.openCodeBridgeLine(sessionID, b, line)
	}
}

func (l *RelayLink) detachOpenCodeBridge(sessionID string, b *openCodeBridge) {
	if l != nil && l.sup != nil {
		l.sup.detachOpenCodeBridge(sessionID, b)
	}
}

// serveTUIBridge 身份核对通过后一直读到连接关闭（桥退出 / daemon 关掉连接）。r 是首行之后的同一个读缓冲。
func (srv *mcpServer) serveTUIBridge(conn net.Conn, r *bufio.Reader, ask tuiBridgeAsk, acceptedAt time.Time) {
	sink, ok := srv.del.(tuiBridgeSink)
	b := &openCodeBridge{conn: conn}
	if !ok || ask.token == "" {
		_ = b.send(map[string]bool{"ok": false})
		return
	}
	if _, err := srv.identities.verifyAt(ask.sessionID, ask.sessionKey, conn, acceptedAt); err != nil || !sink.attachOpenCodeBridge(ask.sessionID, b) {
		_ = b.send(map[string]bool{"ok": false})
		return
	}
	defer sink.detachOpenCodeBridge(ask.sessionID, b)
	_ = b.send(map[string]bool{"ok": true})
	for {
		line, err := readTUIBridgeLine(r)
		if err != nil {
			return
		}
		if len(line) > 0 {
			sink.openCodeBridgeLine(ask.sessionID, b, line)
		}
	}
}

// readTUIBridgeLine 读一行，单行上限与 tui-event 的载荷一致；超长的行整行丢掉（插件那边超了改发 replay）。
func readTUIBridgeLine(r *bufio.Reader) ([]byte, error) {
	var buf []byte
	over := false
	for {
		chunk, err := r.ReadSlice('\n')
		if !over && len(buf)+len(chunk) <= tuiEventMaxPayloadBytes+1 {
			buf = append(buf, chunk...)
		} else {
			over, buf = true, nil
		}
		switch err {
		case nil:
			if over {
				return nil, nil
			}
			return []byte(strings.TrimSpace(string(buf))), nil
		case bufio.ErrBufferFull:
			continue
		default:
			return nil, err
		}
	}
}

// ── 工具信号（LIVE）：Claude 执行钩子 → 本机 socket → 对话投影的进行中层 ──────────────────
//
// 不写任何文件：信号只走这条 socket，daemon 收到就在该会话投影的锁内合并；连不上就丢这一条，
// 退化为等记录（I9）。

// toolSignalSocketWait 比正文的 1 s 短：钩子在工具的关键路径旁边，宁可丢一条。
const toolSignalSocketWait = 200 * time.Millisecond

type toolSignalAsk struct {
	sessionID  string
	sessionKey string
	sig        convproj.ToolSignal
}

func parseToolSignalAsk(line []byte) (toolSignalAsk, bool) {
	var payload struct {
		Ask *struct {
			SessionID  string              `json:"sessionId"`
			SessionKey string              `json:"sessionKey"`
			Signal     convproj.ToolSignal `json:"signal"`
		} `json:"kiteToolSignal"`
	}
	if err := json.Unmarshal(line, &payload); err != nil || payload.Ask == nil {
		return toolSignalAsk{}, false
	}
	a := payload.Ask
	return toolSignalAsk{sessionID: strings.TrimSpace(a.SessionID), sessionKey: strings.TrimSpace(a.SessionKey), sig: a.Signal}, true
}

// toolSignalSink 由 RelayLink 实现（转给 supervisor）。
type toolSignalSink interface {
	observeToolSignal(sessionID string, sig convproj.ToolSignal)
}

func (l *RelayLink) observeToolSignal(sessionID string, sig convproj.ToolSignal) {
	if l != nil && l.sup != nil {
		l.sup.observeToolSignal(sessionID, sig)
	}
}

// serveToolSignal 收一条工具信号：会话身份核对（与 hello 同一套，含进程树）通过才收。一问一答即收尾。
func (srv *mcpServer) serveToolSignal(conn net.Conn, ask toolSignalAsk, acceptedAt time.Time) {
	reply := []byte(`{"ok":false}` + "\n")
	if _, err := srv.identities.verifyAt(ask.sessionID, ask.sessionKey, conn, acceptedAt); err == nil {
		if sink, ok := srv.del.(toolSignalSink); ok {
			if link, ok := srv.del.(*RelayLink); ok && link.sup != nil && ask.sig.Event == convproj.ToolPre {
				link.sup.confirmEnterTurn(ask.sessionID)
			}
			sink.observeToolSignal(ask.sessionID, ask.sig)
			reply = []byte(`{"ok":true}` + "\n")
		}
	}
	_ = conn.SetWriteDeadline(time.Now().Add(toolSignalSocketWait))
	_, _ = conn.Write(reply)
}

// sendToolSignal 是钩子一侧：把信号交给 daemon。环境里没有会话身份、连不上或被拒都返回 false。
func sendToolSignal(socket, sessionID, sessionKey string, sig convproj.ToolSignal) bool {
	if socket == "" || sessionID == "" || sessionKey == "" {
		return false
	}
	line, err := json.Marshal(map[string]any{"kiteToolSignal": map[string]any{
		"sessionId": sessionID, "sessionKey": sessionKey, "signal": sig,
	}})
	if err != nil {
		return false
	}
	conn, err := net.DialTimeout("unix", socket, toolSignalSocketWait)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(toolSignalSocketWait))
	if _, err := conn.Write(append(line, '\n')); err != nil {
		return false
	}
	buf := make([]byte, 64)
	n, _ := conn.Read(buf)
	var reply struct {
		OK bool `json:"ok"`
	}
	return json.Unmarshal([]byte(strings.TrimSpace(string(buf[:n]))), &reply) == nil && reply.OK
}

// tuiEventBodies 是内存里的正文表。
type tuiEventBodies struct {
	mu    sync.Mutex
	byKey map[string]tuiEventBody
	order []string
}

func tuiEventBodyKey(sessionID, token, eventID string) string {
	return sessionID + "\x00" + token + "\x00" + eventID
}

func (t *tuiEventBodies) put(sessionID, token, eventID string, body tuiEventBody) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byKey == nil {
		t.byKey = map[string]tuiEventBody{}
	}
	key := tuiEventBodyKey(sessionID, token, eventID)
	if _, ok := t.byKey[key]; !ok {
		t.order = append(t.order, key)
	}
	t.byKey[key] = body
	for len(t.order) > tuiEventBodyCap {
		delete(t.byKey, t.order[0])
		t.order = t.order[1:]
	}
}

// fill 给文件里读出的记录补上正文（找不到就保持没有正文）。
func (t *tuiEventBodies) fill(sessionID string, record *tuiCompletionRecord) {
	if t == nil || record == nil {
		return
	}
	t.mu.Lock()
	body, ok := t.byKey[tuiEventBodyKey(sessionID, record.Token, record.EventID)]
	t.mu.Unlock()
	if !ok {
		return
	}
	if record.Message == "" {
		record.Message = body.Message
	}
	if record.ModelStop != nil && record.ModelStop.Excerpt == "" {
		record.ModelStop.Excerpt = body.ModelStopExcerpt
	}
	if record.Ask == nil {
		record.Ask = body.Ask
	}
	if record.ToolCall == nil {
		record.ToolCall = body.ToolCall
	}
	if len(body.Background) > 0 {
		// 文件里只留了类型与状态；简述从内存补回（按位置对应，条数不一致就整份换成内存里的）。
		if len(record.Background) == len(body.Background) {
			for i := range record.Background {
				record.Background[i].Description = body.Background[i].Description
			}
		} else {
			record.Background = append([]wire.BackgroundTask(nil), body.Background...)
		}
	}
}

// dropSession 会话结束时清掉它的正文。
func (t *tuiEventBodies) dropSession(sessionID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	prefix := sessionID + "\x00"
	kept := t.order[:0]
	for _, key := range t.order {
		if strings.HasPrefix(key, prefix) {
			delete(t.byKey, key)
			continue
		}
		kept = append(kept, key)
	}
	t.order = kept
}

// sendTUIEventBody 是钩子一侧：把正文交给 daemon。环境里没有会话身份、连不上或被拒都返回 false。
func sendTUIEventBody(socket, sessionID, sessionKey, token string, record tuiCompletionRecord) bool {
	if socket == "" || sessionID == "" || sessionKey == "" || record.EventID == "" {
		return false
	}
	body := tuiEventBody{ConvPart: record.ConvPart, Message: record.Message, Background: record.Background, Ask: record.Ask, ToolCall: record.ToolCall}
	if record.ModelStop != nil {
		body.ModelStopExcerpt = record.ModelStop.Excerpt
	}
	if body.Message == "" && body.ModelStopExcerpt == "" && len(body.Background) == 0 && body.Ask == nil && body.ToolCall == nil && len(body.ConvPart) == 0 {
		return true
	}
	line, err := json.Marshal(map[string]any{"kiteTUIEvent": map[string]any{
		"sessionId": sessionID, "sessionKey": sessionKey, "token": token, "eventId": record.EventID, "body": body,
	}})
	if err != nil {
		return false
	}
	conn, err := net.DialTimeout("unix", socket, tuiEventSocketWait)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(tuiEventSocketWait))
	if _, err := conn.Write(append(line, '\n')); err != nil {
		return false
	}
	buf := make([]byte, 64)
	n, _ := conn.Read(buf)
	var reply struct {
		OK bool `json:"ok"`
	}
	return json.Unmarshal([]byte(strings.TrimSpace(string(buf[:n]))), &reply) == nil && reply.OK
}

// stripTUIEventBody 去掉记录里的正文，只留落盘也无妨的部分。
func stripTUIEventBody(record tuiCompletionRecord) tuiCompletionRecord {
	record.Message = ""
	if record.ModelStop != nil {
		copy := *record.ModelStop
		copy.Excerpt = ""
		record.ModelStop = &copy
	}
	record.Ask, record.ToolCall = nil, nil
	if len(record.Background) > 0 {
		bg := make([]wire.BackgroundTask, len(record.Background))
		for i, task := range record.Background {
			task.Description = ""
			bg[i] = task
		}
		record.Background = bg
	}
	return record
}
