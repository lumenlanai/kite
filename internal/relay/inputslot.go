package relay

import (
	"encoding/base64"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── relay→daemon 输入槽（鼠标送达修复 B）──
//
// 网页一次倒来大量输入（卡顿后积压的鼠标上报一次放行）时，旧做法是每段输入各占发送队列一格，
// 64 格一满就断开**整台机器**的连接，卡顿期间敲的键一起丢。
//
// 输入槽（outInputSlot）是发送队列里一个可续写的元素：两条控制帧之间到达的输入，按会话拼进同一个槽，
// 只占 1 格；任何 JSON 控制帧入队都先把槽关上，之后的输入只能进它后面新开的槽——输入永远不会越过
// 它之前或之后的控制帧，顺序由构造保证（设计 I8）。输入与控制帧本来就在同一条 FIFO 里，不另开车道。
//
// 槽里只合并鼠标移动（末尾那条移动被新的移动替换）；按下 / 松开 / 滚轮 / 键盘一律原样追加。
// 超出上限只拒收超出的那一段，告诉发起的那个网页，不断连。

const (
	// 待写字节上限：每会话、每台机器、整个 relay。
	inputSlotSessionCap = 64 << 10
	inputSlotMachineCap = 1 << 20
	// 写出时每会话每轮最多写 inputSlotRoundBytes，槽里只剩一个会话时放宽到单帧上限。
	inputSlotRoundBytes = 4 << 10
	inputSlotFrameMax   = 16 << 10
	// 带 requestId 的 JSON 输入入队时给控制帧预留的格数。
	inputJSONReserve = 8
	// 一个槽里记下的发起连接（会话 × 连接）个数上限，供断线时限流告知。
	inputSlotOriginsMax = 8
	// 每会话汇总日志的间隔。
	inputStatInterval = time.Minute
)

// inputSlotGlobalCap 是整个 relay 待写输入字节上限；用 var 便于测试注入小值，生产恒为默认值。
var inputSlotGlobalCap int64 = 64 << 20

// inputPendingGlobal 是整个 relay 里所有 daemon 连接尚未写出的输入字节数。
var inputPendingGlobal atomic.Int64

// inputResult 是一次入队的结果。
type inputResult int

const (
	inputQueued  inputResult = iota
	inputFull                // 队列或上限放不下：拒收这一段，不断连
	inputOffline             // 连接已关
)

// code 是回给网页的失败码；空串 = 已入队。
func (r inputResult) code() string {
	switch r {
	case inputFull:
		return "input_queue_full"
	case inputOffline:
		return "machine_offline"
	}
	return ""
}

type inputOrigin struct {
	conn      *wsConn
	sessionID string
}

// inputSlot 是发送队列里一个可续写的输入槽。除 wsConn.sendMu 保护外不被别处触碰。
type inputSlot struct {
	machineID string
	order     []string // 会话在槽里首次出现的顺序
	data      map[string][]byte
	origins   []inputOrigin
}

func (s *inputSlot) noteOrigin(conn *wsConn, sessionID string) {
	if conn == nil {
		return
	}
	for _, o := range s.origins {
		if o.conn == conn && o.sessionID == sessionID {
			return
		}
	}
	if len(s.origins) < inputSlotOriginsMax {
		s.origins = append(s.origins, inputOrigin{conn: conn, sessionID: sessionID})
	}
}

// mergePlan 算出把 data 追加到会话已有字节 cur 的做法：tailAt>=0 表示 cur 末尾那条移动上报（从 tailAt 起）
// 被 repl 替换；否则原样追加。delta 是字节数的净变化。
func mergePlan(cur, data []byte) (tailAt int, repl []byte, delta int) {
	if len(cur) > 0 && len(data) >= 3 && data[0] == 0x1b && len(data) <= mouseScanMax &&
		classifyMouseReport(string(data)) == mouseMove {
		if at := trailingMouseReport(cur); at >= 0 && classifyMouseReport(string(cur[at:])) == mouseMove {
			last := trailingMouseReport(data)
			if last >= 0 {
				repl = data[last:]
				return at, repl, len(repl) - (len(cur) - at)
			}
		}
	}
	return -1, nil, len(data)
}

// inputSlotState 是一条 daemon 连接上输入槽相关的状态，全部由 wsConn.sendMu 保护。
type inputSlotState struct {
	open             *inputSlot // 已入队、还没被写泵取走、之后没有 JSON 帧入队的槽
	live             map[*inputSlot]struct{}
	pendingBySession map[string]int
	pendingTotal     int
	stats            map[string]*inputStat
}

type inputStat struct {
	lastLog       time.Time
	segments      int // 追加的段数
	replaced      int // 被替换掉的移动条数
	rejected      int // 被拒收的段数
	rejectedBytes int
}

func (st *inputStat) idle() bool {
	return st.segments == 0 && st.replaced == 0 && st.rejected == 0
}

// noteInputStat 在 sendMu 下更新某会话的统计，并按每会话每分钟一条把汇总打出去；不逐条打。
func (c *wsConn) noteInputStat(sessionID string, upd func(*inputStat)) {
	if c.inp.stats == nil {
		c.inp.stats = make(map[string]*inputStat)
	}
	st := c.inp.stats[sessionID]
	if st == nil {
		st = &inputStat{lastLog: time.Now()}
		c.inp.stats[sessionID] = st
	}
	upd(st)
	if time.Since(st.lastLog) >= inputStatInterval {
		c.flushInputStat(sessionID, st)
	}
}

func (c *wsConn) flushInputStat(sessionID string, st *inputStat) {
	if !st.idle() && c.log != nil {
		c.log.Info("relay: 输入槽汇总",
			zap.String("session", sessionID), zap.Int("segments", st.segments), zap.Int("movesReplaced", st.replaced),
			zap.Int("rejected", st.rejected), zap.Int("rejectedBytes", st.rejectedBytes))
	}
	*st = inputStat{lastLog: time.Now()}
}

// enqueueTermInput 把一段 PTY 输入并进发送队列的输入槽。
// 同一会话、中间没有控制帧时拼进同一个槽，只占 1 格；放不下（队列满或超上限）只拒收这一段，不断连。
// machineID 只用于没协商二进制的 daemon：写出时回落成带 machineId 的 JSON term.input。
func (c *wsConn) enqueueTermInput(machineID, sessionID string, data []byte, origin *wsConn) inputResult {
	if len(data) == 0 {
		return inputQueued
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	select {
	case <-c.closed:
		return inputOffline
	default:
	}
	slot := c.inp.open
	var cur []byte
	if slot != nil {
		cur = slot.data[sessionID]
	}
	tailAt, repl, delta := mergePlan(cur, data)
	if delta > 0 {
		if c.inp.pendingBySession[sessionID]+delta > inputSlotSessionCap || c.inp.pendingTotal+delta > inputSlotMachineCap {
			c.noteInputStat(sessionID, func(st *inputStat) { st.rejected++; st.rejectedBytes += len(data) })
			return inputFull
		}
		if inputPendingGlobal.Add(int64(delta)) > inputSlotGlobalCap {
			inputPendingGlobal.Add(-int64(delta))
			c.log.Warn("relay: 全局待写输入字节达到上限，拒收", zap.String("session", sessionID), zap.Int("bytes", len(data)))
			c.noteInputStat(sessionID, func(st *inputStat) { st.rejected++; st.rejectedBytes += len(data) })
			return inputFull
		}
	} else {
		inputPendingGlobal.Add(int64(delta))
	}
	if slot == nil {
		if len(c.send) >= cap(c.send) {
			inputPendingGlobal.Add(-int64(delta))
			c.noteInputStat(sessionID, func(st *inputStat) { st.rejected++; st.rejectedBytes += len(data) })
			return inputFull
		}
		slot = &inputSlot{machineID: machineID, data: make(map[string][]byte, 2)}
		c.send <- outMsg{kind: outInputSlot, slot: slot}
		c.inp.open = slot
		if c.inp.live == nil {
			c.inp.live = make(map[*inputSlot]struct{}, 2)
		}
		c.inp.live[slot] = struct{}{}
	}
	if _, seen := slot.data[sessionID]; !seen {
		slot.order = append(slot.order, sessionID)
	}
	if tailAt >= 0 {
		slot.data[sessionID] = append(cur[:tailAt], repl...)
	} else {
		slot.data[sessionID] = append(cur, data...)
	}
	slot.noteOrigin(origin, sessionID)
	if c.inp.pendingBySession == nil {
		c.inp.pendingBySession = make(map[string]int, 4)
	}
	c.inp.pendingBySession[sessionID] += delta
	c.inp.pendingTotal += delta
	c.noteInputStat(sessionID, func(st *inputStat) {
		st.segments++
		if tailAt >= 0 {
			st.replaced++
		}
	})
	return inputQueued
}

// enqueueInputJSON 把一条承载用户输入的 JSON 帧（带 requestId 的 term.input、带代际的回车）塞进发送队列。
// 它们要和这段字节一一对应，不能拼进槽，所以是「关槽的 JSON 帧」，顺序天然保住；但队列已用到 cap-8 时拒收，
// 给控制帧留格子，不因用户输入断连。
func (c *wsConn) enqueueInputJSON(f wire.Frame) inputResult {
	f.Payload = notificationPayloadView(c.notifyRules, f.Type, f.Payload, c.notifySessionCategory)
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	select {
	case <-c.closed:
		return inputOffline
	default:
	}
	if len(c.send) >= cap(c.send)-inputJSONReserve {
		return inputFull
	}
	c.inp.open = nil
	select {
	case c.send <- c.queuedJSON(f):
		if c.observeWebQueue && isQueuedConversation(f.Type) {
			c.queuedConv++
		}
		return inputQueued
	default:
		return inputFull
	}
}

// releaseInputLocked 在连接关闭时作废所有尚未写出的槽：归还字节计数，返回要告知的发起连接。sendMu 下调用。
func (c *wsConn) releaseInputLocked() []inputOrigin {
	var told []inputOrigin
	for s := range c.inp.live {
		for sid, rest := range s.data {
			inputPendingGlobal.Add(-int64(len(rest)))
			s.data[sid] = nil
		}
		for _, o := range s.origins {
			dup := false
			for _, t := range told {
				if t == o {
					dup = true
					break
				}
			}
			if !dup {
				told = append(told, o)
			}
		}
	}
	c.inp.live = nil
	c.inp.open = nil
	c.inp.pendingBySession = nil
	c.inp.pendingTotal = 0
	for sid, st := range c.inp.stats {
		c.flushInputStat(sid, st)
	}
	c.inp.stats = nil
	return told
}

type inputChunk struct {
	sessionID string
	data      []byte
}

// takeInputRound 取走槽里下一轮要写的字节：每个会话最多 inputSlotRoundBytes，轮流；槽里只剩一个会话时
// 放宽到单帧上限。取走即归还计数。槽写完或连接已关时返回空。
func (c *wsConn) takeInputRound(s *inputSlot) []inputChunk {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	select {
	case <-c.closed:
		return nil
	default:
	}
	remaining := 0
	for _, sid := range s.order {
		if len(s.data[sid]) > 0 {
			remaining++
		}
	}
	if remaining == 0 {
		delete(c.inp.live, s)
		return nil
	}
	limit := inputSlotRoundBytes
	if remaining == 1 {
		limit = inputSlotFrameMax
	}
	out := make([]inputChunk, 0, remaining)
	for _, sid := range s.order {
		rest := s.data[sid]
		if len(rest) == 0 {
			continue
		}
		n := min(len(rest), limit)
		out = append(out, inputChunk{sessionID: sid, data: rest[:n]})
		s.data[sid] = rest[n:]
		c.inp.pendingBySession[sid] -= n
		if c.inp.pendingBySession[sid] <= 0 {
			delete(c.inp.pendingBySession, sid)
		}
		c.inp.pendingTotal -= n
		inputPendingGlobal.Add(-int64(n))
	}
	return out
}

// writeInputSlot 把写泵取到的槽逐轮写出。写出格式随 daemon 协商：二进制 [0x02][u16 sidLen][sid][data]，
// 没协商的老 daemon 写 JSON term.input（base64）。daemon 侧不用改。
func (c *wsConn) writeInputSlot(s *inputSlot) bool {
	c.sendMu.Lock()
	if c.inp.open == s {
		c.inp.open = nil
	}
	c.sendMu.Unlock()
	for {
		round := c.takeInputRound(s)
		if len(round) == 0 {
			return true
		}
		for _, ch := range round {
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
			var err error
			if c.termBinary {
				err = c.ws.WriteMessage(websocket.BinaryMessage, wire.EncodeTermInputBinary(ch.sessionID, ch.data))
			} else {
				f, ferr := wire.NewFrame(wire.TypeTermInput, wire.TermInput{
					SessionID: ch.sessionID,
					DataB64:   base64.StdEncoding.EncodeToString(ch.data),
				})
				if ferr != nil {
					continue
				}
				f.MachineID = s.machineID
				err = c.ws.WriteJSON(f)
			}
			if err != nil {
				c.log.Debug("ws 输入槽写出失败", zap.Error(err))
				return false
			}
		}
	}
}
