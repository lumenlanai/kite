package ledgerredis

import (
	"errors"
	"sync"
	"time"
)

type breakerState uint8

const (
	breakerClosed breakerState = iota
	breakerOpen
	breakerHalfOpen
)

type breakerTicket struct {
	generation uint64
	probe      bool
}

// One half-open caller owns a probe; a late result from the previous generation
// cannot close/reopen a newer circuit. No timer or goroutine belongs to it.
type circuitBreaker struct {
	mu                  sync.Mutex
	state               breakerState
	failures, threshold int
	every               time.Duration
	next                time.Time
	generation          uint64
}

func newCircuitBreaker(failures int, every time.Duration) (*circuitBreaker, error) {
	if failures <= 0 || every <= 0 {
		return nil, errors.New("ledgerredis: invalid circuit breaker")
	}
	return &circuitBreaker{threshold: failures, every: every}, nil
}

func (b *circuitBreaker) allow(now time.Time) (breakerTicket, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case breakerOpen:
		if now.Before(b.next) {
			return breakerTicket{}, false
		}
		b.state = breakerHalfOpen
		return breakerTicket{generation: b.generation, probe: true}, true
	case breakerHalfOpen:
		return breakerTicket{}, false
	default:
		return breakerTicket{generation: b.generation}, true
	}
}

func (b *circuitBreaker) finish(ticket breakerTicket, now time.Time, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ticket.generation != b.generation {
		return
	}
	if ticket.probe {
		if b.state != breakerHalfOpen {
			return
		}
		b.generation++
		if err == nil {
			b.state = breakerClosed
			b.failures = 0
			return
		}
		b.state = breakerOpen
		b.next = now.Add(b.every)
		return
	}
	if b.state != breakerClosed {
		return
	}
	if err == nil {
		b.failures = 0
		return
	}
	b.failures++
	if b.failures >= b.threshold {
		b.state = breakerOpen
		b.next = now.Add(b.every)
		b.generation++
	}
}

func (b *circuitBreaker) status() breakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *circuitBreaker) trip(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = breakerOpen
	b.generation++
	b.next = now.Add(b.every)
}

func (b *circuitBreaker) normal() (breakerTicket, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return breakerTicket{generation: b.generation}, b.state == breakerClosed
}
