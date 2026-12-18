package relay

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type mcpCompatHits struct {
	mu   sync.Mutex
	day  int64
	seen map[[2]string]bool
}

func (a *App) recordDaemonCompatHit(machine string, request wire.ActionToolRequest, class string) {
	if session, ok := a.sessions.Get(request.SessionID); ok && session.MachineID == machine {
		a.recordCompatHit("daemon", request.Method, session.StartedBy, class)
	}
}

func (a *App) recordCompatHit(entry, oldName, actor, class string) {
	if actor == "" || a.audit == nil {
		return
	}
	state := &a.compatHits
	now := time.Now().UTC()
	day := now.Unix() / 86400
	key := [2]string{actor, oldName}
	state.mu.Lock()
	if state.day != day || state.seen == nil {
		state.day, state.seen = day, make(map[[2]string]bool)
	}
	if state.seen[key] {
		state.mu.Unlock()
		return
	}
	state.seen[key] = true
	state.mu.Unlock()
	detail, _ := json.Marshal(map[string]string{"entry": entry, "class": class})
	a.audit.Log(AuditEntry{At: now, Kind: "mcp.compat.hit", Actor: actor, Target: oldName, Result: "denied", Detail: string(detail)})
}

func (a *App) recordCompatError(entry, name, actor string, err error) {
	var renamed *sessiontools.RenamedToolError
	var moved *sessiontools.MovedMCPOpError
	switch {
	case errors.As(err, &renamed) && renamed.Retire != "":
		a.recordCompatHit(entry, name, actor, "renamed")
	case errors.As(err, &moved):
		a.recordCompatHit(entry, name, actor, "op_moved")
	}
}
