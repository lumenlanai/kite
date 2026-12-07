package relay

import (
	"context"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) noteMemberQuiet(machineID string, ev wire.SessionQuiet) {
	s, ok := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypeSessionQuiet)
	if !ok || !s.Running {
		return
	}
	owner := a.loopOwnerOf(s)
	if owner == "" {
		return
	}
	if !ev.Quiet {
		if previous, found := a.memberStalled.Load(s.ID); found {
			if a.storeLoopEvent(owner, sessiontools.EventSessionResumed, &s, "", "", map[string]any{"reason": "output", "source": "quiet"}, "resumed:"+s.ID+":"+previous.(string)) == nil {
				a.memberStalled.CompareAndDelete(s.ID, previous)
			}
		}
		return
	}
	since, err := time.Parse(time.RFC3339Nano, ev.Since)
	if err != nil || since.After(time.Now()) || since.Before(s.StartedAt) || s.Blocked {
		return
	}
	if _, menu := a.currentSessionMenu(s.ID); menu {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	prefs, err := a.memberPrefs.get(ctx, owner, s.TaskID)
	if err != nil {
		return
	}
	if time.Since(since) < time.Duration(prefs.StalledSeconds)*time.Second {
		return
	}
	source := "stalled:" + s.ID + ":" + ev.Since
	if a.storeLoopEvent(owner, sessiontools.EventSessionStalled, &s, "", "", map[string]any{"since": ev.Since, "stalledSeconds": prefs.StalledSeconds, "source": "quiet"}, source) == nil {
		a.memberStalled.Store(s.ID, ev.Since)
	}
}
