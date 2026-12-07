package relay

import (
	"strings"
	"sync"
	"time"
)

const upgradeComposingTTL = 10 * time.Minute

type draftActivity struct {
	mu sync.Mutex
	at map[string]time.Time
}

func (d *draftActivity) note(sid string, nonBlank bool, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.at == nil {
		d.at = map[string]time.Time{}
	}
	if old := d.at[sid]; old.After(at) {
		return
	}
	if nonBlank {
		d.at[sid] = at
	} else {
		delete(d.at, sid)
	}
}
func (d *draftActivity) expiry(sid string, now time.Time) time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	at, ok := d.at[sid]
	if !ok || !now.Before(at.Add(upgradeComposingTTL)) {
		delete(d.at, sid)
		return time.Time{}
	}
	return at.Add(upgradeComposingTTL)
}
func (d *draftActivity) composing(sid string, now time.Time) bool {
	return !d.expiry(sid, now).IsZero()
}
func (a *App) upgradeHoldReason(s Session, now time.Time) string {
	if s.BackgroundShells > 0 {
		return "shells"
	}
	if a.draftActivity.composing(s.ID, now) {
		return "composing"
	}
	return ""
}

// Called with the machine lifecycle lock held: only volatile indexes are read here.
func (a *App) upgradeSessionHold(machineID string, now time.Time) (busy bool, retryAt time.Time) {
	for _, sid := range a.sessions.RunningByMachine(machineID) {
		s, ok := a.sessions.Get(sid)
		if !ok {
			continue
		}
		if a.upgradeHoldReason(s, now) != "" {
			busy = true
		}
		if at := a.draftActivity.expiry(sid, now); !at.IsZero() && (retryAt.IsZero() || at.Before(retryAt)) {
			retryAt = at
		}
	}
	return
}
func (a *App) noteDraftActivity(sid string, d sessionDraft) {
	a.draftActivity.note(sid, strings.TrimSpace(d.Text) != "", d.UpdatedAt)
	if s, ok := a.sessions.Get(sid); ok {
		a.maybeDispatchDeferredUpgrade(s.MachineID)
	}
}
