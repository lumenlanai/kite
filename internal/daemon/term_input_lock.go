package daemon

import (
	"regexp"
	"sync"
)

// termInputBufMax 是锁期间缓冲观看者按键的上限（(a)）。超了不丢字节，而是让本次发送提前收尾、稍后重来。
const termInputBufMax = 64 << 10

// termInputLock 是会话级「输入锁」：daemon 是 PTY 的唯一写者，送达事务持锁期间，
// 观看者（网页终端、别的设备）的按键不进 PTY，也不拒收——全部按原序缓冲，放回草稿后原序重放。
// 锁期间不向观看者推 PTY 画面（模拟器照常吃字节），解锁时补发一次整屏。
type termInputLock struct {
	mu          sync.Mutex
	held        bool
	buf         []byte
	over        bool // 缓冲超过 termInputBufMax：事务看到后提前收尾
	forceQueued bool // 本批按键里有 Claude 强制送达，成功重放后处理钩子待取的消息

	persist func([]byte) // 每次追加按键后落盘（锁日志）；事务期间设置
}

func (l *termInputLock) setPersist(f func([]byte)) {
	l.mu.Lock()
	l.persist = f
	l.mu.Unlock()
}

// acquire 上锁；已被别的事务持有时返回 false（同一会话的送达本来就由单 worker 串行，这里是底线）。
func (l *termInputLock) acquire() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held {
		return false
	}
	l.held, l.buf, l.over, l.forceQueued = true, nil, false, false
	return true
}

// buffer 在锁持有时把按键记进缓冲并返回 true；没上锁返回 false，由调用方直接写 PTY。
func (l *termInputLock) buffer(data []byte, received ...func()) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return false
	}
	for _, note := range received {
		if note != nil {
			note()
		}
	}
	l.buf = append(l.buf, data...)
	if len(l.buf) > termInputBufMax {
		l.over = true
	}
	if l.persist != nil {
		l.persist(append([]byte(nil), l.buf...))
	}
	return true
}

// overflowed 报告缓冲是否已超过上限。
func (l *termInputLock) overflowed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.over
}

// drain 取走缓冲的按键但保持上锁——重放期间新到的按键还要排在后面，所以要循环 drain 到空再 release。
func (l *termInputLock) drain() ([]byte, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out, forceQueued := l.buf, l.forceQueued
	l.buf, l.forceQueued = nil, false
	return out, forceQueued
}

// release 解锁。必须在 drain 到空之后调用，且与「缓冲是否为空」的判断在同一把锁里，
// 否则重放与解锁之间到的按键会掉进缺口。返回 false 表示缓冲里还有字节，调用方应继续 drain。
func (l *termInputLock) release() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buf) > 0 {
		return false
	}
	l.held, l.over = false, false
	return true
}

// bufferViewerInput 是 WriteTermInput 的入口：锁在持有时把观看者按键缓冲起来（返回 true），否则让它直接写 PTY。
var terminalReplyFrames = regexp.MustCompile(`^(?:\x1b\[[0-9]+;[0-9]+R|\x1b\[[?>][0-9;]*c)+$`)

func terminalReplyOnly(data []byte) bool {
	return terminalReplyFrames.Match(data)
}

func (s *ptySession) bufferViewerInput(data []byte, forceQueued bool) bool {
	if terminalReplyOnly(data) {
		return false
	}
	return s.inputLock.buffer(data, func() {
		s.noteRawInput()
		s.inputLock.forceQueued = s.inputLock.forceQueued || forceQueued
	})
}
