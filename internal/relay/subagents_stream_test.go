package relay

import (
	"github.com/lumenlanai/kite/wire"
)

func frameTypeCount(app *App, sessionID string, typ wire.Type) int {
	frames, _, _ := app.sessions.HistoryPage(sessionID, 0, 100)
	n := 0
	for _, f := range frames {
		if f.Type == typ {
			n++
		}
	}
	return n
}
