package relay

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// Daemons built before the rename still send this value.
const legacyGatewayUsageLimit = "balance_exhausted"

type containerFrameWait struct {
	machine, owner, container, op, run string
	seq                                int64
	connection                         *wsConn
	kind                               wire.Type
	result                             chan wire.Frame
}
type containerFrameExchange struct {
	mu      sync.Mutex
	pending map[string]*containerFrameWait
}

func (a *App) containerPeer(machine, owner string) (*wsConn, bool) {
	if a.hub == nil {
		return nil, false
	}
	peer := a.hub.restartConnection(machine)
	return peer, peer != nil && peer.containerMode && peer.daemonOwner == owner
}
func (a *App) exchangeContainerFrame(ctx context.Context, v containerRecord, id string, wait *containerFrameWait, frame wire.Frame) (wire.Frame, error) {
	state := a.loadContainerState().frames
	if state == nil || !v.MachineID.Valid {
		return wire.Frame{}, errors.New(ContainerLost)
	}
	peer, ok := a.containerPeer(v.MachineID.String, v.Owner)
	if !ok {
		return wire.Frame{}, errors.New(ContainerLost)
	}
	wait.connection = peer
	wait.machine = v.MachineID.String
	wait.owner = v.Owner
	wait.container = v.ID
	wait.result = make(chan wire.Frame, 1)
	state.mu.Lock()
	if state.pending == nil {
		state.pending = map[string]*containerFrameWait{}
	}
	state.pending[id] = wait
	state.mu.Unlock()
	defer func() { state.mu.Lock(); delete(state.pending, id); state.mu.Unlock() }()
	if !a.routeToDaemon(v.MachineID.String, frame) {
		return wire.Frame{}, errors.New(ContainerLost)
	}
	deadline, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	select {
	case result := <-wait.result:
		return result, nil
	case <-deadline.Done():
		return wire.Frame{}, deadline.Err()
	}
}
func (a *App) sendRunIO(ctx context.Context, v containerRecord, request wire.ContainerRunIORequest) (wire.ContainerRunIOResult, error) {
	if v.Purpose != "run" {
		return wire.ContainerRunIOResult{}, errors.New("not_found")
	}
	request.ReqID = uuid.NewString()
	request.ContainerID = v.ID
	frame, err := wire.NewFrame(wire.TypeContainerRunIORequest, request)
	if err != nil {
		return wire.ContainerRunIOResult{}, err
	}
	result, err := a.exchangeContainerFrame(ctx, v, request.ReqID, &containerFrameWait{kind: wire.TypeContainerRunIOResult, op: request.Op, run: request.RunID}, frame)
	if err != nil {
		return wire.ContainerRunIOResult{}, err
	}
	var value wire.ContainerRunIOResult
	if result.Decode(&value) != nil {
		return value, errors.New(ext.RunInputFailed)
	}
	if value.Status != "ok" {
		return value, errors.New(value.Code)
	}
	return value, nil
}
func (a *App) receiveContainerResult(machine string, frame wire.Frame) {
	state := a.loadContainerState().frames
	if state == nil {
		return
	}
	var key, container, op, run string
	var seq int64
	switch frame.Type {
	case wire.TypeContainerSnapshotResult:
		var value wire.ContainerSnapshotResult
		if frame.Decode(&value) != nil {
			return
		}
		key, container, op, seq = value.ReqID, value.ContainerID, value.Op, value.Seq
	case wire.TypeContainerRunIOResult:
		var value wire.ContainerRunIOResult
		if frame.Decode(&value) != nil {
			return
		}
		key, container, op, run = value.ReqID, value.ContainerID, value.Op, value.RunID
	case wire.TypeContainerRepoStatusResult:
		var value wire.ContainerRepoStatusResult
		if frame.Decode(&value) != nil {
			return
		}
		key = value.ReqID
	case wire.TypeContainerHandoverPushResult:
		var value wire.ContainerHandoverPushResult
		if frame.Decode(&value) != nil {
			return
		}
		key = value.ReqID
	case wire.TypeContainerBackupResult:
		var value wire.ContainerBackupResult
		if frame.Decode(&value) != nil {
			return
		}
		key, container = value.ReqID, value.ContainerID
	default:
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	wait := state.pending[key]
	withoutContainer := frame.Type == wire.TypeContainerRepoStatusResult || frame.Type == wire.TypeContainerHandoverPushResult
	if wait == nil || wait.machine != machine || !withoutContainer && wait.container != container ||
		wait.kind != frame.Type || wait.op != op || wait.run != run || wait.seq != seq {
		return
	}
	peer, ok := a.containerPeer(machine, wait.owner)
	if !ok || peer != wait.connection {
		return
	}
	select {
	case wait.result <- frame:
	default:
	}
}
func (a *App) onSnapshotResult(machine string, frame wire.Frame) {
	a.receiveContainerResult(machine, frame)
}
func (a *App) onRunIOResult(machine string, frame wire.Frame) {
	a.receiveContainerResult(machine, frame)
}
func (a *App) onContainerGatewayEvent(ctx context.Context, machine string, frame wire.Frame) {
	containerState := a.loadContainerState()
	if containerState.service == nil || containerState.tickets == nil {
		return
	}
	var event wire.ContainerGatewayEvent
	if frame.Decode(&event) != nil {
		return
	}
	if event.Event == legacyGatewayUsageLimit {
		event.Event = wire.ContainerGatewayUsageLimitReached
	}
	peer := a.hub.restartConnection(machine)
	if peer == nil || !peer.containerMode {
		return
	}
	v, err := containerState.service.store.get(ctx, peer.daemonOwner, event.ContainerID)
	if err != nil || !v.MachineID.Valid || v.MachineID.String != machine {
		return
	}
	switch event.Event {
	case "gateway_missing", "ticket_rejected:not_container", "ticket_rejected:agent_count",
		"ticket_rejected:channel_not_allowed", "ticket_rejected:container_mismatch",
		"ticket_rejected:gateway_start_failed", "ticket_rejected:bad_ticket":
		if ext.UsesManagedGateway(v.Channel) {
			_ = containerState.tickets.noteResult(v.Owner, v.ID, event.Event, zap.String("detail", containerLogReason(event.Detail)))
		}
		return
	}
	if event.Event != wire.ContainerGatewayUsageLimitReached && event.Event != wire.ContainerGatewayBudgetExhausted {
		return
	}
	if v.Purpose == "run" {
		a.finishHostedContainerEvent(ctx, v, event.Event)
		return
	}
	if event.Event == wire.ContainerGatewayUsageLimitReached {
		if err := containerState.tickets.onGatewayUsageLimit(ctx, v.Owner, v.ID); err != nil {
			a.log.Warn("container usage-limit stop pending")
		}
	}
}
