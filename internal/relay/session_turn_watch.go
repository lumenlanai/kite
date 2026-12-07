package relay

import "sync"

// session_turn_watch.go —— 等某个会话「这一轮回复完」。
//
// 主持在自己这一轮里结束行动或交接主持时，要关的恰好是它自己：现在就关会把它还没说完的回复截断。
// 一轮的结束是 turn.done 落进会话历史那一刻，所以信号挂在仓储的写入口（Append / AppendDurable）：
// 实时上行与可靠收件箱两条落库路径都经过这里，不会漏。

// turnDoneWatch 记着谁在等哪个会话的下一次 turn.done。零值可用。
type turnDoneWatch struct {
	mu      sync.Mutex
	waiters map[string]map[chan struct{}]struct{}
}

// watch 登记一个等待者。必须在「这一轮还没结束」时登记（调用方正处在这一轮里），
// 登记之前已经落下的 turn.done 不会补发。cancel 幂等，等完必须调。
func (w *turnDoneWatch) watch(sessionID string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	w.mu.Lock()
	if w.waiters == nil {
		w.waiters = map[string]map[chan struct{}]struct{}{}
	}
	if w.waiters[sessionID] == nil {
		w.waiters[sessionID] = map[chan struct{}]struct{}{}
	}
	w.waiters[sessionID][ch] = struct{}{}
	w.mu.Unlock()
	return ch, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.waiters[sessionID], ch)
		if len(w.waiters[sessionID]) == 0 {
			delete(w.waiters, sessionID)
		}
	}
}

func (w *turnDoneWatch) signal(sessionID string) {
	defer sessionTidyNotifierSA.Notify(sessionTidyKeySA{w, sessionID})
	w.mu.Lock()
	defer w.mu.Unlock()
	for ch := range w.waiters[sessionID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// WatchTurnDone 等该会话下一次 turn.done 落库。
func (s *SessionStore) WatchTurnDone(sessionID string) (<-chan struct{}, func()) {
	return s.turnWatch.watch(sessionID)
}
