package relay

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

type waitSnapshotAssembler struct {
	mu   sync.Mutex
	sets map[string]*waitSnapshotSet
}

type waitSnapshotSet struct {
	snapshot wire.SessionWaits
	parts    [][]wire.ConvItem
	bytes    int
	created  time.Time
}

// Keep incomplete fragments bounded and never reconcile an incomplete set.
func (a *waitSnapshotAssembler) add(machine string, part wire.SessionWaits, size int) (wire.SessionWaits, bool) {
	if part.SnapshotID == "" && part.Part == 0 && part.Parts == 0 {
		return part, true
	}
	if part.SnapshotID == "" || len(part.SnapshotID) > 80 || part.Parts < 2 || part.Parts > 128 || part.Part < 1 || part.Part > part.Parts || size > 2<<20 {
		return wire.SessionWaits{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if a.sets == nil {
		a.sets = make(map[string]*waitSnapshotSet)
	}
	for key, set := range a.sets {
		if now.Sub(set.created) > time.Minute {
			delete(a.sets, key)
		}
	}
	key := machine + "\x00" + part.SessionID
	set := a.sets[key]
	if set == nil || set.snapshot.SnapshotID != part.SnapshotID {
		set = &waitSnapshotSet{snapshot: part, parts: make([][]wire.ConvItem, part.Parts), created: now}
		set.snapshot.Items = nil
		a.sets[key] = set
	}
	if set.snapshot.Epoch != part.Epoch || set.snapshot.Rev != part.Rev || len(set.parts) != part.Parts {
		delete(a.sets, key)
		return wire.SessionWaits{}, false
	}
	i := part.Part - 1
	if set.parts[i] == nil {
		set.bytes += size
		if set.bytes > 32<<20 {
			delete(a.sets, key)
			return wire.SessionWaits{}, false
		}
		set.parts[i] = append([]wire.ConvItem{}, part.Items...)
	}
	var items []wire.ConvItem
	for _, group := range set.parts {
		if group == nil {
			return wire.SessionWaits{}, false
		}
		items = append(items, group...)
	}
	result := set.snapshot
	result.Items = items
	result.SnapshotID, result.Part, result.Parts = "", 0, 0
	delete(a.sets, key)
	return result, true
}

func (a *App) acceptWaitSnapshot(machine string, frame wire.Frame) {
	var snapshot wire.SessionWaits
	if frame.Decode(&snapshot) != nil || snapshot.SessionID == "" || snapshot.Epoch == "" || snapshot.Rev < 0 {
		return
	}
	session, ok := a.daemonSessionForEvent(machine, snapshot.SessionID, wire.TypeSessionWaits)
	if !ok || !isACPSession(session) || session.EndedAt != nil {
		return
	}
	var complete bool
	snapshot, complete = a.waitSnapshotParts.add(machine, snapshot, len(frame.Payload))
	if !complete {
		return
	}
	previous, err := a.sessions.repo.LoadSessionWaits(snapshot.SessionID)
	if err != nil {
		a.log.Warn("load waits before resync", zap.Error(err))
		return
	}
	hadPermission := make(map[string]bool)
	for _, row := range previous {
		if row.Kind != "permission" || row.State != "open" {
			continue
		}
		var item wire.ConvItem
		if json.Unmarshal(row.Payload, &item) == nil && item.Permission != nil {
			hadPermission[row.WaitID] = true
		}
	}
	for i := range snapshot.Items {
		item := &snapshot.Items[i]
		if item.Kind != "waiting" || item.State != "open" || item.MenuID == "" {
			return
		}
		if item.Permission != nil {
			item.Permission.SessionID = snapshot.SessionID
			item.Permission.MachineID = machine
			item.Permission.ReqID = item.MenuID
			item.Permission.Vendor = session.Vendor
		}
	}
	if err := a.rememberDSHAsks(snapshot.SessionID, snapshot.Epoch, snapshot.Rev, snapshot.Items); err != nil {
		if !errors.Is(err, errDSHAskStaleProjection) {
			a.log.Warn("persist resynchronized waits", zap.Error(err))
		}
		return
	}
	position, err := a.sessions.repo.LoadSessionWaitPosition(snapshot.SessionID)
	if err != nil {
		a.log.Warn("load wait position", zap.Error(err))
		return
	}
	if position != nil && position.CarryOpen {
		req := wire.ConvSnapshotRequest{SessionID: snapshot.SessionID}
		if a.attachRestoredWaits(&req) {
			a.routeRestoredSnapshot(machine, req)
		}
		return
	}
	if err := a.reconcileWaitSnapshot(snapshot); err != nil {
		a.log.Warn("reconcile resynchronized waits", zap.Error(err))
		return
	}
	current, err := a.sessions.repo.LoadSessionWaits(snapshot.SessionID)
	if err != nil {
		a.log.Warn("load resynchronized waits", zap.Error(err))
		return
	}
	stillOpen := make(map[string]bool)
	for _, row := range current {
		if row.Epoch == snapshot.Epoch && row.State == "open" {
			stillOpen[row.WaitID] = true
		}
	}
	for _, item := range snapshot.Items {
		delta := wire.ConvDelta{SessionID: snapshot.SessionID, Epoch: snapshot.Epoch, Rev: snapshot.Rev, Op: "upsert", Item: &item}
		if f, err := wire.NewFrame(wire.TypeConvEvent, delta); err == nil {
			a.forwardConversation(machine, 0, f)
		}
		if item.Permission != nil && stillOpen[item.MenuID] && !hadPermission[item.MenuID] {
			a.streamToWeb(snapshot.SessionID, wire.TypePermissionReq, *item.Permission)
			if recipient, ok, err := a.sessionNotificationRecipient(session); err == nil && ok {
				a.emitSessionAttention(recipient, session, AttentionApproval, "permission.request", item.MenuID)
			}
		}
	}
	a.broadcastApproval()
	a.broadcastFleet()
}

func (a *App) reconcileWaitSnapshot(snapshot wire.SessionWaits) error {
	lifecycle := a.sessions.sessionWriteLock(snapshot.SessionID)
	lifecycle.Lock()
	defer lifecycle.Unlock()
	lock := a.questionInputLock(snapshot.SessionID)
	lock.Lock()
	defer lock.Unlock()
	pos, err := a.sessions.repo.LoadSessionWaitPosition(snapshot.SessionID)
	if err != nil {
		return err
	}
	if pos == nil || pos.Epoch != snapshot.Epoch || pos.ProjectionRev > snapshot.Rev {
		return nil
	}
	rows, err := a.sessions.repo.LoadSessionWaits(snapshot.SessionID)
	if err != nil {
		return err
	}
	open := make(map[string]bool, len(snapshot.Items))
	for _, item := range snapshot.Items {
		open[item.MenuID] = true
	}
	var changes []sessionWaitChange
	for _, row := range rows {
		if !isACPWaitCarrier(row.Carrier) || row.PayloadKind != "conv_item" || row.Epoch != snapshot.Epoch || row.State != "open" || open[row.WaitID] || row.ProjectionRev > snapshot.Rev {
			continue
		}
		next := row
		next.Rev++
		next.State = "retired"
		previous := row
		changes = append(changes, sessionWaitChange{Previous: &previous, Next: next})
	}
	if len(changes) == 0 {
		return nil
	}
	nextPosition := *pos
	nextPosition.Rev++
	if err := a.sessions.repo.SaveSessionWaits(snapshot.SessionID, changes, &sessionWaitPositionChange{Previous: pos, Next: nextPosition}); err != nil {
		return err
	}
	a.dshAsks.forget(snapshot.SessionID)
	_, err = a.restoreDSHAsks(snapshot.SessionID)
	return err
}
