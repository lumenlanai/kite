package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Credentials are sent only to the authenticated machine already hosting the session/call.
// Ended sessions are allowed because automatic restore asks before session.started.
func (a *App) handleSessionAppsRequest(machineID string, f wire.Frame) {
	var req wire.SessionAppsRequest
	if f.Decode(&req) != nil || req.ReqID == "" || req.SessionID == "" {
		return
	}
	resp := wire.SessionAppsResponse{ReqID: req.ReqID, SessionID: req.SessionID, Unavailable: true}
	owner, kind := "", ""
	if sess, ok := a.sessions.Get(req.SessionID); ok && sess.MachineID == machineID {
		if sess.Purpose != wire.SessionPurposeAutomation {
			owner, _ = sessionActionOwner(sess, func(id string) (string, bool, error) { return lookupMachineOwner(a.authn, id) }, a.machineVisibleToChecked)
			kind = sess.Kind
		}
	} else if call, ok := a.headlessLeadReqs.activeCall(req.SessionID); ok && call.MachineID == machineID {
		machineOwner, owned, err := lookupMachineOwner(a.authn, machineID)
		if err == nil && owned && machineOwner == call.Owner && call.Kind != HeadlessKindBot {
			owner = call.Owner
		}
	}
	if owner != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
		resp.AppMCP, resp.AppEnv, resp.Unavailable = a.sessionAppProvider().SessionApps(ctx, owner, kind)
		cancel()
	}
	if reply, err := wire.NewFrame(wire.TypeSessionAppsResponse, resp); err == nil {
		_ = a.hub.SendToDaemonChecked(machineID, reply)
	}
}
