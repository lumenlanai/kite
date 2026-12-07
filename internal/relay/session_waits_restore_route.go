package relay

import (
	"encoding/json"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

// Send one logical restoration in bounded frames. The daemon applies it only
// after all parts have arrived, before returning the conversation snapshot.
func (a *App) routeRestoredSnapshot(machine string, req wire.ConvSnapshotRequest) bool {
	const budget = 3 << 20
	var groups [][]wire.ConvItem
	var group []wire.ConvItem
	size := 1024
	for _, item := range req.RestoredWaits {
		raw, err := json.Marshal(item)
		if err != nil {
			return false
		}
		if len(group) > 0 && size+len(raw)+1 > budget {
			groups = append(groups, group)
			group = nil
			size = 1024
		}
		group = append(group, item)
		size += len(raw) + 1
	}
	groups = append(groups, group)
	id := ""
	if len(groups) > 1 {
		id = uuid.NewString()
	}
	for i, items := range groups {
		part := req
		part.RestoredWaits = items
		if id != "" {
			part.RestoreID, part.RestorePart, part.RestoreParts = id, i+1, len(groups)
		}
		frame, err := wire.NewFrame(wire.TypeConvSnapshotRequest, part)
		if err != nil || !a.routeToDaemon(machine, frame) {
			return false
		}
	}
	return true
}
