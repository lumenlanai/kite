package daemon

import "sync"

// Preserve per-session input order while attachment downloads leave the relay
// reader free to process heartbeats and cancellation. Idle text-only inputs keep
// their existing synchronous behavior. Pending work is bounded per session; a busy
// session cannot consume another session's input slots.
type sessionInputOrder struct {
	mu      sync.Mutex
	tails   map[string]chan struct{}
	counts  map[string]int
	pending int // Ephemeral admission count; reset with the daemon, decremented on completion.
}

func (q *sessionInputOrder) submit(session string, background bool, run func()) bool {
	q.mu.Lock()
	previous := q.tails[session]
	synchronous := previous == nil && !background
	if !synchronous && (q.counts[session] >= 128 || q.pending >= 1024) {
		q.mu.Unlock()
		return false
	}
	if q.tails == nil {
		q.tails = make(map[string]chan struct{})
	}
	done := make(chan struct{})
	q.tails[session] = done
	if q.counts == nil {
		q.counts = make(map[string]int)
	}
	q.counts[session]++
	q.pending++
	q.mu.Unlock()
	work := func() {
		defer func() {
			q.mu.Lock()
			if q.tails[session] == done {
				delete(q.tails, session)
			}
			q.counts[session]--
			q.pending--
			if q.counts[session] == 0 {
				delete(q.counts, session)
			}
			close(done)
			q.mu.Unlock()
		}()
		if previous != nil {
			<-previous
		}
		run()
	}
	if synchronous {
		work()
	} else {
		go work()
	}
	return true
}
