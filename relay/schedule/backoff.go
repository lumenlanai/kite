package schedule

import (
	"math"
	"math/rand/v2"
	"sync"
	"time"
)

type Backoff struct {
	mu                  sync.Mutex
	name                string
	initial, cap, delay time.Duration
	multiplier          float64
	next                time.Time
	random              func() float64
}

func NewBackoff(name string, p RetryPolicy) *Backoff {
	if !namePattern.MatchString(name) || p.InitialInterval <= 0 || p.MaxInterval < p.InitialInterval || math.IsNaN(p.Multiplier) || math.IsInf(p.Multiplier, 0) || p.Multiplier < 1 {
		panic("schedule: invalid backoff")
	}
	return &Backoff{name: name, initial: p.InitialInterval, cap: p.MaxInterval, multiplier: p.Multiplier, random: rand.Float64}
}
func (b *Backoff) Fail(now time.Time) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.delay == 0 {
		b.delay = b.initial
	} else if float64(b.delay)*b.multiplier >= float64(b.cap) {
		b.delay = b.cap
	} else {
		b.delay = time.Duration(float64(b.delay) * b.multiplier)
	}
	scaled := float64(b.delay) * (.8 + .4*b.random())
	wait := b.cap
	if scaled < float64(b.cap) {
		wait = time.Duration(scaled)
	}
	b.next = now.Add(wait)
	return b.next
}
func (b *Backoff) Succeed() { b.mu.Lock(); b.delay = 0; b.next = time.Time{}; b.mu.Unlock() }
func (b *Backoff) Ready(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !now.Before(b.next)
}
