package daemon

import (
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// OpenCode 2.x 的输入就绪与提交状态以插件桥事件为准。
//
// 三个平台同一个来源：桥连上（问候帧身份核对通过）= 插件在跑、输入框能收；根会话每一条
// `session.inbox.enqueued` 都把计数加一，送达事务按「回车之后计数变大」确认这一条被 OpenCode 收下。
// 桥断开时不能发，等着的换模型请求按没能确认收尾（B4）；对话结束时 daemon 关掉连接，桥随即退出（B5、W9）。

// openCodeBridge 是一条已核对身份的插件桥连接。daemon → 插件的命令都从这里写出去。
type openCodeBridge struct {
	conn net.Conn
	wmu  sync.Mutex
}

func (b *openCodeBridge) send(v any) bool {
	line, err := json.Marshal(v)
	if err != nil {
		return false
	}
	b.wmu.Lock()
	defer b.wmu.Unlock()
	_ = b.conn.SetWriteDeadline(time.Now().Add(tuiEventSocketWait))
	_, err = b.conn.Write(append(line, '\n'))
	return err == nil
}

// openCodeSwitchReply 是插件回的一条 switch-result。
type openCodeSwitchReply struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
	Model  *struct {
		ProviderID string `json:"providerID"`
		ID         string `json:"id"`
		Variant    string `json:"variant"`
	} `json:"model"`
}

// openCodeInputState 读这个会话的「可以发」与已收下的条数。不是 OpenCode 2.x 会话时恒为 (false, 0)。
func openCodeInputState(ps *ptySession) (ready bool, enqueued uint64) {
	if ps == nil || ps.openCodeConv == nil {
		return false, 0
	}
	st := ps.openCodeConv
	st.bmu.Lock()
	defer st.bmu.Unlock()
	return st.bridge != nil, st.enqueued
}

// noteBridge 换上（up=true，新的顶掉旧的）或撤下 b。撤下的只能是当前那一条：被顶掉的旧桥迟到的断开不影响新桥。
func (st *openCodeConvState) noteBridge(b *openCodeBridge, up bool) {
	st.bmu.Lock()
	old := st.bridge
	var waits map[string]chan openCodeSwitchReply
	switch {
	case up:
		st.bridge = b
		if old != nil && old != b {
			waits, st.switchWaits = st.switchWaits, nil
		}
	case old == b:
		st.bridge = nil
		waits, st.switchWaits = st.switchWaits, nil
	default:
		old = nil
	}
	for _, ch := range waits {
		close(ch) // 桥断了：等着的换模型请求一律没能确认（B4）
	}
	st.bmu.Unlock()
	if up && old != nil && old != b {
		_ = old.conn.Close()
	}
}

// noteEnqueued 记下根会话的一条 session.inbox.enqueued。
func (st *openCodeConvState) noteEnqueued() {
	st.bmu.Lock()
	st.enqueued++
	st.bmu.Unlock()
}

// closeBridge 对话结束：关掉连接，桥读到连接关闭立即退出（B5）。
func (st *openCodeConvState) closeBridge() {
	st.bmu.Lock()
	b := st.bridge
	st.bridge = nil
	for _, ch := range st.switchWaits {
		close(ch)
	}
	st.switchWaits = nil
	st.bmu.Unlock()
	if b != nil {
		_ = b.conn.Close()
	}
}

// sendSwitch 经当前桥发一条换模型命令，返回收结果用的通道；桥不在时返回 nil。
func (st *openCodeConvState) sendSwitch(requestID string, cmd map[string]any) chan openCodeSwitchReply {
	st.bmu.Lock()
	b := st.bridge
	if b == nil {
		st.bmu.Unlock()
		return nil
	}
	ch := make(chan openCodeSwitchReply, 4)
	if st.switchWaits == nil {
		st.switchWaits = map[string]chan openCodeSwitchReply{}
	}
	st.switchWaits[requestID] = ch
	st.bmu.Unlock()
	if !b.send(cmd) {
		st.forgetSwitch(requestID)
		return nil
	}
	return ch
}

func (st *openCodeConvState) forgetSwitch(requestID string) {
	st.bmu.Lock()
	delete(st.switchWaits, requestID)
	st.bmu.Unlock()
}

// noteSwitchResult 把插件的一条 switch-result 交给等着的那次事务；没人等就丢掉。
func (st *openCodeConvState) noteSwitchResult(requestID string, reply openCodeSwitchReply) {
	// 发送与关闭都在 bmu 内：桥断开时关通道，不会撞上这里的发送。
	st.bmu.Lock()
	defer st.bmu.Unlock()
	if ch := st.switchWaits[requestID]; ch != nil {
		select {
		case ch <- reply:
		default:
		}
	}
}

// openCodeConvFor 取会话的 OpenCode 2.x 投影状态；不是这类会话返回 nil。
func (p *ProcSupervisor) openCodeConvFor(sessionID string) *openCodeConvState {
	p.mu.Lock()
	s, ok := p.sessions[sessionID].(*ptySession)
	p.mu.Unlock()
	if !ok || s.openCodeConv == nil {
		return nil
	}
	return s.openCodeConv
}

// attachOpenCodeBridge 是 B1：问候帧核对通过，记下这条桥（新的顶掉旧的），此后「可以发」。
func (p *ProcSupervisor) attachOpenCodeBridge(sessionID string, b *openCodeBridge) bool {
	st := p.openCodeConvFor(sessionID)
	if st == nil {
		return false
	}
	st.noteBridge(b, true)
	return true
}

// detachOpenCodeBridge 是 B4：桥断开（子进程退出或连接被关）。
func (p *ProcSupervisor) detachOpenCodeBridge(sessionID string, b *openCodeBridge) {
	if st := p.openCodeConvFor(sessionID); st != nil {
		st.noteBridge(b, false)
	}
}

// openCodeBridgeLine 分派桥上的一行：conv-part 照逐事件那条路进投影，switch-result 交给等着的换模型事务。
// 被顶掉的旧桥上迟到的行一律不收。
func (p *ProcSupervisor) openCodeBridgeLine(sessionID string, b *openCodeBridge, line []byte) {
	st := p.openCodeConvFor(sessionID)
	if st == nil {
		return
	}
	st.bmu.Lock()
	current := st.bridge == b
	st.bmu.Unlock()
	if !current {
		return
	}
	var head struct {
		Kind      string `json:"kind"`
		RequestID string `json:"requestId"`
	}
	if json.Unmarshal(line, &head) != nil {
		return
	}
	switch head.Kind {
	case "conv-part":
		p.observeOpenCodeConv(sessionID, line)
	case "model-state":
		// 起会话与每次 session.model.selected 后插件读到的实际模型与深度（C8 / M5）：只收根会话的。
		var ms struct {
			SessionID string `json:"sessionID"`
			Model     *struct {
				ProviderID string `json:"providerID"`
				ID         string `json:"id"`
				Variant    string `json:"variant"`
			} `json:"model"`
		}
		if json.Unmarshal(line, &ms) != nil || ms.Model == nil || ms.Model.ProviderID == "" || ms.Model.ID == "" {
			return
		}
		p.mu.Lock()
		root := p.sessMeta[sessionID].archiveID
		p.mu.Unlock()
		// 插件只为根会话发这一行；根会话 id 经 native-session 那条另起进程的路登记，可能比桥上这行晚到，
		// 所以还没登记时也收，登记过就必须对上。
		if !openCode2SessionIDRe.MatchString(ms.SessionID) || root != "" && ms.SessionID != root {
			return
		}
		effort := strings.TrimSpace(ms.Model.Variant)
		if !wire.EffortValueValid(effort) {
			effort = ""
		}
		p.readbackOpenCodeOptions(sessionID, ms.Model.ProviderID+"/"+ms.Model.ID, effort, time.Now().UTC())
	case "usage":
		if v, ok := openCodeUsageLine(sessionID, line); ok {
			p.emitNativeUsage(v)
		}
	case "switch-result":
		var reply openCodeSwitchReply
		if head.RequestID != "" && json.Unmarshal(line, &reply) == nil {
			st.noteSwitchResult(head.RequestID, reply)
		}
	}
}

// openCodeUsageLine 解插件转出的一次模型调用用量（OpenCode 2.x 的 session.step.ended）。
// 桶的口径（opencode 2.2.6 实录，testdata/opencode-2.2.6-bridge.jsonl）：input 不含缓存读，
// reasoning 不含在 output 里——这里把它并进输出，推理另记子项，与其它家一致。
// 一个云鸢会话记一条（含子会话），按「会话 / 消息 / 第几步」去重；cost 是 OpenCode 自报的金额。
func openCodeUsageLine(sessionID string, line []byte) (wire.SessionUsage, bool) {
	var v struct {
		SessionID string `json:"sessionID"`
		MessageID string `json:"messageID"`
		Step      int    `json:"step"`
		Model     *struct {
			ProviderID string `json:"providerID"`
			ID         string `json:"id"`
		} `json:"model"`
		Cost   *float64 `json:"cost"`
		Tokens *struct {
			Input     int64 `json:"input"`
			Output    int64 `json:"output"`
			Reasoning int64 `json:"reasoning"`
			Cache     struct {
				Read  int64 `json:"read"`
				Write int64 `json:"write"`
			} `json:"cache"`
		} `json:"tokens"`
		At int64 `json:"at"`
	}
	if sessionID == "" || json.Unmarshal(line, &v) != nil || v.Tokens == nil || v.At <= 0 || v.Step <= 0 ||
		!openCode2SessionIDRe.MatchString(v.SessionID) || len(v.MessageID) > 128 {
		return wire.SessionUsage{}, false
	}
	t := v.Tokens
	if t.Input < 0 || t.Output < 0 || t.Reasoning < 0 || t.Cache.Read < 0 || t.Cache.Write < 0 {
		return wire.SessionUsage{}, false
	}
	model := ""
	if v.Model != nil && v.Model.ID != "" {
		model = strings.TrimSpace(v.Model.ProviderID + "/" + v.Model.ID)
		if len(model) > 80 {
			model = ""
		}
	}
	var cost *float64
	if v.Cost != nil && *v.Cost >= 0 && *v.Cost < 1e6 {
		c := *v.Cost
		cost = &c
	}
	return wire.SessionUsage{
		SessionID: sessionID, NativeSessionID: sessionID,
		EventID: "oc:" + v.SessionID + ":" + v.MessageID + ":" + strconv.Itoa(v.Step),
		Kind:    "message", Source: wire.UsageSourceOpenCodePlugin, Model: model,
		Usage:        &wire.Usage{InputTokens: t.Input, OutputTokens: t.Output + t.Reasoning, CacheReadTokens: t.Cache.Read, CacheCreationTokens: t.Cache.Write, ReasoningTokens: t.Reasoning},
		EstimatedUSD: cost, At: time.UnixMilli(v.At).UTC(),
	}, true
}
