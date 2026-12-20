package daemon

import (
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 普通 JSON 上行队列：入队时记时刻与排在前面的对话帧数，写泵开始写某一帧时据此记慢排队日志。

type linkItem struct {
	wire.Frame
	enqueuedAt time.Time
	convAhead  int64
	queuedConv *atomic.Int64
}

type emitTiming struct {
	bytes, status         int
	guard, queue, marshal time.Duration
}

// enqueueOrdinaryJSON makes queue acceptance and its causal watermark one atomic observation.
// status is 0=disconnected, 1=accepted, 2=queue full.
//
// 密钥交付的出口守卫 ⑤ 挂在这里：emit / emitSecretFrame / 将来新增的任何 emitX 最终都汇到这三处
// 最底层入队点之一（另两处是 enqueueOrdinaryBinary 与 eventOutbox.Enqueue），所以绕不过去。
func (l *RelayLink) enqueueOrdinaryJSON(frame wire.Frame) int {
	return l.enqueueScanned(scanEgress(frame, secretExitOrdinaryJSON), 0).status
}

func (l *RelayLink) queueClock() time.Time {
	if l.queueNow != nil {
		return l.queueNow()
	}
	return time.Now()
}

func (l *RelayLink) logSlowLinkItem(item linkItem, depth int, last map[wire.Type]time.Time) {
	now := l.queueClock()
	delay := now.Sub(item.enqueuedAt)
	if l.log == nil || item.enqueuedAt.IsZero() || delay <= 2*time.Second || now.Sub(last[item.Type]) < time.Minute {
		return
	}
	last[item.Type] = now
	l.log.Warn("上行帧排队偏慢", zap.String("type", string(item.Type)), zap.Int("bytes", len(item.Payload)),
		zap.Int64("queueMs", delay.Milliseconds()), zap.Int("depth", depth), zap.Int64("convAhead", item.convAhead))
}

func (l *RelayLink) emitScanned(sf scannedFrame) emitTiming {
	timing := l.enqueueScanned(sf, 0)
	if timing.status == 2 {
		l.noteDroppedWaitFrame(sf)
		if l.log != nil {
			l.log.Warn("上行队列满，丢弃事件", zap.String("type", string(sf.frame.Type)))
		}
	}
	return timing
}

func (l *RelayLink) enqueueOrdinaryJSONForGeneration(frame wire.Frame, gen uint64, exit string) emitTiming {
	return l.enqueueScanned(scanEgress(frame, exit), gen)
}

func (l *RelayLink) enqueueScanned(sf scannedFrame, gen uint64) (timing emitTiming) {
	frame := sf.frame
	queueStart := time.Now()
	timing.guard, timing.bytes = sf.guard, len(frame.Payload)
	defer func() { timing.queue = time.Since(queueStart) }()
	l.mu.Lock()
	defer l.mu.Unlock()
	if gen != 0 && (l.connectionGen != gen || l.tunDone == nil) {
		return timing
	}
	ch := l.send
	if ch == nil {
		return timing
	}
	l.eventCausalMu.Lock()
	defer l.eventCausalMu.Unlock()
	if l.queuedConv == nil {
		l.queuedConv = new(atomic.Int64)
	}
	item := linkItem{Frame: frame, enqueuedAt: l.queueClock(), convAhead: l.queuedConv.Load()}
	if frame.Type == wire.TypeConvSnapshot || frame.Type == wire.TypeConvEvent || frame.Type == wire.TypeConvTurn {
		item.queuedConv = l.queuedConv
		item.queuedConv.Add(1)
	}
	select {
	case ch <- item:
		if state := l.eventCausalState; state != nil && state.jsonCh == ch {
			state.jsonAccepted++
		}
		timing.status = 1
	default:
		if item.queuedConv != nil {
			item.queuedConv.Add(-1)
		}
		timing.status = 2
	}
	return timing
}
