package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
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
)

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
	resync         *wire.ConvStreamState
	committed      []wire.ConvSeqID
	pending        map[int64]struct{}
	hides          []wire.ConvSeqRange
	frozen         []wire.ConvIngest
	sealing        bool
	genFrom        int64
	bodyQueue      map[string]convproj.ConvBody
	bodyDone       map[string]string
	bodyRetryAt    time.Time
	incomplete     bool
	bodyBytes      int64
	inflight       *wire.ConvIngest
	ackThrough     int64
	sentAt         time.Time
	firstSentAt    atomic.Int64
	retryAt        time.Time
	retries        int
	gen            int
	nextBatch      int64
	endValue       *wire.ConvIngestEnd
	force          bool
	caughtUp       bool
	reportRejected bool
	parent         string
	parentWarned   bool
	hideFromSrc    *wire.ConvSrc
	health         atomic.Pointer[convUploadHealth]
	bodyRejected   atomic.Int64
	lastReject     atomic.Pointer[convUploadReject]
}

type convUploadHealth struct {
	BlockedOn       string
	NextRetry       time.Time
	BodyQueueBytes  int64
	ProjectionItems int64
}

type convUploadReject struct {
	Code string
	At   time.Time
}

func (s *convStream) noteReject(code string, body bool) {
	s.incomplete = true
	s.lastReject.Store(&convUploadReject{Code: code, At: time.Now()})
	if body {
		s.bodyRejected.Add(1)
	}
}

func (s *convStream) logReject(code string) {
	if s.link != nil && s.link.log != nil {
		s.link.log.Warn("对话上传被拒", zap.String("session", s.session), zap.String("code", code))
	}
}

func (s *convStream) recordHealth() {
	s.mu.Lock()
	defer s.mu.Unlock()
	blocked := ""
	switch {
	case s.mode == convStreamOpening:
		blocked = "open"
	case s.inflight != nil:
		blocked = "ack"
	case s.bodyRetryAt.After(time.Now()):
		blocked = "blob_retry"
	case len(s.bodyQueue) > 0:
		blocked = "blob"
	case s.parent != "":
		blocked = "parent"
	}
	s.health.Store(&convUploadHealth{BlockedOn: blocked, NextRetry: s.retryAt, BodyQueueBytes: s.bodyBytes,
		ProjectionItems: s.proj.IngestItemCount()})
}

type convUploadSignal struct{ link *RelayLink }

func (s convUploadSignal) Name() string { return "conv" }

func (s convUploadSignal) Sample() (int64, bool) {
	if s.link == nil {
		return 0, false
	}
	now := time.Now()
	var age int64
	s.link.convStreams.Range(func(_, value any) bool {
		if first := value.(*convStream).firstSentAt.Load(); first != 0 {
			age = max(age, now.Sub(time.Unix(0, first)).Milliseconds())
		}
		return true
	})
	return age, true
}

func (l *RelayLink) convDiagnostic() map[string]any {
	now := time.Now()
	var streams int
	var age, next, bytes, rejected, items int64
	var last *convUploadReject
	blocked := ""
	l.convStreams.Range(func(_, value any) bool {
		s := value.(*convStream)
		streams++
		rejected += s.bodyRejected.Load()
		if r := s.lastReject.Load(); r != nil && (last == nil || r.At.After(last.At)) {
			last = r
		}
		h := s.health.Load()
		if h == nil {
			return true
		}
		bytes += h.BodyQueueBytes
		items = max(items, h.ProjectionItems)
		if wait := h.NextRetry.Sub(now).Milliseconds(); wait > 0 && (next == 0 || wait < next) {
			next = wait
		}
		if first := s.firstSentAt.Load(); first != 0 {
			if ageMs := now.Sub(time.Unix(0, first)).Milliseconds(); ageMs >= age {
				age, blocked = ageMs, h.BlockedOn
			}
		} else if blocked == "" {
			blocked = h.BlockedOn
		}
		return true
	})
	var rejection any
	if last != nil {
		rejection = map[string]any{"code": last.Code, "atAgoMs": now.Sub(last.At).Milliseconds()}
	}
	return map[string]any{"streams": streams, "inflightAgeMsMax": age, "blockedOn": blocked,
		"nextRetryInMs": next, "bodyQueueBytes": bytes, "bodyRejected": rejected,
		"lastReject": rejection, "projectionItemsMax": items}
}

func (l *RelayLink) newConvStream(session, vendor, version, title, workspace string) *convStream {
	if !l.cfg.Archive || !l.convStoreAck.Load() {
		return nil
	}
	return &convStream{
		link: l, session: session, mode: convStreamOpening, initial: true, wake: make(chan struct{}, 1),
		req:     wire.ConvStreamOpen{SessionID: session, Vendor: vendor, AgentVersion: version, Title: title, Workspace: workspace},
		pending: make(map[int64]struct{}), bodyQueue: make(map[string]convproj.ConvBody), bodyDone: make(map[string]string), genFrom: 1,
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

func (s *convStream) add(p convproj.IngestProgress) {
	s.mu.Lock()
	if s.mode == convStreamLegacy || s.mode == convStreamClosed {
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
	}
	s.hides = append(s.hides, p.Hides...)
	for seq := range s.pending {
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
	}
	s.force = s.force || p.TurnEnded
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
	return state
}

func (s *convStream) restoreResync(state *wire.ConvStreamState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resync == nil && s.mode == convStreamOpening {
		s.resync = state
	}
}

func (s *convStream) finishResync(state wire.ConvStreamState) {
	s.mu.Lock()
	s.gen, s.ackThrough = state.Gen, state.Through
	clear(s.pending)
	s.mode, s.initial = convStreamStreaming, false
	s.first = time.Now()
	s.force = true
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
		s.recordHealth()
	}
}

func (s *convStream) flush(now time.Time) bool {
	s.mu.Lock()
	mode := s.mode
	switch mode {
	case convStreamLegacy, convStreamClosed:
		s.mu.Unlock()
		return false
	case convStreamOpening:
		if !s.link.convStoreAck.Load() || s.resync != nil || !s.openAt.IsZero() && now.Sub(s.openAt) < 10*time.Second {
			s.mu.Unlock()
			return true
		}
		req := s.req
		if len(s.committed) > 0 {
			req.CommittedAfterSeq = s.committed[len(s.committed)-1].Seq
		}
		s.openAt = now
		s.mu.Unlock()
		if s.send(wire.TypeConvStreamOpen, req) != 1 {
			s.mu.Lock()
			s.openAt = time.Time{}
			s.mu.Unlock()
		}
		return true
	}
	if s.inflight != nil {
		if now.Before(s.retryAt) || !s.sentAt.IsZero() && now.Sub(s.sentAt) < 30*time.Second {
			s.mu.Unlock()
			return true
		}
		req := *s.inflight
		s.sentAt = now
		s.mu.Unlock()
		s.sendBatch(req, now)
		return true
	}
	var body convproj.ConvBody
	for _, payload := range s.bodyQueue {
		body = payload
		break
	}
	if body.Ref.ID != "" && !now.Before(s.bodyRetryAt) {
		s.mu.Unlock()
		result, wait := s.link.uploadConvBlob(s.session, body)
		s.mu.Lock()
		switch result {
		case "retry":
			s.bodyRetryAt = time.Now().Add(max(time.Second, wait))
		default:
			delete(s.bodyQueue, body.Ref.ID)
			s.bodyBytes -= body.Ref.Bytes
			s.bodyDone[body.Ref.ID] = result
			s.bodyRetryAt = time.Time{}
			if result != "ok" {
				s.noteReject(result, true)
			}
		}
		s.mu.Unlock()
		if result != "ok" && result != "retry" {
			s.logReject(result)
			s.proj.RejectBody(body.Ref.ID)
		}
		return true
	}
	if s.sealing || s.parent != "" || now.Before(s.retryAt) ||
		(len(s.frozen) == 0 && !s.force && s.endValue == nil && len(s.hides) == 0 && s.hideFromSrc == nil &&
			len(s.pending) < convIngestItems && (s.first.IsZero() || now.Sub(s.first) < 2*time.Second)) {
		s.mu.Unlock()
		return true
	}

	batch := s.nextBatch + 1
	if len(s.frozen) > 0 {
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
	seqs := s.pendingSeqs()
	hides := slices.Clone(s.hides)
	hideFromSrc := s.hideFromSrc
	end, caught := s.endValue, s.caughtUp
	items, positions := s.proj.IngestBatch(seqs, convIngestItems)
	if len(items) == 0 && len(seqs) > 0 {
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

	req := wire.ConvIngest{SessionID: s.session, Batch: batch, Gen: positions[0].Cursor.Gen, Hides: hides, HideFromSrc: hideFromSrc}
	support := s.proj.Snapshot(wire.ConvSnapshotRequest{TurnOnly: true}).Support
	req.Support = &support
	oversize := fitConvBatch(&req, items, positions, len(seqs), end, caught)
	s.mu.Lock()
	if s.mode != mode || s.sealing || len(s.frozen) > 0 {
		s.mu.Unlock()
		return true
	}
	if oversize {
		s.noteReject("item_too_large", false)
	}
	if s.incomplete && req.End != nil {
		end := *req.End
		end.Complete = false
		req.End = &end
	}
	s.hides = s.hides[len(hides):]
	if s.hideFromSrc == hideFromSrc {
		s.hideFromSrc = nil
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

func (s *convStream) pendingSeqs() []int64 {
	seqs := make([]int64, 0, len(s.pending))
	for seq := range s.pending {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	return seqs
}

func (s *convStream) startBatch(req wire.ConvIngest, now time.Time) {
	s.nextBatch, s.inflight, s.sentAt = req.Batch, &req, now
	if req.End != nil {
		s.mode = convStreamClosing
	}
}

// fitConvBatch sizes the encoded frame, including its envelope and metadata.
// A single item can exceed the batching target, but must fit the relay limit.
func fitConvBatch(req *wire.ConvIngest, items []wire.ConvIngestItem, positions []convproj.IngestPosition, pending int, end *wire.ConvIngestEnd, caught bool) bool {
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
		items[0] = convPreviewItem(items[0])
		setSize(1)
		return true
	}
	return false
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

func convPreviewItem(input wire.ConvIngestItem) wire.ConvIngestItem {
	it := input.Item
	text := it.Text
	if text == "" {
		text = it.Detail
	}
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
			s.firstSentAt.CompareAndSwap(0, now.UnixNano())
		} else {
			s.sentAt = time.Time{}
			s.retryAt = now.Add(time.Second)
		}
	}
}

func (s *convStream) sealGeneration() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.proj == nil || s.mode == convStreamClosed || s.mode == convStreamLegacy {
		s.mu.Unlock()
		return
	}
	s.sealing = true
	seqs := s.pendingSeqs()
	clear(s.pending)
	from := max(int64(1), s.genFrom)
	nextBatch := s.nextBatch
	hides, source := s.hides, s.hideFromSrc
	s.hides, s.hideFromSrc = nil, nil
	s.mu.Unlock()

	items, positions := s.proj.IngestBatch(seqs, len(seqs))
	last := positions[len(positions)-1]
	gen := last.Cursor.Gen
	var frozen []wire.ConvIngest
	oversize := false
	for offset := 0; offset < len(items); {
		count := min(len(items)-offset, convIngestItems)
		req := wire.ConvIngest{SessionID: s.session, Gen: gen, Batch: nextBatch + int64(len(frozen)) + 1}
		oversize = fitConvBatch(&req, items[offset:offset+count], positions[offset:offset+count+1], -1, nil, false) || oversize
		frozen = append(frozen, req)
		offset += len(req.Items)
	}
	if len(hides) > 0 || source != nil {
		frozen = append(frozen, wire.ConvIngest{SessionID: s.session, Gen: gen, Hides: hides,
			HideFromSrc: source, Through: last.Through, Cursor: last.Cursor})
	}
	cursor := wire.ConvCursor{Gen: gen + 1}
	hide := wire.ConvHideRange{Gen: gen}
	if maxSeq := s.proj.Snapshot(wire.ConvSnapshotRequest{TurnOnly: true}).LastSeq; maxSeq >= from {
		hide.FromSeq, hide.ToSeq = from, maxSeq
	}
	frozen = append(frozen, wire.ConvIngest{SessionID: s.session, Gen: gen, Rebuild: &wire.ConvRebuild{NewGen: cursor.Gen},
		Hide: &hide, Through: last.Through, Cursor: cursor})

	s.mu.Lock()
	if oversize {
		s.noteReject("item_too_large", false)
	}
	s.genFrom = max(from, hide.ToSeq+1)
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
		s.mu.Unlock()
		if warn != "" {
			s.logReject(warn)
		}
	}()
	if s.mode != convStreamOpening {
		return
	}
	if state.State == "detached" {
		s.mode = convStreamLegacy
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
	if s.initial && (s.req.Existing || state.Cursor != nil || state.State == "backfilling" && s.endValue == nil) {
		s.resync = &state
		return
	}
	if s.proj != nil {
		for _, seq := range s.proj.ReconcileIngest(state.Committed) {
			s.pending[seq] = struct{}{}
		}
	}
	s.gen, s.ackThrough = state.Gen, state.Through
	s.mode, s.initial = convStreamStreaming, false
	s.force = true
	s.sentAt, s.retryAt = time.Time{}, time.Time{}
	s.signal()
}

func (s *convStream) onAck(ack wire.ConvIngestAck) {
	s.mu.Lock()
	warn := ""
	defer func() {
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
		if s.inflight.Rebuild != nil {
			s.gen = s.inflight.Rebuild.NewGen
		}
		if s.inflight.End != nil {
			s.mode = convStreamClosed
		}
		if len(ack.Rejected) > 0 && !s.reportRejected {
			s.reportRejected = true
			warn = ack.Rejected[0].Code
			s.noteReject(warn, false)
		}
		s.discardBatch()
	case "retry":
		s.retries++
		pause := time.Duration(ack.RetryAfterMs) * time.Millisecond
		if pause <= 0 {
			pause = min(30*time.Second, (1<<min(s.retries-1, 5))*time.Second)
		}
		s.sentAt, s.retryAt = time.Time{}, time.Now().Add(pause)
	case "refused":
		if s.inflight.End != nil {
			s.endValue = nil
			s.mode = convStreamStreaming
		}
		switch ack.Code {
		case "session_unknown", "stream_deleted":
			s.mode = convStreamClosed
		}
		if ack.Code != "stream_deleted" {
			s.noteReject(ack.Code, false)
			warn = ack.Code
		}
		s.discardBatch()
	}
	s.signal()
}

func (s *convStream) discardBatch() {
	req := s.inflight
	if len(req.Items) != 0 && s.proj != nil {
		seqs := make([]int64, len(req.Items))
		for i, input := range req.Items {
			seqs[i] = input.Item.Seq
		}
		items, _, cursor := s.proj.IngestItems(seqs, nil)
		if cursor.Gen == req.Gen {
			for _, item := range items {
				i, ok := slices.BinarySearch(seqs, item.Item.Seq)
				if ok && req.Items[i].Item.ID == item.Item.ID && req.Items[i].Item.Ver == item.Item.Ver {
					delete(s.pending, item.Item.Seq)
				}
			}
		}
	}
	if len(s.pending) == 0 {
		s.first = time.Time{}
	}
	s.inflight = nil
	s.firstSentAt.Store(0)
	s.sentAt, s.retryAt = time.Time{}, time.Time{}
	s.retries = 0
}

func (s *convStream) uploadBody(body convproj.ConvBody) {
	s.mu.Lock()
	if s.mode == convStreamLegacy || s.mode == convStreamClosed {
		s.mu.Unlock()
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
	ctx, cancel := context.WithTimeout(l.sup.ctx, 30*time.Second)
	defer cancel()
	u := l.httpBase + "/v1/conv/blobs/" + body.Ref.ID + "?sessionId=" + url.QueryEscape(session)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(raw))
	if err != nil {
		return "refused", 0
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+l.cfg.Token)
	resp, err := l.http.Do(req)
	if err != nil {
		return "retry", 0
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return "ok", 0
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		retry, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return "retry", time.Duration(retry) * time.Second
	default:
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
		if s.mode != convStreamLegacy && s.mode != convStreamClosed {
			s.mode = convStreamOpening
			s.resync = nil
			s.committed = nil
			s.openAt = time.Time{}
		}
		s.mu.Unlock()
		s.signal()
		return true
	})
	if enabled && l.sup != nil && l.sup.state != nil {
		l.convOrphansOnce.Do(func() { go l.finishOrphanConvs() })
	}
}

func (l *RelayLink) finishOrphanConvs() {
	work := make(chan persistedSession)
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() {
			for record := range work {
				l.finishOrphanConv(record)
			}
		})
	}
	defer workers.Wait()
	defer close(work)
	for _, record := range l.sup.state.loadAll() {
		if !record.Ended || record.ResumeKey == "" {
			continue
		}
		switch wire.VendorOf(record.Vendor) {
		case convproj.VendorClaude, convproj.VendorCodex:
			select {
			case <-l.sup.ctx.Done():
				return
			case work <- record:
			}
		}
	}
}

func (l *RelayLink) finishOrphanConv(record persistedSession) {
	vendor := wire.VendorOf(record.Vendor)
	var paths []string
	switch vendor {
	case convproj.VendorClaude:
		if path, err := locateClaudeTranscript(record.Workspace, record.ResumeKey); err == nil {
			paths = []string{path}
		}
	case convproj.VendorCodex:
		if path := codexRolloutPathForNativeID(record.ResumeKey, record.Workspace); path != "" {
			paths = codexRolloutChain(path, record.Workspace, true)
		}
	}
	if len(paths) == 0 {
		return
	}
	s := l.newConvStream(record.SessionID, vendor, "", "", record.Workspace)
	if s == nil {
		return
	}
	s.req.Existing = true
	// Use the native reader's source/offset handling without starting a carrier.
	opts := convproj.Options{SessionID: record.SessionID, Vendor: vendor, Cwd: record.Workspace,
		Mask: convMaskBeforeClip, Ledger: newConvFileLedger(record.SessionID, convLedgerLogger(l.sup))}
	s.options(&opts)
	proj := convproj.New(opts)
	native := &ptySession{sessionID: record.SessionID, convVendor: vendor, convProj: proj, convStream: s}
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
	for !native.applyConvResync(&tail) {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-tick.C:
		}
	}
	// A lost Codex cursor may point to a generation before a rollback.
	// Replay the retained prefix chain before reading the replacement tail.
	if tail.offset == 0 && len(paths) > 1 {
		chain := &codexPanelTailer{sess: native, state: newCodexPanelState()}
		for i, path := range paths[:len(paths)-1] {
			if ctx.Err() != nil {
				return
			}
			meta, ok := readCodexRolloutMeta(paths[i+1])
			if !ok {
				return
			}
			native.convSource(path)
			chain.replayPrefix(path, meta.BaseEndOrdinal)
		}
	}
	native.convSource(tail.path)
	limits := claudeTailLimits
	if vendor == convproj.VendorCodex {
		limits = codexTailLimits
	}
	for ctx.Err() == nil {
		chunk, ok, rewound := tail.readChunk(limits)
		if !ok || rewound {
			return
		}
		if len(chunk) == 0 {
			break
		}
		tail.splitLines(chunk, convproj.MaxLineBytes, native.queueConvLine, native.convOversize)
		native.flushConvLines(true)
	}
	if ctx.Err() != nil {
		return
	}
	if parent := s.missingParent(); parent != "" {
		s.resolveParent(parent, nil, false)
	}
	endedAt := time.Unix(record.EndedAtUnix, 0).UnixMilli()
	if endedAt <= 0 {
		endedAt = time.Now().UnixMilli()
	}
	proj.ProcessExited(endedAt)
	s.end(endedAt, wire.ConvRecordOutcome{}, record.CleanExit && len(tail.partial) == 0)
	select {
	case <-ctx.Done():
	case <-s.done:
	}
}
