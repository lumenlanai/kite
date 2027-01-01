package relay

// rememberEvent 把一条事件放进最近事件缓存，调用方持 s.mu 写锁。
// 缓存只在读库失败或没查到时兜底：已结束的对话不留；超过上限时就地移出最旧的并清掉引用，
// 只重切片的话，底层数组会继续拖住已经淘汰的事件。
func (s *SessionStore) rememberEvent(event StoredEvent) {
	if sess := s.sessions[event.SessionID]; sess != nil && sess.EndedAt != nil {
		delete(s.hotEvents, event.SessionID)
		return
	}
	buf := s.hotEvents[event.SessionID]
	if over := min(len(buf)+1-s.hotCap, len(buf)); over > 0 {
		kept := copy(buf, buf[over:])
		clear(buf[kept:])
		buf = buf[:kept]
	}
	s.hotEvents[event.SessionID] = append(buf, event)
}

// heldMemory 是一类常驻内容此刻的份数与字节数。
type heldMemory struct {
	Items int
	Bytes int64
}

// heldMemory 统计内存里的最终终端画面与最近事件。字节数只算正文，不含结构本身的开销。
func (s *SessionStore) heldMemory() (screens, events heldMemory) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sess := range s.sessions {
		if sess.TermSnapshot != "" {
			screens.Items++
			screens.Bytes += int64(len(sess.TermSnapshot))
		}
	}
	for _, buf := range s.hotEvents {
		events.Items += len(buf)
		for i := range buf {
			events.Bytes += int64(len(buf[i].Frame.Payload))
		}
	}
	return screens, events
}
