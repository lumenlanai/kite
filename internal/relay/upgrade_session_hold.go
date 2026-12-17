package relay

import (
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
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
func (a *App) upgradeHoldReason(s Session, now time.Time, shellsReleased bool) wire.UpdateWaitReason {
	if until := a.draftActivity.expiry(s.ID, now); !until.IsZero() {
		return wire.UpdateWaitReason{Code: "composing", SessionID: s.ID, NextAt: until}
	}
	if s.BackgroundShells > 0 && !shellsReleased {
		reason := wire.UpdateWaitReason{Code: "background_shells", SessionID: s.ID, Count: s.BackgroundShells}
		if s.PhaseAt > 0 {
			reason.Since = time.UnixMilli(s.PhaseAt).UTC()
		}
		return reason
	}
	return wire.UpdateWaitReason{}
}

func (a *App) upgradeSessionHold(machineID string, now time.Time, shellsReleased bool) (reasons []wire.UpdateWaitReason, retryAt time.Time) {
	for _, sid := range a.sessions.RunningByMachine(machineID) {
		s, ok := a.sessions.Get(sid)
		if !ok {
			continue
		}
		reason := a.upgradeHoldReason(s, now, shellsReleased)
		if reason.Code != "" {
			reasons = append(reasons, reason)
		}
		if at := reason.NextAt; !at.IsZero() && (retryAt.IsZero() || at.Before(retryAt)) {
			retryAt = at
		}
	}
	return
}
func (a *App) noteDraftActivity(sid string, d sessionDraft) {
	a.draftActivity.note(sid, strings.TrimSpace(d.Text) != "", d.UpdatedAt)
	if s, ok := a.sessions.Get(sid); ok {
		a.noteMachineWork(s.MachineID, d.UpdatedAt)
		a.wakeUpgrade(s.MachineID)
	}
}
