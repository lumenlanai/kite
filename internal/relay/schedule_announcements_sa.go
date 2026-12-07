package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

func (a *App) saAnnouncementJobs() []schedule.Job {
	jobs := []schedule.Job{
		saJobSpec("notify.announcements", time.Minute, schedule.Budget{Reads: 40000, Writes: 20000, Tx: 10000, RowsWritten: 20000}, func(ctx context.Context) (bool, error) {
			store, ok := a.notifyStore.(*mysqlNotifyStore)
			if !ok || a.notifyForward == nil {
				return false, nil
			}
			next, err := store.nextAnnouncementSA(ctx, time.Now())
			if err != nil {
				return false, err
			}
			if !next.IsZero() {
				a.wakeSAAt("notify.announcements", next)
			}
			anns, err := store.ActiveAnnouncements(ctx, time.Now())
			if err != nil || len(anns) == 0 {
				return false, err
			}
			s := &a.infSAState
			s.scheduleMu.Lock()
			last := s.annLast
			changed := len(a.notifyAnnouncementWake) != 0
			s.scheduleMu.Unlock()
			if last.IsZero() || changed {
				return true, nil
			}
			for _, ann := range anns {
				if ann.StartsAt != nil && ann.StartsAt.After(last) {
					return true, nil
				}
			}
			return false, nil
		}, func(ctx context.Context) (schedule.Outcome, error) {
			a.takeSAAnnouncementChange()
			started := time.Now()
			if a.notifyCenter == nil {
				return schedule.Idle, nil
			}
			err := a.notifyCenter.MaterializeAnnouncements(ctx)
			if err == nil {
				a.infSAState.scheduleMu.Lock()
				a.infSAState.annLast = started
				a.infSAState.scheduleMu.Unlock()
			} else {
				a.markSAAnnouncementsChanged()
			}
			return schedule.Worked, err
		}),
	}
	if a.notifyMaintenanceJobs != nil {
		jobs = append(jobs, a.notifyMaintenanceJobs()...)
	}
	return jobs
}

// The existing bounded wake channel records changes even before registration,
// and preserves any publication that arrives while materialization is running.
func (a *App) markSAAnnouncementsChanged() {
	s := &a.infSAState
	s.scheduleMu.Lock()
	defer s.scheduleMu.Unlock()
	if a.notifyAnnouncementWake == nil {
		a.notifyAnnouncementWake = make(chan struct{}, 1)
	}
	select {
	case a.notifyAnnouncementWake <- struct{}{}:
	default:
	}
}

func (a *App) takeSAAnnouncementChange() {
	s := &a.infSAState
	s.scheduleMu.Lock()
	defer s.scheduleMu.Unlock()
	select {
	case <-a.notifyAnnouncementWake:
	default:
	}
}

func (a *App) wakeNotifyAnnouncements() {
	a.markSAAnnouncementsChanged()
	a.kickSA("notify.announcements")
}

func (a *App) runNotifyMaterialization(ctx context.Context) {
	a.wakeNotifyAnnouncements()
	a.startSAJobs(ctx, "notify.announcements")
}
