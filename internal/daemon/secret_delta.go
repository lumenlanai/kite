package daemon

import (
	"bytes"
	"encoding/json"
	"sync"
	"time"

	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/wire"
)

// secret_delta.go —— 过滤器 ③ 在 turn.delta 文本流上（Kimi ACP 与旧 adapter 的助手正文增量）。
//
// 这几家不经 PTY：助手正文一段段地以 turn.delta 上行，网页把它们接起来显示。一个值被切在几段里时，⑤ 逐帧
// 看都不完整，所以要和终端字节一样按会话过一路流式过滤（secret_output.go）。挂在 ProcSupervisor 的 emit 上：
// 所有会话的帧都经过它，不需要各家各自记得调用。
//
// 同一个会话的其它帧（工具调用、一轮结束……）发出之前，先把这个会话扣住的正文放行，先后顺序不变。
//
// 不按空闲放行（安全复审第 4 轮 N1）：relay 把 turn.delta 落成会话历史（终端字节只直播、不落库），停顿之后
// 先放行的前半截会长期留在历史里、回放与派生都带着它。所以一轮之内扣住的尾巴只在三个时机放行：下一块来了
// 一起判断、同会话出现别的帧、一轮或会话结束。模型正文没有键入回显那样的跟手需求，代价只是最后不到一个值长
// 的字节会稍晚显示。如果其它帧插入值中间，或一轮在值中间结束，剩余字节无法继续等候。

type secretDeltaFunnel struct {
	next adapter.Emit

	mu    sync.Mutex
	pumps map[string]*secretOutputPump
}

// newSecretDeltaFunnel 建一个挂在 next 前面的过滤器；next 为 nil 时返回 nil（emit 也是 nil 安全的）。
func newSecretDeltaFunnel(next adapter.Emit) *secretDeltaFunnel {
	if next == nil {
		return nil
	}
	return &secretDeltaFunnel{next: next, pumps: map[string]*secretOutputPump{}}
}

// emitter 返回经过过滤的上行入口（funnel 为 nil 时 nil）。
func (f *secretDeltaFunnel) emitter() adapter.Emit {
	if f == nil {
		return nil
	}
	return f.emit
}

func (f *secretDeltaFunnel) emit(frame wire.Frame) {
	if frame.Type == wire.TypeTurnDelta {
		var d wire.TurnDelta
		if json.Unmarshal(frame.Payload, &d) == nil && d.SessionID != "" {
			f.pump(d.SessionID).Write([]byte(d.Text))
			return
		}
	} else if frame.Type != wire.TypeTermOutput {
		f.release(frame)
	}
	f.next(frame)
}

// release 放行这一帧所属会话扣住的正文，但不转发这一帧本身。
func (f *secretDeltaFunnel) release(frame wire.Frame) {
	if f == nil {
		return
	}
	for _, sid := range f.pendingFor(frame.Payload) {
		f.settle(sid, frame.Type == wire.TypeSessionDone)
	}
}

// emitSnapshot 是对话快照的出口。快照不经 emit、直接进上行队列（守卫在队列入口扫一次），
// 所以先放行同会话扣住的正文，先后顺序与经 emit 的帧一致。
func (p *ProcSupervisor) emitSnapshot(frame wire.Frame, exit string) emitTiming {
	return p.emitConvScanned(scanEgress(frame, exit))
}

// snapshotExit 是 ACP 会话的快照出口；没接上行队列时为 nil，会话改走普通出口。
func (p *ProcSupervisor) snapshotExit() func(wire.Frame, string) emitTiming {
	if p.emitScanned == nil {
		return nil
	}
	return p.emitSnapshot
}

// emitConvScanned 把已扫描的对话帧放行同会话扣住的正文后交给上行队列。
func (p *ProcSupervisor) emitConvScanned(sf scannedFrame) emitTiming {
	p.deltas.release(sf.frame)
	return p.emitScanned(sf)
}

// emitConv 是对话帧的统一出口：接了上行队列时只扫一次后直接入队；没接队列（单测）时本处扫一次再走普通 emit。
func (p *ProcSupervisor) emitConv(f wire.Frame) emitTiming {
	if p.emitScanned != nil {
		return p.emitConvScanned(scanEgress(f, secretExitScreen))
	}
	start := time.Now()
	out := secretEgressFrame(f, secretExitScreen)
	guard := time.Since(start)
	if p.emit != nil {
		p.emit(out)
	}
	return emitTiming{status: -1, bytes: len(out.Payload), guard: guard}
}

// pendingFor 列出这一帧所属的、有正文过滤器的会话。不整帧解码：大快照帧也会经过这里，而有过滤器的会话
// 很少（只有走 turn.delta 的几家）。帧由 wire.NewFrame 编码，会话号的字段写法固定；认错了只是提前放行一次。
func (f *secretDeltaFunnel) pendingFor(payload []byte) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for sid := range f.pumps {
		if bytes.Contains(payload, []byte(`"sessionId":"`+sid+`"`)) {
			out = append(out, sid)
		}
	}
	return out
}

// forget 会话被移除：放行扣住的正文，丢掉续接原文。没走到 session.done 的会话（异常退出、内部清理）靠它收尾。
func (f *secretDeltaFunnel) forget(sessionID string) {
	if f != nil {
		f.settle(sessionID, true)
	}
}

func (f *secretDeltaFunnel) pump(sessionID string) *secretOutputPump {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pumps[sessionID]
	if p == nil {
		p = newSecretOutputHoldPump(sessionID, secretExitTurnDelta, func(out filteredOutput) {
			if fr, err := wire.NewFrame(wire.TypeTurnDelta, wire.TurnDelta{SessionID: sessionID, Text: string(out.Bytes())}); err == nil {
				f.next(fr)
			}
		})
		f.pumps[sessionID] = p
	}
	return p
}

// settle 放行会话扣住的正文；done 时（会话结束）连同续接原文一起收掉。
func (f *secretDeltaFunnel) settle(sessionID string, done bool) {
	f.mu.Lock()
	p := f.pumps[sessionID]
	if done {
		delete(f.pumps, sessionID)
	}
	f.mu.Unlock()
	if p == nil {
		return
	}
	if done {
		p.Close()
		return
	}
	p.Flush()
}
