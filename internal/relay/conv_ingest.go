package relay

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

const (
	convIngestConcurrency = 4
	convIngestQueueLength = 256
)

type convIngestQueue struct {
	once    sync.Once
	queue   chan convIngestWork
	mu      sync.Mutex
	pending map[string]struct{} // session IDs currently queued or running
	// detached holds each machine's latest legacy detach stamp, raised before
	// the detach writes: an open from an older connection is refused.
	detached map[string]int64
}

func (q *convIngestQueue) raiseDetach(machine string, gen int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.detached == nil {
		q.detached = map[string]int64{}
	}
	q.detached[machine] = max(q.detached[machine], gen)
}

func (q *convIngestQueue) supersededBy(machine string, gen int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.detached[machine] > gen
}

type convIngestWork struct {
	machine, session string
	conn             *wsConn
	open             *wire.ConvStreamOpen
	ingest           *wire.ConvIngest
}

func init() {
	registerLoop("conv", "convIngestWorkers", loopPhase("main.runTerminalPushOutbox"), func(ctx context.Context, a *App) {
		if a.convStore != nil {
			a.startConvIngestWorkers(ctx)
		}
	})
}

func (a *App) startConvIngestWorkers(ctx context.Context) {
	q := &a.convIngestQueue
	q.once.Do(func() {
		q.queue = make(chan convIngestWork, convIngestQueueLength)
		q.pending = make(map[string]struct{}, convIngestQueueLength+convIngestConcurrency)
		for range convIngestConcurrency {
			go a.convIngestWorkers(ctx)
		}
	})
}

func (a *App) admitConvIngest(work convIngestWork) {
	if a.convStore == nil || !work.conn.convStoreCap || len(work.session) > 191 ||
		work.session == "" || strings.TrimSpace(work.session) != work.session {
		work.replyCode(convSessionUnknown)
		return
	}
	q := &a.convIngestQueue
	a.startConvIngestWorkers(a.backgroundParent())
	if !q.mu.TryLock() {
		work.replyCode("retry")
		return
	}
	queued := false
	if _, pending := q.pending[work.session]; !pending {
		select {
		case q.queue <- work:
			q.pending[work.session] = struct{}{}
			queued = true
		default:
		}
	}
	q.mu.Unlock()
	// The reply takes the connection's send lock; never under the admission lock.
	if !queued {
		work.replyCode("retry")
	}
}

// detachLegacyConvStreams moves streams opened by earlier connections to the
// legacy path when a connection without stream storage is admitted. The stamp
// bound leaves a later connection's streams alone, so the database write runs
// outside the machine gate.
func (a *App) detachLegacyConvStreams(machine string, conn *wsConn) {
	if !a.hub.isCurrentDaemon(machine, conn) {
		return
	}
	a.convIngestQueue.raiseDetach(machine, conn.convGen)
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 10*time.Second)
	defer cancel()
	if err := a.convStore.detach(ctx, machine, conn.convGen); err != nil {
		a.log.Warn("对话流切换到旧路径失败", zap.String("machine", machine), zap.Error(err))
	}
}

func (a *App) convIngestWorkers(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case w := <-a.convIngestQueue.queue:
			if a.hub.isCurrentDaemon(w.machine, w.conn) {
				a.processConvIngest(ctx, w)
			}
			a.convIngestQueue.mu.Lock()
			delete(a.convIngestQueue.pending, w.session)
			a.convIngestQueue.mu.Unlock()
		}
	}
}

func (a *App) processConvIngest(parent context.Context, work convIngestWork) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	if work.open != nil {
		out, err := a.handleConvStreamOpen(ctx, work.machine, work.conn.convStoreOwner, work.conn.convGen, *work.open)
		switch {
		case errors.Is(err, errConvSessionUnknown):
			work.replyCode(convSessionUnknown)
		case err != nil:
			a.log.Warn("对话流打开失败", zap.String("session", work.session), zap.Error(err))
			work.replyCode("retry")
		default:
			work.send(wire.TypeConvStreamState, out)
		}
		return
	}
	out, err := a.convStore.apply(ctx, work.machine, *work.ingest)
	switch {
	case errors.Is(err, errConvSessionUnknown):
		work.replyCode(convSessionUnknown)
		return
	case err != nil:
		a.log.Warn("对话条目入库失败", zap.String("session", work.session), zap.Error(err))
		work.replyCode("retry")
		return
	}
	work.send(wire.TypeConvIngestAck, out.ack)
	if len(out.hides) > 0 {
		if f, err := wire.NewFrame(wire.TypeConvEvent, wire.ConvDelta{SessionID: work.session, Op: wire.ConvOpHide, Hides: out.hides}); err == nil {
			a.broadcastConversation(work.session, f)
		}
	}
	if out.stored {
		if f, err := wire.NewFrame(wire.TypeConvEvent, wire.ConvDelta{SessionID: work.session, Op: wire.ConvOpStored}); err == nil {
			a.broadcastConversation(work.session, f)
		}
	}
}

func (a *App) handleConvStreamOpen(ctx context.Context, machine, owner string, connGen int64, req wire.ConvStreamOpen) (wire.ConvStreamState, error) {
	initial := convStoredStream{Machine: machine, Owner: owner, ConnGen: connGen,
		superseded: func() bool { return a.convIngestQueue.supersededBy(machine, connGen) }}
	session, found := a.sessions.Get(req.SessionID)
	if !found {
		var err error
		session, found, err = a.sessions.GetArchived(ctx, req.SessionID)
		if err != nil {
			return wire.ConvStreamState{}, err
		}
	}
	if found && session.MachineID != machine {
		return wire.ConvStreamState{}, errConvSessionUnknown
	}
	if found {
		initial.ID, initial.State = req.SessionID, convLive
		if req.HasHistory {
			initial.State = convBackfilling
		}
		initial.Vendor = archiveVendorFallback(session.Vendor, req.Vendor)
		initial.Meta = convStoreMeta{Title: orDefault(req.Title, session.Title), Workspace: orDefault(req.Workspace, session.Workspace), AgentVersion: req.AgentVersion,
			Complete: req.Incomplete == "", Incomplete: req.Incomplete}
		if !session.StartedAt.IsZero() {
			initial.Meta.StartedAt = session.StartedAt.UnixMilli()
		}
	}
	if _, ok := a.convStore.(mysqlConvStore); !ok {
		return a.convStore.open(ctx, initial, req)
	}
	var out wire.ConvStreamState
	err := a.withArchiveCredential(ctx, machine, func(ctx context.Context, hold archiveCredentialHold) error {
		initial.hold = hold
		var err error
		out, err = a.convStore.open(ctx, initial, req)
		return err
	})
	return out, err
}

// convOpenInvalid 回给载荷解码不了的 open；ingest 的同类情况回 batch_invalid。
const convOpenInvalid = "open_invalid"

// refuseUndecodableConvFrame 应答载荷解码失败的 open / ingest：尽量取出 sessionId 与 batch，
// 回明确的拒绝码，不静默吞掉（对端收不到任何回应会一直重发同一个坏请求）。
func refuseUndecodableConvFrame(conn *wsConn, f wire.Frame) {
	var envelope struct {
		SessionID json.RawMessage `json:"sessionId"`
		Batch     json.RawMessage `json:"batch"`
	}
	var session string
	var batch int64
	if f.Decode(&envelope) == nil {
		_ = json.Unmarshal(envelope.SessionID, &session)
		_ = json.Unmarshal(envelope.Batch, &batch)
	}
	work := convIngestWork{session: session, conn: conn}
	if f.Type == wire.TypeConvStreamOpen {
		work.open = &wire.ConvStreamOpen{SessionID: session}
		work.replyCode(convOpenInvalid)
		return
	}
	work.ingest = &wire.ConvIngest{SessionID: session, Batch: batch}
	work.replyCode(convBatchInvalid)
}

func (w convIngestWork) send(typ wire.Type, body any) {
	if f, err := wire.NewFrame(typ, body); err == nil {
		w.conn.enqueue(f)
	}
}

func (w convIngestWork) replyCode(code string) {
	if w.open != nil {
		w.send(wire.TypeConvStreamState, wire.ConvStreamState{SessionID: w.session, Code: code})
		return
	}
	ack := wire.ConvIngestAck{SessionID: w.session, Batch: w.ingest.Batch, Result: "refused", Code: code}
	if code == "retry" {
		ack.Result, ack.RetryAfterMs = "retry", 2000+rand.IntN(8001)
	}
	w.send(wire.TypeConvIngestAck, ack)
}

func (a *App) convStoreEnabled() bool {
	return a.convStore != nil && !a.cfg.ConvStoreOff
}
