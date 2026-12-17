package relay

import (
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// onWebFileTreeRequest routes a directory listing after the owner and scope
// check (the sandbox is on the daemon). A refused or unroutable request is
// answered with a stable code, only to the connection that asked: the daemon
// never answers it.
func (a *App) onWebFileTreeRequest(actor string, origin *wsConn, f wire.Frame) {
	var cmd wire.FileTreeRequest
	if origin == nil || f.Decode(&cmd) != nil || !validFolderRequestID(cmd.ReqID) {
		return
	}
	deny := func(code string) {
		enqueueFolderFailure(origin, wire.TypeFileTreeResponse, cmd.ReqID, cmd.MachineID, cmd.Root, cmd.RelPath, code)
	}
	if !validRelPath(cmd.RelPath) {
		deny("bad_path")
		return
	}
	policy, code := a.fileGuardPolicy(actor, cmd.MachineID, cmd.Root, "file.tree")
	if code != "" {
		deny(code)
		return
	}
	cmd.WorkspacePolicy = policy
	id := cmd.WatchID
	var watch wire.FileTreeUnwatch
	if cmd.Watch {
		if id == "" {
			deny("watch_invalid")
			return
		}
		if origin.fileTreeWatches == nil {
			origin.fileTreeWatches = make(map[string]wire.FileTreeUnwatch)
			origin.fileWatchNamespace = uuid.NewString()
		}
		cmd.WatchID = origin.fileWatchNamespace + ":" + id
		watch = wire.FileTreeUnwatch{MachineID: cmd.MachineID, Root: cmd.Root, RelPath: cmd.RelPath, WatchID: cmd.WatchID}
		if prev, found := origin.fileTreeWatches[id]; found && prev != watch {
			deny("watch_conflict")
			return
		}
	}
	routed, err := wire.NewFrame(wire.TypeFileTreeRequest, cmd)
	if err != nil || !a.routeToDaemon(cmd.MachineID, routed) {
		deny("machine_unavailable")
		return
	}
	if cmd.Watch {
		origin.fileTreeWatches[id] = watch
	}
}

// onWebFileTreeUnwatch is a one-way notice with no reply. The connection
// forgets the watch ID even when the guard refuses; the daemon then releases
// the subscription when its lease runs out.
func (a *App) onWebFileTreeUnwatch(actor string, origin *wsConn, f wire.Frame) {
	var cmd wire.FileTreeUnwatch
	if origin == nil || f.Decode(&cmd) != nil {
		return
	}
	watch, found := origin.fileTreeWatches[cmd.WatchID]
	if !found || watch.MachineID != cmd.MachineID || watch.Root != cmd.Root || watch.RelPath != cmd.RelPath {
		return
	}
	delete(origin.fileTreeWatches, cmd.WatchID)
	if _, code := a.fileGuardPolicy(actor, cmd.MachineID, cmd.Root, "file.tree"); code != "" {
		a.log.Debug("file tree unwatch refused; the daemon lease releases it", zap.String("machine", cmd.MachineID))
		return
	}
	a.unwatchFileTree(watch)
}

func (a *App) onDaemonFileTree(machineID string, f wire.Frame) {
	switch f.Type {
	case wire.TypeFileTreeResponse:
		var ev wire.FileTreeResponse
		if f.Decode(&ev) == nil {
			a.onFileTreeResponse(machineID, ev)
		}
	case wire.TypeFileTreeDelta:
		var ev wire.FileTreeDelta
		if f.Decode(&ev) == nil {
			ev.MachineID = machineID
			a.broadcastFilePathScoped(machineID, ev.Root, wire.TypeFileTreeDelta, ev)
		}
	}
}
