package relay

import (
	"context"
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
	defer q.mu.Unlock()
	if _, pending := q.pending[work.session]; pending {
		work.replyCode("retry")
		return
	}
	select {
	case q.queue <- work:
		q.pending[work.session] = struct{}{}
	default:
		work.replyCode("retry")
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
		out, err := a.handleConvStreamOpen(ctx, work.machine, work.conn.convStoreOwner, *work.open)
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

func (a *App) handleConvStreamOpen(ctx context.Context, machine, owner string, req wire.ConvStreamOpen) (wire.ConvStreamState, error) {
	initial := convStoredStream{Machine: machine, Owner: owner}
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
	return a.convStore.open(ctx, initial, req)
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
