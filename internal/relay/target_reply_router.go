package relay

import "sync"

// targetReplyRouter owns the common bounded, one-shot request/reply mechanism.
// Each operation retains its response type, capacity, deadline and permission
// checks; a reply from another machine never consumes the legitimate waiter.
type targetPending[T any] struct {
	machineID string
	response  chan T
}
type targetReplyRouter[T any] struct {
	mu        sync.Mutex
	m         map[string]targetPending[T]
	capacity  int
	requestID func(T) string
}

func newTargetReplyRouter[T any](capacity int, requestID func(T) string) *targetReplyRouter[T] {
	return &targetReplyRouter[T]{m: make(map[string]targetPending[T]), capacity: capacity, requestID: requestID}
}
func (r *targetReplyRouter[T]) register(reqID, machineID string) (chan T, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.m) >= r.capacity {
		return nil, false
	}
	if _, exists := r.m[reqID]; exists {
		return nil, false
	}
	ch := make(chan T, 1)
	r.m[reqID] = targetPending[T]{machineID: machineID, response: ch}
	return ch, true
}
func (r *targetReplyRouter[T]) cancel(reqID string) { r.mu.Lock(); delete(r.m, reqID); r.mu.Unlock() }
func (r *targetReplyRouter[T]) deliver(machineID string, response T) bool {
	id := r.requestID(response)
	r.mu.Lock()
	pending, found := r.m[id]
	if found && pending.machineID == machineID {
		delete(r.m, id)
	} else {
		found = false
	}
	r.mu.Unlock()
	if !found {
		return false
	}
	pending.response <- response
	return true
}
