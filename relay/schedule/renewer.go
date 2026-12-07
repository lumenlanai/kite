package schedule

import (
	"context"
	"errors"
	"sync"
	"time"
)

// HelperObserver is optional; existing schedule observers remain compatible.
type HelperObserver interface {
	Renew(name, outcome string)
	Wait(name, outcome string)
}

func StartRenewer(ctx context.Context, name string, ttl, every time.Duration, renew func(context.Context) error) (func(), error) {
	if !namePattern.MatchString(name) || ttl <= 0 || every <= 0 || every > ttl/3 || renew == nil {
		return nil, errors.New("schedule: invalid renewer or interval exceeds ttl/3")
	}
	work, cancel := context.WithCancel(WithSource(ctx, TaskSource(name)))
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-ticker.C:
				if work.Err() != nil {
					return
				}
				outcome := "ok"
				if err := renew(work); err != nil {
					outcome = "error"
				}
				if o, ok := observer().(HelperObserver); ok {
					o.Renew(name, outcome)
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(cancel); <-done }, nil
}
