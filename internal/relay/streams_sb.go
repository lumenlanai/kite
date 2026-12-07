package relay

import (
	"time"
)

func (a *App) kickSB(name string) {
	a.jobMuSB.Lock()
	h := a.handlesSB[name]
	a.jobMuSB.Unlock()
	if h != nil {
		h.Kick()
	}
}

func (a *App) wakeAtSB(name string, at time.Time) {
	a.jobMuSB.Lock()
	h := a.handlesSB[name]
	a.jobMuSB.Unlock()
	if h != nil {
		h.WakeAt(at)
	}
}
