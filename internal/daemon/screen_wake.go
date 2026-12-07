package daemon

import (
	"sync"
)

// screenWake 是「屏幕模型又吃了一批输出」的广播：等待方先取 next()，再读屏，读到不满足就等这个 channel 或截止时间，
// 先取后读保证读屏之后、等待之前到来的那批输出不会漏掉。
type screenWake struct {
	mu sync.Mutex
	ch chan struct{}
}

func (w *screenWake) next() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ch == nil {
		w.ch = make(chan struct{})
	}
	return w.ch
}

func (w *screenWake) broadcast() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ch != nil {
		close(w.ch)
		w.ch = nil
	}
}
