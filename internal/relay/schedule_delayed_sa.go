package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

type saDelayed struct {
	group  string
	at     time.Time
	run    func(context.Context)
	cancel context.CancelFunc
}

func (a *App) saDelayedJobs() []schedule.Job {
	var jobs []schedule.Job
	for _, name := range []string{"member.events.seal", "session.staged.lease"} {
		jobs = append(jobs, saJobSpec(name, time.Hour, schedule.Budget{Reads: 20000, Writes: 8000, Tx: 4000, RowsWritten: 200000}, func(context.Context) (bool, error) {
			s := &a.infSAState
			s.scheduleMu.Lock()
			ready := false
			var next time.Time
			for _, job := range s.delayed {
				if job.group != name {
					continue
				}
				if !job.at.After(time.Now()) {
					ready = true
				} else if next.IsZero() || job.at.Before(next) {
					next = job.at
				}
			}
			h := s.handles[name]
			s.scheduleMu.Unlock()
			// WakeAt retains the earliest wake. A superseded or canceled head
			// may wake us early; rearm the current head even when Probe is idle.
			if h != nil && !next.IsZero() {
				h.WakeAt(next)
			}
			return ready, nil
		}, func(ctx context.Context) (schedule.Outcome, error) {
			if a.runSADelayed(ctx, name) > 0 {
				return schedule.Worked, nil
			}
			return schedule.Idle, nil
		}))
	}
	return jobs
}
func (a *App) runSADelayed(ctx context.Context, group string) int {
	s := &a.infSAState
	s.scheduleMu.Lock()
	type dueItem struct {
		key string
		job *saDelayed
	}
	var due []dueItem
	var next time.Time
	for key, job := range s.delayed {
		if job.group != group {
			continue
		}
		if !job.at.After(time.Now()) {
			due = append(due, dueItem{key, job})
			delete(s.delayed, key)
		} else if next.IsZero() || job.at.Before(next) {
			next = job.at
		}
	}
	h := s.handles[group]
	s.scheduleMu.Unlock()
	if h != nil && !next.IsZero() {
		h.WakeAt(next)
	}
	for _, item := range due {
		if ctx.Err() != nil {
			s.scheduleMu.Lock()
			if s.delayed[item.key] == nil {
				item.job.at = time.Now().Add(time.Second)
				s.delayed[item.key] = item.job
			}
			s.scheduleMu.Unlock()
			if h != nil {
				h.WakeAt(time.Now().Add(time.Second))
			}
			continue
		}
		item.job.run(ctx)
	}
	return len(due)
}
func (a *App) armSADelayed(group, key string, at time.Time, run func(context.Context)) {
	s := &a.infSAState
	s.scheduleMu.Lock()
	if s.delayed == nil {
		s.delayed = make(map[string]*saDelayed)
	}
	if s.enabled == nil {
		s.enabled = make(map[string]bool)
	}
	s.enabled[group] = true
	old := s.delayed[key]
	job := &saDelayed{group: group, at: at, run: run}
	s.delayed[key] = job
	h := s.handles[group]
	if h != nil {
		s.scheduleMu.Unlock()
		if old != nil && old.cancel != nil {
			old.cancel()
		}
		h.WakeAt(at)
		return
	}
	// Direct tests may arm a lease without running main. Use the same public
	// scheduler for that bounded operation, and join it after firing/canceling.
	ctx, cancel := context.WithCancel(a.backgroundParent())
	job.cancel = cancel
	s.scheduleMu.Unlock()
	if old != nil && old.cancel != nil {
		old.cancel()
	}
	go func() {
		defer cancel()
		local := schedule.New(nil)
		done := make(chan struct{})
		spec := saJobSpec(group, time.Hour, schedule.Budget{Reads: 20000, Writes: 8000, Tx: 4000, RowsWritten: 200000}, func(context.Context) (bool, error) {
			s.scheduleMu.Lock()
			defer s.scheduleMu.Unlock()
			return s.delayed[key] == job && !time.Now().Before(at), nil
		}, func(ctx context.Context) (schedule.Outcome, error) {
			s.scheduleMu.Lock()
			current := s.delayed[key] == job
			if current {
				delete(s.delayed, key)
			}
			s.scheduleMu.Unlock()
			if current {
				run(ctx)
			}
			close(done)
			return schedule.Worked, nil
		})
		h, err := local.Register(spec.Spec, spec.Run)
		if err != nil {
			panic(err)
		}
		h.WakeAt(at)
		local.Start(ctx)
		select {
		case <-done:
		case <-ctx.Done():
		}
		cancel()
		local.Wait()
	}()
}
func (a *App) cancelSADelayed(key string) {
	s := &a.infSAState
	s.scheduleMu.Lock()
	job := s.delayed[key]
	delete(s.delayed, key)
	s.scheduleMu.Unlock()
	if job != nil && job.cancel != nil {
		job.cancel()
	}
}
