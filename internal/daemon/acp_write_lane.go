package daemon

import "sync"

// writeLane writes a session's prompts and cancels in admission order. Its
// worker releases the queue lock before calling back into the session.
type writeLane struct {
	mu      sync.Mutex
	queue   []func()
	running bool
	closed  bool
}

func (l *writeLane) submit(write func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.queue = append(l.queue, write)
	if !l.running {
		l.running = true
		go l.drain()
	}
}

func (l *writeLane) drain() {
	for {
		l.mu.Lock()
		if len(l.queue) == 0 {
			l.running = false
			l.mu.Unlock()
			return
		}
		write := l.queue[0]
		l.queue[0] = nil
		l.queue = l.queue[1:]
		l.mu.Unlock()
		write()
	}
}

func (l *writeLane) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	l.queue = nil
}
