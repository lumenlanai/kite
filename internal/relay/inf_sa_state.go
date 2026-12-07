package relay

import (
	"context"
	"sync"
	"time"

	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
)

type infSAState struct {
	requestCleanupJobs func(schedule.Budget, schedule.Budget) []schedule.Job
	requestRetryJob    func(schedule.Budget) schedule.Job
	annLast            time.Time
	delayed            map[string]*saDelayed
	lifecycleWorker    *lifecycleWorker
	jobsOnce           sync.Once
	jobs               []schedule.Job
	scheduleMu         sync.Mutex
	scheduler          *schedule.Scheduler
	handles            map[string]*schedule.Handle
	enabled            map[string]bool
}

func (s *infSAState) init(a *App) error {
	if store, ok := a.notifyStore.(*mysqlNotifyStore); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := store.bindAnnouncementsSA(ctx, a.cache); err != nil {
			return err
		}
	} else {
		// The default memory store is already resident. Opaque injected test
		// adapters need no SQL projection and must not be called during startup.
		size := func() int { return 0 }
		if mem, ok := a.notifyStore.(*notify.MemStore); ok {
			size = func() int { rows, _ := mem.ActiveAnnouncements(context.Background(), time.Now()); return len(rows) }
		}
		cache.DeclareResident(a.cache, cache.ResidentSpec{Name: "announcements", Table: "announcements", Purge: func(context.Context, string) error { return nil }, Size: size})
	}
	a.handoffRequests.onChange = func() { a.kickSA("handoff.fallback") }
	s.lifecycleWorker = newLifecycleWorker(a.lifecycle, a.log, a.lifecycleWorkerName())
	s.lifecycleWorker.saApp = a
	return nil
}

// startSAJobs preserves the existing startup phases. In a running relay it
// activates already registered jobs; direct worker tests use the identical
// definitions on a private scheduler, with no second production worker.
func (a *App) startSAJobs(ctx context.Context, names ...string) {
	s := &a.infSAState
	s.scheduleMu.Lock()
	bound := s.scheduler != nil
	if s.enabled == nil {
		s.enabled = make(map[string]bool)
	}
	for _, name := range names {
		s.enabled[name] = true
	}
	if bound {
		for _, name := range names {
			if h := s.handles[name]; h != nil {
				h.Kick()
			}
		}
		s.scheduleMu.Unlock()
		return
	}
	s.scheduleMu.Unlock()
	local := schedule.New(nil)
	selected := make(map[string]bool, len(names))
	for _, name := range names {
		selected[name] = true
	}
	for _, job := range a.saJobs() {
		if !selected[job.Spec.Name] {
			continue
		}
		h, err := local.Register(job.Spec, job.Run)
		if err != nil {
			panic(err)
		}
		s.scheduleMu.Lock()
		if s.handles == nil {
			s.handles = make(map[string]*schedule.Handle)
		}
		s.handles[job.Spec.Name] = h
		s.scheduleMu.Unlock()
		h.Kick()
	}
	local.Start(ctx)
	local.Wait()
}

func (a *App) kickSA(name string) {
	s := &a.infSAState
	s.scheduleMu.Lock()
	h := s.handles[name]
	s.scheduleMu.Unlock()
	if h != nil {
		h.Kick()
	}
}
