package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

const (
	convStreamOpening   = "opening"
	convStreamStreaming = "streaming"
	convStreamClosing   = "closing"
	convStreamClosed    = "closed"
	convStreamLegacy    = "legacy"

	convIngestItems    = 128
	convIngestBytes    = 256 << 10
	convMaxIngestFrame = 4 << 20
	convBackfillTail   = 256 << 20

	// A body that keeps failing is treated as refused after either limit, so
	// it cannot hold back the items and the End queued behind it.
	convBodyAttempts = 5
	convBodyRetryFor = 10 * time.Minute
	// One flush uploads at most this many bodies, or for this long, before it
	// lets a batch go out.
	convBodyDrain    = 32
	convBodyDrainFor = time.Second
)

type convBodyTry struct {
	n     int
	first time.Time
}

type convStream struct {
	mu             sync.Mutex
	link           *RelayLink
	proj           *convproj.Projection
	session        string
	mode           string
	req            wire.ConvStreamOpen
	wake           chan struct{}
	done           chan struct{}
	first          time.Time
	openAt         time.Time
	initial        bool
	awaitHello     bool
	resync         *wire.ConvStreamState
	resyncWith     func(wire.ConvStreamState)
	resyncing      bool
	resyncDeferred bool
	helloResets    uint64 // hello.ack resets so far
	resyncTaken    uint64 // helloResets when resyncWith took the state
	committed      []wire.ConvSeqID
	pending        map[int64]struct{}
	hides          []wire.ConvSeqRange
	reanchor       []wire.ConvReanchor
	carry          *wire.ConvCursor
	carrySettled   bool
	carryEpoch     uint64
	change         uint64 // native session changes noted so far
	changeOpen     bool   // the last change is not accepted up to batch releasing
	releasing      int64
	releasingFor   uint64 // the change whose cursor batch releasing released
	staleBelow     uint64 // ingest progress taken before the last Seed or Reset is dropped
	frozen         []wire.ConvIngest
	sealing        bool
	reseed         bool
	bodyQueue      map[string]convproj.ConvBody
	bodyDone       map[string]string
	bodyRetryAt    time.Time
	bodyTry        map[string]convBodyTry
	incomplete     bool
	bodyBytes      int64
	inflight       *wire.ConvIngest
	// settled and reconcile carry acknowledgements and committed versions
	// from the dispatch goroutine to the run goroutine, which applies them to
	// pending with the projection; onAck and onState only record them.
	settled      []wire.ConvIngest
	reconcile    []wire.ConvSeqID
	reconcileDue bool
	// settling counts settle passes running without s.mu; sequences added
	// meanwhile go to touched and stay pending. resets changes whenever
	// pending is replaced, which discards a pass computed before it.
	settling       int
	touched        map[int64]struct{}
	resets         uint64
	ackThrough     int64
	sentAt         time.Time
	firstSentAt    atomic.Int64
	retryAt        time.Time
	retries        int
	nextBatch      int64
	endValue       *wire.ConvIngestEnd
	force          bool
	caughtUp       bool
	reportRejected bool
	parent         string
	parentWarned   bool
	hideFromSrc    *wire.ConvSrc
	bodyRejected   atomic.Int64
	lastReject     atomic.Pointer[convUploadReject]
	diag           atomic.Pointer[convStreamDiag]
	// reread replays an ended session's record from the relay cursor on a
	// fresh uploader; its own reader has exited and cannot take a resync.
	reread func(end wire.ConvIngestEnd)
}

type convUploadReject struct {
	Code string
	At   time.Time
}

func (s *convStream) noteReject(code string, body bool) {
	s.incomplete = true
	s.recordReject(code)
	if body {
		s.bodyRejected.Add(1)
	}
}

// recordReject keeps the last refusal for diagnostics without marking the
// record incomplete: a refusal followed by a reopen replays what was refused.
func (s *convStream) recordReject(code string) {
	s.lastReject.Store(&convUploadReject{Code: code, At: time.Now()})
}

// markIncomplete records that part of the native record could not be read:
// the End then reports the record as incomplete, and a non-empty reason is
// kept on the stream as the open would carry it.
func (s *convStream) markIncomplete(path, reason string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.incomplete = true
	if reason != "" {
		s.req.Incomplete = reason
	}
	s.mu.Unlock()
	if s.link != nil && s.link.log != nil {
		s.link.log.Warn("conversation record prefix unreadable", zap.String("session", s.session), zap.String("path", path))
	}
}

func (s *convStream) logReject(code string) {
	if s.link != nil && s.link.log != nil {
		fields := []zap.Field{zap.String("session", s.session), zap.String("code", code), zap.Int64("bodyRejected", s.bodyRejected.Load())}
		if last := s.lastReject.Load(); last != nil && last.Code == code {
			fields = append(fields, zap.Duration("rejectedAgo", time.Since(last.At)))
		}
		if code == "open_invalid" {
			fields = append(fields, zap.Int64("openRefused", s.link.convOpenRefused.Load()))
		}
		s.link.log.Warn("对话上传被拒", fields...)
	}
}

func (l *RelayLink) newConvStream(session, vendor, version, title, workspace string) *convStream {
	if !l.cfg.Archive {
		return nil
	}
	return &convStream{
		link: l, session: session, mode: convStreamOpening, initial: true, wake: make(chan struct{}, 1),
		req:     wire.ConvStreamOpen{SessionID: session, Vendor: vendor, AgentVersion: version, Title: title, Workspace: workspace},
		pending: make(map[int64]struct{}), bodyQueue: make(map[string]convproj.ConvBody), bodyDone: make(map[string]string),
	}
}

func (s *convStream) options(opt *convproj.Options) {
	if s != nil {
		opt.Ingest, opt.BodySink = s.add, s.uploadBody
	}
}

func (s *convStream) open(proj *convproj.Projection, history bool, nativeSize int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.proj != nil {
		s.mu.Unlock()
		return
	}
	s.proj, s.req.HasHistory = proj, history
	s.done = make(chan struct{})
	if history && nativeSize > convBackfillTail {
		s.req.Incomplete = "head_skipped"
	}
	s.publishDiagLocked()
	if s.req.Existing {
		if _, loaded := s.link.convStreams.LoadOrStore(s.session, s); loaded {
			s.mode = convStreamClosed
			close(s.done)
			s.mu.Unlock()
			return
		}
	} else {
		s.link.convStreams.Store(s.session, s)
	}
	s.mu.Unlock()
	go s.run()
	s.signal()
}

func (s *convStream) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *convStream) active() (int64, bool) {
	if s == nil {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ackThrough, s.mode == convStreamStreaming || s.mode == convStreamClosing
}

// tailAnswer 是 Tail 请求的三种去向。
type tailAnswer int

const (
	tailOriginal tailAnswer = iota // 走原来的快照
	tailBusy                       // 回可重试的 snapshot_busy
	tailPage                       // 回 tail=true 的尾页
)

// tailRoute 在同一次加锁里定下一个 Tail 请求回什么，终端与 ACP 共用：
//   - 流在 streaming / closing：回尾页，附已确认位置；
//   - 流还在 opening（重连后打开请求收到 retry，或已提交条目还在分页）：库里的首屏仍可读、网页会来要尾巴，
//     但此刻给不出可靠的尾页，回 tail=false 的整窗网页会直接丢掉，所以带编号的请求按原请求号回 snapshot_busy；
//   - 入库能力没协商下来（中继没下发 conv.store.v1）时流会一直停在 opening，不拒绝，走原路；
//   - 没有编号（内部自发的快照）或编号超长的请求对不回发起方，同样走原路。
func (s *convStream) tailRoute(req wire.ConvSnapshotRequest) (tailAnswer, int64) {
	if s == nil || !req.Tail {
		return tailOriginal, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.mode == convStreamStreaming || s.mode == convStreamClosing:
		return tailPage, s.ackThrough
	case s.mode == convStreamOpening && req.RequestID != "" && len(req.RequestID) <= 128 &&
		(s.link == nil || s.link.convStoreAck.Load()):
		return tailBusy, 0
	}
	return tailOriginal, 0
}

// snapshotBusyFrame 是 tailRoute 回 tailBusy 时回给发起方的拒绝帧，请求号与原请求一致。
func snapshotBusyFrame(req wire.ConvSnapshotRequest) (wire.Frame, bool) {
	f, err := wire.NewFrame(wire.TypeConvSnapshotDenied, wire.ConvSnapshotDenied{
		SessionID: req.SessionID, RequestID: req.RequestID, Reason: wire.ConvSnapshotDeniedBusy,
	})
	return f, err == nil
}

func (s *convStream) add(p convproj.IngestProgress) {
	s.mu.Lock()
	if s.mode == convStreamLegacy || s.mode == convStreamClosed || p.Resets < s.staleBelow {
		s.mu.Unlock()
		return
	}
	if s.mode == convStreamOpening && s.initial && !s.link.convStoreAck.Load() {
		s.reseed = true
		s.req.HasHistory = true
		s.publishDiagLocked()
		s.mu.Unlock()
		return
	}
	if s.pending == nil {
		s.pending = make(map[int64]struct{})
	}
	if len(p.Final) > 0 && s.first.IsZero() {
		s.first = time.Now()
	}
	for _, seq := range p.Final {
		s.pending[seq] = struct{}{}
		if s.settling > 0 {
			if s.touched == nil {
				s.touched = make(map[int64]struct{})
			}
			s.touched[seq] = struct{}{}
		}
	}
	s.hides = append(s.hides, p.Hides...)
	s.reanchor = append(s.reanchor, p.Reanchor...)
	for seq := range s.pending {
		if len(p.Hides) == 0 {
			break
		}
		for _, span := range p.Hides {
			if seq >= span.From && seq <= span.To {
				delete(s.pending, seq)
				break
			}
		}
	}
	if p.MissingParent != "" {
		s.parent = p.MissingParent
	}
	if p.Rebuild != nil {
		s.sealing = false
		s.carry = &wire.ConvCursor{Gen: p.Rebuild.NewGen}
		s.carrySettled = false
		s.carryEpoch++
	}
	if p.Settled {
		s.carrySettled = true
		s.force = true
	}
	s.force = s.force || p.TurnEnded
	s.publishDiagLocked()
	s.mu.Unlock()
	s.signal()
}

func (s *convStream) markCaughtUp() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.mode != convStreamLegacy && s.mode != convStreamClosed {
		s.caughtUp, s.force = true, true
	}
	s.mu.Unlock()
	s.signal()
}

func (s *convStream) missingParent() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.parent
}

func (s *convStream) resolveParent(parent string, source *wire.ConvSrc, found bool) {
	s.mu.Lock()
	warn := false
	if s.parent == parent {
		s.parent, s.hideFromSrc, s.force = "", source, true
		if !found && !s.parentWarned {
			s.parentWarned, warn = true, true
		}
		s.publishDiagLocked()
	}
	s.mu.Unlock()
	if warn && s.link != nil && s.link.log != nil {
		s.link.log.Warn("对话原生记录缺少父节点", zap.String("session", s.session))
	}
	s.signal()
}

func (s *convStream) takeResync() *wire.ConvStreamState {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.resync
	s.resync = nil
	s.publishDiagLocked()
	return state
}

func (s *convStream) restoreResync(state *wire.ConvStreamState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resync == nil && s.mode == convStreamOpening {
		s.resync = state
		s.publishDiagLocked()
	}
}

func (s *convStream) deferResync(state wire.ConvStreamState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resyncing = false
	// A hello.ack since the state was taken belongs to a newer open; the old state is dropped.
	if s.mode == convStreamOpening && s.resync == nil && s.resyncTaken == s.helloResets {
		s.resync, s.resyncDeferred = &state, true
		s.publishDiagLocked()
	}
}

// wakeDeferredResync wakes the uploader to flush a resync that was waiting for live work.
func (s *convStream) wakeDeferredResync() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resync != nil && s.resyncDeferred {
		s.resyncDeferred = false
		s.signal()
	}
}

func (s *convStream) beginResync() {
	s.mu.Lock()
	clear(s.pending)
	clear(s.touched)
	s.resets++
	s.settled, s.reconcile, s.reconcileDue = nil, nil, false
	s.inflight, s.frozen = nil, nil
	s.reanchor, s.hides, s.hideFromSrc = nil, nil, nil
	s.dropCarryLocked()
	s.sealing, s.changeOpen = false, false
	s.dropStaleLocked()
	s.firstSentAt.Store(0)
	s.sentAt, s.retryAt = time.Time{}, time.Time{}
	s.mu.Unlock()
}

// dropStaleLocked voids the progress the projection has already taken: the
// caller replaces the projection next.
func (s *convStream) dropStaleLocked() {
	if s.proj != nil {
		s.staleBelow = s.proj.Resets() + 1
	}
}

// noteChange records a native session change when it is detected, before its
// Rebuild reaches the uploader. A release sent for an earlier change does not
// confirm it, and none is sent until the change's Rebuild arrives.
func (s *convStream) noteChange() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.change++
	s.changeOpen, s.sealing = true, true
	s.dropStaleLocked()
	s.mu.Unlock()
}

// changeUnconfirmed reports a native session change whose hides and
// reanchors the relay has not accepted yet.
func (s *convStream) changeUnconfirmed() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changeOpen
}

// reopenedAfterEnd takes back the End of a replay that the relay reopened,
// so the replay from the new cursor sends it again.
func (s *convStream) reopenedAfterEnd() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode != convStreamOpening || s.resync == nil {
		return false
	}
	s.endValue = nil
	return true
}

func (s *convStream) dropCarryLocked() {
	s.carry = nil
	s.carrySettled = false
	s.carryEpoch++
}

func (s *convStream) closeIncomplete() {
	if s == nil {
		return
	}
	s.markIncomplete("", "")
	s.mu.Lock()
	s.mode = convStreamClosed
	s.firstSentAt.Store(0)
	s.publishDiagLocked()
	s.mu.Unlock()
	s.signal()
}

func (s *convStream) finishResync(state wire.ConvStreamState) {
	s.mu.Lock()
	s.resyncing = false
	if s.mode == convStreamClosed {
		s.mu.Unlock()
		return
	}
	s.ackThrough = state.Through
	s.mode, s.initial = convStreamStreaming, false
	s.first = time.Now()
	s.force = true
	s.publishDiagLocked()
	s.mu.Unlock()
	s.signal()
}

func (s *convStream) end(at int64, outcome wire.ConvRecordOutcome, complete bool) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	if s.mode == convStreamLegacy || s.mode == convStreamClosed {
		s.mu.Unlock()
		return false
	}
	if s.mode == convStreamOpening && s.link != nil && !s.link.convStoreAck.Load() {
		// The relay dropped the capability before the process ended: nothing
		// will carry this End, so the old record path takes it and the
		// uploader exits.
		s.mode = convStreamClosed
		s.firstSentAt.Store(0)
		s.publishDiagLocked()
		s.mu.Unlock()
		s.signal()
		return false
	}
	s.endValue = &wire.ConvIngestEnd{EndedAt: at, Outcome: outcome, Complete: complete}
	s.mu.Unlock()
	s.signal()
	return true
}

func (s *convStream) run() {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	defer close(s.done)
	defer s.link.convStreams.CompareAndDelete(s.session, s)
	for {
		select {
		case <-s.link.sup.ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
		if current, ok := s.link.convStreams.Load(s.session); !ok || current != s {
			return
		}
		if !s.flush(time.Now()) {
			return
		}
	}
}

func (s *convStream) flush(now time.Time) bool {
	s.settle()
	s.mu.Lock()
	mode := s.mode
	switch mode {
	case convStreamLegacy, convStreamClosed:
		s.mu.Unlock()
		return false
	case convStreamOpening:
		return s.flushOpeningLocked(now)
	}
	if s.inflight != nil {
		if now.Before(s.retryAt) || !s.sentAt.IsZero() && now.Sub(s.sentAt) < 30*time.Second {
			s.mu.Unlock()
			return true
		}
		req := *s.inflight
		s.sentAt = now
		s.publishDiagLocked()
		s.mu.Unlock()
		s.sendBatch(req, now)
		return true
	}
	if body := s.nextBodyLocked(now); body.Ref.ID != "" {
		signal, modeChanged := s.uploadBodiesLocked(mode, body)
		if signal {
			defer s.signal()
		}
		if modeChanged {
			return true
		}
		// The uploads took time: the batch below is stamped with the current
		// time, not the time this pass began.
		now = time.Now()
	}
	if s.sealing || s.parent != "" || now.Before(s.retryAt) ||
		(len(s.frozen) == 0 && !s.force && s.endValue == nil && len(s.hides) == 0 && len(s.reanchor) == 0 && s.hideFromSrc == nil &&
			len(s.pending) < convIngestItems && (s.first.IsZero() || now.Sub(s.first) < 2*time.Second)) {
		s.mu.Unlock()
		return true
	}

	batch := s.nextBatch + 1
	if len(s.frozen) > 0 {
		return s.sendFrozenLocked(batch, now)
	}
	seqs := s.batchSeqs(convIngestItems)
	hides := slices.Clone(s.hides)
	reanchor := slices.Clone(s.reanchor[:min(len(s.reanchor), convIngestItems)])
	hideFromSrc := s.hideFromSrc
	end, caught := s.endValue, s.caughtUp
	takesAll := len(reanchor) == len(s.reanchor) && len(hides) == len(s.hides) && hideFromSrc == s.hideFromSrc
	release := s.carry != nil && s.carrySettled && takesAll
	hold := s.carry != nil && !release
	var held wire.ConvCursor
	if hold {
		held, end = *s.carry, nil
	}
	epoch := s.carryEpoch
	limit := convIngestItems
	if hideFromSrc != nil {
		limit = 0
	}
	items, positions := s.proj.IngestBatch(seqs, limit)
	if limit > 0 && len(items) == 0 && len(seqs) > 0 {
		for _, seq := range seqs[:min(len(seqs), convIngestItems)] {
			delete(s.pending, seq)
		}
		s.force = true
		s.mu.Unlock()
		return true
	}
	for i := range items {
		if !s.prepareBodyRefs(&items[i].Item) {
			items = items[:i]
			break
		}
	}
	if len(items) == 0 && len(seqs) > 0 && len(positions) > 1 {
		s.mu.Unlock()
		return true
	}
	s.force = false
	s.mu.Unlock()

	req := wire.ConvIngest{SessionID: s.session, Batch: batch, Gen: positions[0].Cursor.Gen, Reanchor: reanchor, Hides: hides, HideFromSrc: hideFromSrc}
	support := s.proj.Snapshot(wire.ConvSnapshotRequest{TurnOnly: true}).Support
	req.Support = &support
	oversize := fitConvBatch(s.session, &req, items, positions, len(seqs), end, caught)
	s.mu.Lock()
	if s.mode != mode || s.sealing || len(s.frozen) > 0 || s.carryEpoch != epoch {
		s.mu.Unlock()
		return true
	}
	if oversize {
		s.noteReject("item_too_large", false)
	}
	if hold {
		req.Cursor = held
	}
	if s.incomplete && req.End != nil {
		end := *req.End
		end.Complete = false
		end.Incomplete = s.req.Incomplete // C1
		req.End = &end
	}
	s.hides = s.hides[len(hides):]
	s.reanchor = s.reanchor[len(reanchor):]
	if s.hideFromSrc == hideFromSrc {
		s.hideFromSrc = nil
	}
	if release {
		s.dropCarryLocked()
		s.releasing, s.releasingFor = req.Batch, s.change
	}
	if req.CaughtUp {
		s.caughtUp = false
	}
	s.startBatch(req, now)
	s.mu.Unlock()
	if oversize {
		s.logReject("item_too_large")
	}
	s.sendBatch(req, now)
	return true
}

// flushOpeningLocked handles a stream that is not open yet: an End waiting for a resync is
// handed to the reread, otherwise conv.stream.open is sent when it is due. Called with s.mu
// held; returns with it released.
func (s *convStream) flushOpeningLocked(now time.Time) bool {
	if s.resync != nil && s.endValue != nil && s.reread != nil {
		end, reread := *s.endValue, s.reread
		s.mode = convStreamClosed
		s.firstSentAt.Store(0)
		s.publishDiagLocked()
		s.mu.Unlock()
		s.link.convStreams.CompareAndDelete(s.session, s)
		go reread(end)
		return false
	}
	if s.resync != nil && s.resyncWith != nil && !s.resyncing && !s.resyncDeferred {
		state := *s.resync
		s.resync, s.resyncing = nil, true
		s.resyncTaken = s.helloResets
		s.mu.Unlock()
		go s.resyncWith(state)
		return true
	}
	if !s.link.convStoreAck.Load() || s.awaitHello || s.resync != nil || s.resyncing || !s.openAt.IsZero() && now.Sub(s.openAt) < 10*time.Second {
		s.mu.Unlock()
		return true
	}
	req := s.req
	if len(s.committed) > 0 {
		req.CommittedAfterSeq = s.committed[len(s.committed)-1].Seq
	}
	s.openAt = now
	s.publishDiagLocked()
	s.mu.Unlock()
	if s.send(wire.TypeConvStreamOpen, req) != 1 {
		s.mu.Lock()
		s.openAt = time.Time{}
		s.publishDiagLocked()
		s.mu.Unlock()
	}
	return true
}

// uploadBodiesLocked uploads queued bodies, starting with body, and tells the projection about
// the rejected ones. Called with s.mu held. signal reports that bodies are still queued with no
// retry pending, so the caller wakes the uploader again when it returns. modeChanged reports
// that the stream left mode meanwhile; s.mu is then released, otherwise it is still held.
func (s *convStream) uploadBodiesLocked(mode string, body convproj.ConvBody) (signal, modeChanged bool) {
	// Drain the queue in this pass instead of one body per tick, but yield
	// after convBodyDrain bodies or convBodyDrainFor so a batch and the End
	// can go out between runs. The lock is never held across an upload.
	var rejected [][2]string
	started := time.Now()
	for n := 1; ; n++ {
		// The hard limit is checked before a PUT: a body whose time is up is
		// not sent again.
		result, wait := "blob_timeout", time.Duration(0)
		if try := s.bodyTry[body.Ref.ID]; try.first.IsZero() || time.Since(try.first) < convBodyRetryFor {
			s.mu.Unlock()
			result, wait = s.link.uploadConvBlob(s.session, body)
			s.mu.Lock()
		}
		if result == "retry" {
			try := s.bodyTry[body.Ref.ID]
			if try.first.IsZero() {
				try.first = time.Now()
			}
			try.n++
			if try.n >= convBodyAttempts {
				result = "blob_timeout"
			} else {
				if s.bodyTry == nil {
					s.bodyTry = make(map[string]convBodyTry)
				}
				s.bodyTry[body.Ref.ID] = try
			}
		}
		switch result {
		case "retry", "throttled":
			// Throttling only waits for the relay's Retry-After and is not
			// counted as a failed attempt.
			s.bodyRetryAt = time.Now().Add(max(time.Second, wait))
		default:
			delete(s.bodyQueue, body.Ref.ID)
			delete(s.bodyTry, body.Ref.ID)
			s.bodyBytes -= body.Ref.Bytes
			s.bodyDone[body.Ref.ID] = result
			s.bodyRetryAt = time.Time{}
			if result != "ok" {
				s.noteReject(result, true)
				rejected = append(rejected, [2]string{body.Ref.ID, result})
			}
		}
		if result == "retry" || result == "throttled" || s.mode != mode || n >= convBodyDrain || time.Since(started) >= convBodyDrainFor {
			break
		}
		if body = s.nextBodyLocked(time.Now()); body.Ref.ID == "" {
			break
		}
	}
	s.publishDiagLocked()
	signal = len(s.bodyQueue) > 0 && s.bodyRetryAt.IsZero()
	if len(rejected) > 0 {
		// The projection may call back into the uploader, so it is told
		// unlocked; the items that can already go are still batched below.
		s.mu.Unlock()
		for _, r := range rejected {
			s.logReject(r[1])
			s.proj.RejectBody(r[0])
		}
		s.mu.Lock()
	}
	if s.mode != mode {
		s.mu.Unlock()
		return signal, true
	}
	return signal, false
}

// sendFrozenLocked sends the oldest frozen batch under the number batch once its bodies are
// ready. Called with s.mu held; returns with it released.
func (s *convStream) sendFrozenLocked(batch int64, now time.Time) bool {
	req := s.frozen[0]
	req.Batch = batch
	req.Items = slices.Clone(req.Items)
	for i := range req.Items {
		if !s.prepareBodyRefs(&req.Items[i].Item) {
			s.mu.Unlock()
			return true
		}
	}
	s.frozen[0] = wire.ConvIngest{}
	s.frozen = s.frozen[1:]
	s.startBatch(req, now)
	s.mu.Unlock()
	s.sendBatch(req, now)
	return true
}

// nextBodyLocked returns a queued body that may be uploaded now, or a zero body.
func (s *convStream) nextBodyLocked(now time.Time) convproj.ConvBody {
	if now.Before(s.bodyRetryAt) {
		return convproj.ConvBody{}
	}
	for _, body := range s.bodyQueue {
		return body
	}
	return convproj.ConvBody{}
}

func (s *convStream) pendingSeqs() []int64 {
	seqs := make([]int64, 0, len(s.pending))
	for seq := range s.pending {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	return seqs
}

// batchSeqs returns the n lowest pending sequences in order, followed by the
// rest unordered; only the batch head is sorted.
func (s *convStream) batchSeqs(n int) []int64 {
	seqs := make([]int64, 0, len(s.pending))
	for seq := range s.pending {
		seqs = append(seqs, seq)
	}
	if n <= 0 || len(seqs) <= n {
		slices.Sort(seqs)
		return seqs
	}
	// Max-heap of the n lowest seen so far, kept in seqs[:n].
	head := seqs[:n]
	down := func(i int) {
		for {
			c := 2*i + 1
			if c >= n {
				return
			}
			if c+1 < n && head[c+1] > head[c] {
				c++
			}
			if head[i] >= head[c] {
				return
			}
			head[i], head[c] = head[c], head[i]
			i = c
		}
	}
	for i := n/2 - 1; i >= 0; i-- {
		down(i)
	}
	for i := n; i < len(seqs); i++ {
		if seqs[i] < head[0] {
			head[0], seqs[i] = seqs[i], head[0]
			down(0)
		}
	}
	slices.Sort(head)
	return seqs
}

func (s *convStream) startBatch(req wire.ConvIngest, now time.Time) {
	s.nextBatch, s.inflight, s.sentAt = req.Batch, &req, now
	if req.End != nil {
		s.mode = convStreamClosing
	}
	s.publishDiagLocked()
}

// fitConvBatch sizes the encoded frame, including its envelope and metadata.
// A single item can exceed the batching target, but must fit the relay limit.
func fitConvBatch(session string, req *wire.ConvIngest, items []wire.ConvIngestItem, positions []convproj.IngestPosition, pending int, end *wire.ConvIngestEnd, caught bool) bool {
	oversize := false
	for i, item := range items {
		if wire.ConvItemTextBytes(item.Item) <= wire.ConvMaxItemText {
			continue
		}
		if !oversize {
			items = slices.Clone(items)
			oversize = true
		}
		items[i] = convPreviewItem(session, item)
	}
	setSize := func(n int) {
		req.Items = items[:n]
		req.Through, req.Cursor = positions[n].Through, positions[n].Cursor
		req.End, req.CaughtUp = nil, false
		if n == pending {
			req.End, req.CaughtUp = end, caught
		}
	}
	setSize(len(items))
	for len(req.Items) > 1 && convIngestFrameSize(*req) > convIngestBytes {
		setSize(len(req.Items) / 2)
	}
	if len(req.Items) == 1 && convIngestFrameSize(*req) > convMaxIngestFrame {
		items = slices.Clone(items[:1])
		items[0] = convPreviewItem(session, items[0])
		setSize(1)
		return true
	}
	return oversize
}

func convIngestFrameSize(req wire.ConvIngest) int {
	frame, err := wire.NewFrame(wire.TypeConvIngest, req)
	if err != nil {
		return convMaxIngestFrame + 1
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		return convMaxIngestFrame + 1
	}
	return len(raw)
}

func convPreviewItem(session string, input wire.ConvIngestItem) wire.ConvIngestItem {
	it := input.Item
	text := it.Text
	if text == "" {
		text = it.Detail
	}
	text = redact.String(string(secretEgressText(session, []byte(text), secretExitArchive)))
	if len(text) > 4096 {
		text = text[:4096]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	preview := wire.ConvItem{ID: it.ID, Seq: it.Seq, Ver: it.Ver, Kind: it.Kind, Turn: it.Turn,
		State: it.State, At: it.At, Text: text}
	if it.Result != nil {
		result := *it.Result
		result.Ref = nil
		preview.Result = &result
	}
	input.Item, input.Paths = preview, nil
	return input
}

func (s *convStream) sendBatch(req wire.ConvIngest, now time.Time) {
	status := s.send(wire.TypeConvIngest, req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight != nil && s.inflight.Batch == req.Batch {
		if status == 1 {
			// The wait for an ACK starts when the batch is actually queued.
			s.firstSentAt.CompareAndSwap(0, time.Now().UnixNano())
		} else {
			s.sentAt = time.Time{}
			s.retryAt = now.Add(time.Second)
			s.publishDiagLocked()
		}
	}
}

func (s *convStream) sealGeneration() {
	if s == nil {
		return
	}
	s.settle()
	s.mu.Lock()
	if s.proj == nil || s.mode == convStreamClosed || s.mode == convStreamLegacy {
		s.mu.Unlock()
		return
	}
	s.sealing = true
	s.publishDiagLocked()
	seqs := s.pendingSeqs()
	clear(s.pending)
	s.resets++
	resets := s.resets
	s.dropStaleLocked()
	nextBatch := s.nextBatch
	carry := s.carry
	hides, source := s.hides, s.hideFromSrc
	s.hides, s.reanchor, s.hideFromSrc = nil, nil, nil
	s.mu.Unlock()

	items, positions := s.proj.IngestBatch(seqs, len(seqs))
	last := positions[len(positions)-1]
	gen := last.Cursor.Gen
	var frozen []wire.ConvIngest
	if len(hides) > 0 || source != nil {
		first := positions[0]
		frozen = append(frozen, wire.ConvIngest{SessionID: s.session, Gen: gen, Hides: hides,
			HideFromSrc: source, Through: first.Through, Cursor: first.Cursor})
	}
	oversize := false
	for offset := 0; offset < len(items); {
		count := min(len(items)-offset, convIngestItems)
		req := wire.ConvIngest{SessionID: s.session, Gen: gen, Batch: nextBatch + int64(len(frozen)) + 1}
		oversize = fitConvBatch(s.session, &req, items[offset:offset+count], positions[offset:offset+count+1], -1, nil, false) || oversize
		frozen = append(frozen, req)
		offset += len(req.Items)
	}
	cursor := wire.ConvCursor{Gen: gen + 1}
	hide := wire.ConvHideRange{Gen: gen}
	frozen = append(frozen, wire.ConvIngest{SessionID: s.session, Gen: gen, Rebuild: &wire.ConvRebuild{NewGen: cursor.Gen},
		Hide: &hide, Through: last.Through, Cursor: cursor})

	s.mu.Lock()
	if s.resets != resets {
		// A resync voided this generation while it was being sealed.
		s.mu.Unlock()
		return
	}
	if carry != nil {
		for i := range frozen[:len(frozen)-1] {
			frozen[i].Cursor = *carry
		}
	}
	s.dropCarryLocked()
	if oversize {
		s.noteReject("item_too_large", false)
	}
	s.frozen = append(s.frozen, frozen...)
	s.mu.Unlock()
	if oversize {
		s.logReject("item_too_large")
	}
	s.signal()
}

func (s *convStream) send(typ wire.Type, payload any) int {
	f, err := wire.NewFrame(typ, payload)
	if err != nil {
		return 0
	}
	return s.link.enqueueOrdinaryJSON(f)
}

func (s *convStream) onState(state wire.ConvStreamState) {
	s.mu.Lock()
	warn := ""
	defer func() {
		s.publishDiagLocked()
		s.mu.Unlock()
		if warn != "" {
			s.logReject(warn)
		}
	}()
	if s.mode != convStreamOpening {
		return
	}
	if state.State == "detached" {
		if s.req.Existing {
			s.mode = convStreamLegacy
		} else {
			s.awaitHello = true
			s.openAt = time.Time{}
			s.committed = nil
			s.reseed = true
			// C2: the relay refuses ingest on a detached stream, so the batches
			// in flight or frozen are void and the resync produces them again:
			// they are dropped, and the wait for the next hello.ack is not timed
			// as an upload.
			s.inflight, s.frozen, s.hides, s.reanchor, s.hideFromSrc = nil, nil, nil, nil, nil
			s.dropCarryLocked()
			s.firstSentAt.Store(0)
			s.sentAt, s.retryAt = time.Time{}, time.Time{}
		}
		return
	}
	switch state.Code {
	case "retry":
		s.openAt = time.Now().Add(-9 * time.Second)
		return
	case "stream_deleted", "session_unknown", "stream_absent":
		s.mode = convStreamClosed
		if state.Code == "session_unknown" {
			s.noteReject(state.Code, false)
			warn = state.Code
		}
		return
	case "open_invalid":
		// The relay could not decode the open: the stream ends refused and
		// uploads nothing more.
		s.mode = convStreamClosed
		s.firstSentAt.Store(0)
		s.noteReject(state.Code, false)
		if s.link != nil {
			s.link.convOpenRefused.Add(1)
		}
		warn = state.Code
		return
	case "batch_invalid":
		s.noteReject(state.Code, false)
		warn = state.Code
		s.committed = nil
		s.openAt = time.Now()
		return
	}
	if s.req.Existing && (state.State == "sealed" || state.State == "archived") {
		s.mode = convStreamClosed
		return
	}
	s.committed = append(s.committed, state.Committed...)
	if state.More {
		s.openAt = time.Time{}
		s.signal()
		return
	}
	state.Committed = s.committed
	s.committed = nil
	// C2: only the resync's catch-up ends backfilling, so a backfilling reply
	// takes it whether or not this uploader streamed before.
	resync := s.reseed || state.State == "backfilling" && s.endValue == nil ||
		s.initial && (s.req.Existing || state.Cursor != nil)
	if resync {
		s.reseed = false
		s.resync = &state
		return
	}
	s.reconcile, s.reconcileDue = state.Committed, true
	s.ackThrough = state.Through
	s.mode, s.initial = convStreamStreaming, false
	s.force = true
	s.sentAt, s.retryAt = time.Time{}, time.Time{}
	s.signal()
}

func (s *convStream) onAck(ack wire.ConvIngestAck) {
	s.mu.Lock()
	warn := ""
	defer func() {
		s.publishDiagLocked()
		s.mu.Unlock()
		if warn != "" {
			s.logReject(warn)
		}
	}()
	if s.inflight == nil || s.inflight.Batch != ack.Batch {
		return
	}
	switch ack.Result {
	case "ok":
		s.ackThrough = max(s.ackThrough, ack.Through)
		if s.inflight.Batch == s.releasing && s.releasingFor == s.change {
			s.changeOpen = false
		}
		if s.inflight.End != nil {
			s.mode = convStreamClosed
		}
		if len(ack.Rejected) > 0 && !s.reportRejected {
			s.reportRejected = true
			warn = ack.Rejected[0].Code
			s.noteReject(warn, false)
		}
		s.releaseBatch()
	case "retry":
		s.retries++
		pause := time.Duration(ack.RetryAfterMs) * time.Millisecond
		if pause <= 0 {
			pause = min(30*time.Second, (1<<min(s.retries-1, 5))*time.Second)
		}
		s.sentAt, s.retryAt = time.Time{}, time.Now().Add(pause)
	case "refused":
		if s.inflight.End != nil && s.mode != convStreamClosed {
			// Only the items are dropped; the End stays queued for the next batch.
			s.mode = convStreamStreaming
		}
		reopen := false
		switch ack.Code {
		case "session_unknown", "stream_deleted":
			s.mode = convStreamClosed
		case "batch_invalid":
			// Reopen at the relay cursor to replay the rejected generation or
			// regenerate reanchors and hides that did not commit.
			reopen = s.inflight.Rebuild != nil || len(s.inflight.Reanchor) > 0 || len(s.inflight.Hides) > 0 || s.inflight.HideFromSrc != nil
		}
		if ack.Code != "stream_deleted" {
			if reopen && s.mode != convStreamClosed {
				s.recordReject(ack.Code)
			} else {
				s.noteReject(ack.Code, false)
			}
			warn = ack.Code
		}
		// The next batch waits longer after each refusal in a row, so an End
		// the relay keeps refusing is not sent again at once.
		tries := s.retries + 1
		s.releaseBatch()
		s.retries = tries
		s.retryAt = time.Now().Add(min(30*time.Second, (1<<min(tries-1, 5))*time.Second))
		if reopen && s.mode != convStreamClosed {
			// Resync even when the relay has no cursor yet: the projection is
			// seeded again on the relay's generation.
			s.mode, s.initial, s.reseed = convStreamOpening, true, true
			s.openAt, s.resync, s.committed = time.Time{}, nil, nil
			s.frozen, s.hides, s.reanchor, s.hideFromSrc = nil, nil, nil, nil
			s.dropCarryLocked()
		}
	}
	s.signal()
}

// releaseBatch ends the in-flight batch. Its items leave pending later, in
// settle, only where the projection still holds the sent version.
func (s *convStream) releaseBatch() {
	if len(s.inflight.Items) != 0 {
		s.settled = append(s.settled, *s.inflight)
	} else if len(s.pending) == 0 {
		s.first = time.Time{}
	}
	s.inflight = nil
	s.firstSentAt.Store(0)
	s.sentAt, s.retryAt = time.Time{}, time.Time{}
	s.retries = 0
}

// settle applies acknowledgements and committed versions to pending. It runs
// on the run or reader goroutine, never on the dispatch goroutine, and calls
// the projection without s.mu: comparing against it walks and hashes items.
func (s *convStream) settle() {
	s.mu.Lock()
	committed, due, settled, proj, resets := s.reconcile, s.reconcileDue, s.settled, s.proj, s.resets
	s.reconcile, s.reconcileDue, s.settled = nil, false, nil
	if proj == nil || !due && len(settled) == 0 {
		s.mu.Unlock()
		return
	}
	s.settling++
	s.mu.Unlock()

	var add, done []int64
	if due {
		add = proj.ReconcileIngest(committed)
	}
	for _, req := range settled {
		seqs := make([]int64, len(req.Items))
		for i, input := range req.Items {
			seqs[i] = input.Item.Seq
		}
		items, _, cursor := proj.IngestItems(seqs, nil)
		if cursor.Gen != req.Gen {
			continue
		}
		for _, item := range items {
			i, ok := slices.BinarySearch(seqs, item.Item.Seq)
			if ok && req.Items[i].Item.ID == item.Item.ID && req.Items[i].Item.Ver == item.Item.Ver {
				done = append(done, item.Item.Seq)
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.settling--
	if s.resets == resets {
		for _, seq := range add {
			s.pending[seq] = struct{}{}
		}
		for _, seq := range done {
			if _, again := s.touched[seq]; !again {
				delete(s.pending, seq)
			}
		}
		if len(settled) > 0 && len(s.pending) == 0 {
			s.first = time.Time{}
		}
	}
	if s.settling == 0 {
		s.touched = nil
	}
}

func (s *convStream) uploadBody(body convproj.ConvBody) {
	s.mu.Lock()
	if s.mode == convStreamLegacy || s.mode == convStreamClosed {
		s.mu.Unlock()
		return
	}
	if s.mode == convStreamOpening && s.initial && !s.link.convStoreAck.Load() {
		// C1: nothing stores the body yet, so the item keeps its preview
		// without the reference; the resync produces the body again.
		proj := s.proj
		s.mu.Unlock()
		if proj != nil {
			proj.RejectBody(body.Ref.ID)
		}
		return
	}
	if result, exists := s.bodyDone[body.Ref.ID]; exists {
		s.mu.Unlock()
		if result != "ok" && s.proj != nil {
			s.proj.RejectBody(body.Ref.ID)
		}
		return
	}
	if s.bodyQueue[body.Ref.ID].Ref.ID != "" {
		s.mu.Unlock()
		return
	}
	if s.bodyBytes+body.Ref.Bytes > 64<<20 {
		s.bodyDone[body.Ref.ID] = "blob_quota"
		s.noteReject("blob_quota", true)
		s.mu.Unlock()
		s.logReject("blob_quota")
		if s.proj != nil {
			s.proj.RejectBody(body.Ref.ID)
		}
		return
	}
	s.bodyBytes += body.Ref.Bytes
	s.bodyQueue[body.Ref.ID] = body
	s.publishDiagLocked()
	s.mu.Unlock()
	s.signal()
}

func (s *convStream) prepareBodyRefs(it *wire.ConvItem) bool {
	if it.Result != nil && it.Result.Ref != nil {
		result := s.bodyDone[it.Result.Ref.ID]
		if result == "" {
			return false
		}
		if result != "ok" {
			value := *it.Result
			value.Ref = nil
			it.Result = &value
		}
	}
	if it.Shell != nil && it.Shell.Ref != nil {
		result := s.bodyDone[it.Shell.Ref.ID]
		if result == "" {
			return false
		}
		if result != "ok" {
			value := *it.Shell
			value.Ref = nil
			it.Shell = &value
		}
	}
	cloned := false
	for i, change := range it.Changes {
		if change.Ref == nil {
			continue
		}
		result := s.bodyDone[change.Ref.ID]
		if result == "" {
			return false
		}
		if result != "ok" {
			if !cloned {
				it.Changes = slices.Clone(it.Changes)
				cloned = true
			}
			it.Changes[i].Ref = nil
		}
	}
	return true
}

func (l *RelayLink) uploadConvBlob(session string, body convproj.ConvBody) (string, time.Duration) {
	raw := redact.Bytes(secretEgressText(session, []byte(body.Text), secretExitArchive))
	// The deadline grows with the body: 30 s plus 15 s for every MiB.
	timeout := 30*time.Second + time.Duration(body.Ref.Bytes)*15*time.Second/(1<<20)
	ctx, cancel := context.WithTimeout(l.sup.ctx, timeout)
	defer cancel()
	client := *l.http
	client.Timeout = timeout
	u := l.httpBase + "/v1/conv/blobs/" + body.Ref.ID + "?sessionId=" + url.QueryEscape(session)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(raw))
	if err != nil {
		return "refused", 0
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+l.cfg.Token)
	resp, err := client.Do(req)
	if err != nil {
		return "retry", 0
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return "ok", 0
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		// 429, and 503 with Retry-After, pace the uploads; any other 503 failed.
		retry, err := strconv.Atoi(resp.Header.Get("Retry-After"))
		if resp.StatusCode == http.StatusTooManyRequests || err == nil {
			return "throttled", time.Duration(max(retry, 0)) * time.Second
		}
		return "retry", 0
	default:
		if resp.StatusCode >= http.StatusInternalServerError {
			return "retry", 0
		}
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 4096)).Decode(&failure)
		switch failure.Error {
		case "blob_quota", "blob_too_large", "session_mismatch", "invalid_arguments":
			return failure.Error, 0
		default:
			return "refused", 0
		}
	}
}

func (l *RelayLink) onConvHelloAck(caps []string) {
	enabled := l.cfg.Archive && wire.HasCap(caps, wire.CapConvStoreV1)
	l.convStoreAck.Store(enabled)
	l.convStreams.Range(func(_, value any) bool {
		s := value.(*convStream)
		s.mu.Lock()
		if !enabled && s.endValue != nil && s.mode != convStreamLegacy {
			// An ended session has nothing left to read; it does not wait for
			// the capability to come back.
			s.mode = convStreamClosed
			s.firstSentAt.Store(0)
			s.publishDiagLocked()
		} else if s.mode != convStreamLegacy && s.mode != convStreamClosed {
			s.mode = convStreamOpening
			s.awaitHello = false
			s.resync = nil
			s.resyncDeferred = false
			s.helloResets++
			s.committed = nil
			s.openAt = time.Time{}
			s.publishDiagLocked()
		}
		s.mu.Unlock()
		s.signal()
		return true
	})
	if enabled && l.sup != nil && l.sup.state != nil {
		l.convOrphansOnce.Do(func() { go l.finishOrphanConvs() })
	}
}

// convReplaySem bounds the ended-session replays on this machine. Orphan
// finishing and an ended uploader's reread take slots from the same limit.
func (l *RelayLink) convReplaySem() chan struct{} {
	l.convReplayOnce.Do(func() { l.convReplaySlots = make(chan struct{}, 2) })
	return l.convReplaySlots
}

func (l *RelayLink) finishOrphanConvs() {
	work := make(chan persistedSession)
	var workers sync.WaitGroup
	for range cap(l.convReplaySem()) {
		workers.Go(func() {
			for record := range work {
				l.finishOrphanConv(record)
			}
		})
	}
	defer workers.Wait()
	defer close(work)
	for _, record := range l.sup.state.loadAll() {
		if !record.Ended || record.ResumeKey == "" || !isArchivableFileVendor(record.Vendor) {
			continue
		}
		select {
		case <-l.sup.ctx.Done():
			return
		case work <- record:
		}
	}
	l.finishOrphanACPConvs()
}

func (l *RelayLink) finishOrphanConv(record persistedSession) {
	vendor := wire.VendorOf(record.Vendor)
	path, err := agentRows[vendor].archive.locate(record.Workspace, record.ResumeKey)
	if err != nil || path == "" {
		return
	}
	endedAt := time.Unix(record.EndedAtUnix, 0).UnixMilli()
	if endedAt <= 0 {
		endedAt = time.Now().UnixMilli()
	}
	l.replayEndedConv(record.SessionID, vendor, record.Workspace, path, endedAt, record.CleanExit)
}

// replayEndedConv reads an ended session's native record from the relay
// cursor on an uploader of its own and sends the End.
func (l *RelayLink) replayEndedConv(sessionID, vendor, workspace, path string, endedAt int64, clean bool) {
	slots := l.convReplaySem()
	select {
	case slots <- struct{}{}:
	case <-l.sup.ctx.Done():
		return
	}
	defer func() { <-slots }()
	row := agentRows[vendor]
	paths := []string{path}
	if row.archive.rolloutScan {
		paths = codexRolloutChain(path, workspace, true)
	}
	if len(paths) == 0 {
		return
	}
	s := l.newConvStream(sessionID, vendor, "", "", workspace)
	if s == nil {
		return
	}
	s.req.Existing = true
	// Use the native reader's source/offset handling without starting a carrier.
	opts := convproj.Options{SessionID: sessionID, Vendor: vendor, Cwd: workspace,
		Mask: convMaskBeforeClip, Ledger: newConvFileLedger(sessionID, convLedgerLogger(l.sup))}
	s.options(&opts)
	proj := convproj.New(opts)
	native := &ptySession{sessionID: sessionID, convVendor: vendor, convProj: proj, convStream: s}
	ctx, cancel := context.WithTimeout(l.sup.ctx, 15*time.Minute)
	defer cancel()
	defer func() {
		s.mu.Lock()
		s.mode = convStreamClosed
		s.mu.Unlock()
		s.signal()
		<-s.done
	}()
	proj.Replaying(true)
	tail := nativeTail{path: paths[len(paths)-1]}
	s.open(proj, false, 0)
	tick := time.NewTicker(nativeTick)
	defer tick.Stop()
	wait := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-s.done:
			return false
		case <-tick.C:
			return true
		}
	}
	// A refused reanchor or hide batch reopens the stream after the End: the
	// record is replayed again from the relay's new cursor.
	for {
		for !native.applyConvResync(&tail) {
			if !wait() {
				return
			}
		}
		prefix := tail.offset // 已确认的读起点：缺的父节点只可能在它之前
		// A lost Codex cursor may point to a generation before a rollback.
		// Replay the retained prefix chain before reading the replacement tail.
		if tail.offset == 0 && len(paths) > 1 && !replayCodexChain(native, paths, func() bool { return ctx.Err() != nil }) {
			return
		}
		native.convSource(tail.path)
		limits := row.conv.subtaskTail.limits
		for ctx.Err() == nil {
			chunk, ok, rewound := tail.readChunk(limits)
			if !ok || rewound {
				return
			}
			if len(chunk) == 0 {
				break
			}
			tail.splitLines(chunk, nativeSink{line: native.queueConvLine, drop: native.convDropped})
			native.flushConvLines(true)
		}
		if ctx.Err() != nil {
			return
		}
		resolveConvPrefixParent(native, tail.path, prefix)
		native.convRebuildSettled()
		proj.ProcessExited(endedAt)
		s.end(endedAt, wire.ConvRecordOutcome{}, clean && len(tail.partial) == 0 && !tail.slimming)
		for !s.reopenedAfterEnd() {
			if !wait() {
				return
			}
		}
	}
}
