package schedule

import (
	"context"
	"errors"
	"sync"
	"time"
)

type Notifier[K comparable] struct {
	mu   sync.Mutex
	name string
	subs map[K]map[chan struct{}]struct{}
}

func NewNotifier[K comparable](name string) *Notifier[K] {
	if !namePattern.MatchString(name) {
		panic("schedule: invalid notifier name")
	}
	return &Notifier[K]{name: name, subs: make(map[K]map[chan struct{}]struct{})}
}
func (n *Notifier[K]) Notify(k K) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for ch := range n.subs[k] {
		close(ch)
	}
	delete(n.subs, k)
}
func (n *Notifier[K]) subscribe(k K) (chan struct{}, func()) {
	ch := make(chan struct{})
	n.mu.Lock()
	if n.subs[k] == nil {
		n.subs[k] = make(map[chan struct{}]struct{})
	}
	n.subs[k][ch] = struct{}{}
	n.mu.Unlock()
	return ch, func() {
		n.mu.Lock()
		delete(n.subs[k], ch)
		if len(n.subs[k]) == 0 {
			delete(n.subs, k)
		}
		n.mu.Unlock()
	}
}
func (n *Notifier[K]) Wait(ctx context.Context, k K, check func(context.Context) (bool, error), fallback time.Duration) error {
	if check == nil || fallback < 0 || (fallback > 0 && fallback < time.Second) {
		return errors.New("schedule: notifier fallback must be zero or at least one second")
	}
	var tick <-chan time.Time
	if fallback > 0 {
		t := time.NewTicker(fallback)
		defer t.Stop()
		tick = t.C
	}
	for {
		ch, unsubscribe := n.subscribe(k)
		if err := ctx.Err(); err != nil {
			unsubscribe()
			return err
		}
		ready, err := check(ctx)
		if err != nil || ready {
			unsubscribe()
			return err
		}
		outcome := "notified"
		select {
		case <-ctx.Done():
			unsubscribe()
			n.observeWait("ctx")
			return ctx.Err()
		case <-ch:
		case <-tick:
			outcome = "fallback"
		}
		unsubscribe()
		n.observeWait(outcome)
	}
}
func (n *Notifier[K]) observeWait(outcome string) {
	if o, ok := observer().(HelperObserver); ok {
		o.Wait(n.name, outcome)
	}
}
