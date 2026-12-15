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
	"time"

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

	convIngestItems        = 128
	convIngestBytes        = 256 << 10
	convIngestPendingLimit = 20_000
	convBackfillTail       = 256 << 20
)

type convStream struct {
	mu             sync.Mutex
	link           *RelayLink
	proj           *convproj.Projection
	session        string
	mode           string
	req            wire.ConvStreamOpen
	wake           chan struct{}
	first          time.Time
	openAt         time.Time
	initial        bool
	resync         *wire.ConvStreamState
	committed      []wire.ConvSeqID
	pending        map[int64]struct{}
	hides          []wire.ConvSeqRange
	rebuild        *wire.ConvRebuild
	bodyQueue      map[string]convproj.ConvBody
	bodyDone       map[string]bool
	bodyBytes      int64
	inflight       *wire.ConvIngest
	ackThrough     int64
	sentAt         time.Time
	retryAt        time.Time
	retries        int
	gen            int
	nextBatch      int64
	endValue       *wire.ConvIngestEnd
	force          bool
	caughtUp       bool
	reportRejected bool
	parent         string
	hideFromSrc    *wire.ConvSrc
}

func (l *RelayLink) newConvStream(session, vendor, version, title, workspace string) *convStream {
	if !l.cfg.Archive || !l.convStoreAck.Load() {
		return nil
	}
	return &convStream{
		link: l, session: session, mode: convStreamOpening, initial: true, wake: make(chan struct{}, 1),
		req:     wire.ConvStreamOpen{SessionID: session, Vendor: vendor, AgentVersion: version, Title: title, Workspace: workspace},
		pending: make(map[int64]struct{}), bodyQueue: make(map[string]convproj.ConvBody), bodyDone: make(map[string]bool),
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
	if history && nativeSize > convBackfillTail {
		s.req.Incomplete = "head_skipped"
	}
	s.link.convStreams.Store(s.session, s)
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
	if s.mode != convStreamStreaming && s.mode != convStreamClosing {
		s.mu.Unlock()
		return
	}
	if len(p.Final) > 0 && s.first.IsZero() {
		s.first = time.Now()
	}
	for _, seq := range p.Final {
		s.pending[seq] = struct{}{}
	}
	s.hides = append(s.hides, p.Hides...)
	for _, span := range p.Hides {
		for seq := span.From; seq <= span.To; seq++ {
			delete(s.pending, seq)
		}
	}
	if p.MissingParent != "" {
		s.parent = p.MissingParent
	}
	s.force = s.force || p.TurnEnded
	if p.Rebuild != nil {
		s.rebuild = p.Rebuild
	}
	s.mu.Unlock()
	s.signal()
}

func (s *convStream) markCaughtUp() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.mode == convStreamStreaming {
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

func (s *convStream) foundParent(parent string, source *wire.ConvSrc) {
	s.mu.Lock()
	if s.parent == parent {
		s.parent, s.hideFromSrc, s.force = "", source, true
	}
	s.mu.Unlock()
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
	if s.mode != convStreamStreaming && s.mode != convStreamClosing {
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
	defer s.link.convStreams.CompareAndDelete(s.session, s)
	for {
		select {
		case <-s.link.sup.ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
		if !s.flush(time.Now()) {
			return
		}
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
		if s.resync != nil || !s.openAt.IsZero() && now.Sub(s.openAt) < 10*time.Second {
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
		if s.send(wire.TypeConvIngest, req) != 1 {
			s.mu.Lock()
			s.sentAt = time.Time{}
			s.retryAt = now.Add(time.Second)
			s.mu.Unlock()
		}
		return true
	}
	var body convproj.ConvBody
	for _, payload := range s.bodyQueue {
		body = payload
		break
	}
	if body.Ref.ID != "" && !now.Before(s.retryAt) {
		s.mu.Unlock()
		result, wait := s.link.uploadConvBlob(s.session, body)
		s.mu.Lock()
		if result == "retry" {
			s.retryAt = time.Now().Add(max(time.Second, wait))
		} else {
			delete(s.bodyQueue, body.Ref.ID)
			s.bodyDone[body.Ref.ID] = result == "ok"
		}
		s.mu.Unlock()
		if result == "refused" {
			s.proj.RejectBody(body.Ref.ID)
		}
		return true
	}
	if s.parent != "" || len(s.pending) > convIngestPendingLimit || now.Before(s.retryAt) ||
		(!s.force && s.endValue == nil && s.rebuild == nil && len(s.hides) == 0 && len(s.pending) < convIngestItems &&
			(s.first.IsZero() || now.Sub(s.first) < 2*time.Second)) {
		s.mu.Unlock()
		return true
	}
	seqs := make([]int64, 0, len(s.pending))
	for seq := range s.pending {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	batchNum, gen := s.nextBatch+1, s.gen
	hides := slices.Clone(s.hides)
	hideFromSrc := s.hideFromSrc
	rebuild, end, caught := s.rebuild, s.endValue, s.caughtUp
	done := make(map[string]bool, len(s.bodyDone))
	for id, ok := range s.bodyDone {
		done[id] = ok
	}
	s.mu.Unlock()

	count := min(len(seqs), convIngestItems)
	if hideFromSrc != nil || rebuild != nil {
		count = 0
	}
	items, _, _ := s.proj.IngestItems(seqs[:count], nil)
	var ready []wire.ConvIngestItem
	total := 0
	for _, item := range items {
		if !convItemBodiesReady(item.Item, done) {
			break
		}
		raw, err := json.Marshal(item)
		if err != nil || total+len(raw) > convIngestBytes {
			break
		}
		total += len(raw)
		ready = append(ready, item)
	}
	if count != 0 && len(ready) == 0 {
		return true
	}
	n := min(len(ready), count)
	_, through, cursor := s.proj.IngestItems(nil, seqs[n:])
	request := wire.ConvIngest{SessionID: s.session, Batch: batchNum, Gen: gen, Items: ready,
		Hides: hides, HideFromSrc: hideFromSrc, Rebuild: rebuild, Through: through, Cursor: cursor}
	support := s.proj.Snapshot(wire.ConvSnapshotRequest{TurnOnly: true}).Support
	request.Support = &support
	if n == len(seqs) {
		request.End, request.CaughtUp = end, caught
	}
	s.mu.Lock()
	if s.mode != mode || s.inflight != nil {
		s.mu.Unlock()
		return true
	}
	for _, seq := range seqs[:n] {
		delete(s.pending, seq)
	}
	s.hides = s.hides[len(hides):]
	if s.hideFromSrc == hideFromSrc {
		s.hideFromSrc = nil
	}
	if request.Rebuild != nil {
		s.rebuild = nil
	}
	if request.CaughtUp {
		s.caughtUp = false
	}
	s.nextBatch, s.inflight, s.sentAt, s.force = batchNum, &request, now, false
	if request.End != nil {
		s.mode = convStreamClosing
	}
	if len(s.pending) == 0 {
		s.first = time.Time{}
	}
	s.mu.Unlock()
	if s.send(wire.TypeConvIngest, request) != 1 {
		s.mu.Lock()
		s.sentAt = time.Time{}
		s.retryAt = now.Add(time.Second)
		s.mu.Unlock()
	}
	return true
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
	defer s.mu.Unlock()
	if s.mode != convStreamOpening {
		return
	}
	switch state.Code {
	case "retry":
		s.openAt = time.Now().Add(-9 * time.Second)
		return
	case "stream_deleted", "session_unknown":
		s.mode = convStreamClosed
		return
	case "batch_invalid":
		s.mode = convStreamLegacy
		return
	}
	if state.State == "detached" {
		s.mode = convStreamLegacy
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
	if s.initial || state.Gen != s.gen {
		s.resync = &state
		return
	}
	s.ackThrough = state.Through
	s.mode = convStreamStreaming
	s.sentAt, s.retryAt = time.Time{}, time.Time{}
	s.signal()
}

func (s *convStream) onAck(ack wire.ConvIngestAck) {
	s.mu.Lock()
	defer s.mu.Unlock()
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
		s.inflight = nil
		s.sentAt, s.retryAt = time.Time{}, time.Time{}
		s.retries = 0
		if len(ack.Rejected) > 0 && s.link.log != nil && !s.reportRejected {
			s.reportRejected = true
			s.link.log.Warn("对话入库拒绝条目", zap.String("session", s.session), zap.String("code", ack.Rejected[0].Code))
		}
	case "retry":
		s.retries++
		pause := time.Duration(ack.RetryAfterMs) * time.Millisecond
		if pause <= 0 {
			pause = min(30*time.Second, (1<<min(s.retries-1, 5))*time.Second)
		}
		s.sentAt, s.retryAt = time.Time{}, time.Now().Add(pause)
	case "refused":
		switch ack.Code {
		case "session_unknown", "stream_deleted":
			s.mode = convStreamClosed
		default:
			s.mode = convStreamLegacy
		}
	}
	s.signal()
}

func (s *convStream) uploadBody(body convproj.ConvBody) {
	s.mu.Lock()
	if s.mode == convStreamLegacy || s.mode == convStreamClosed {
		s.mu.Unlock()
		return
	}
	if _, exists := s.bodyDone[body.Ref.ID]; exists || s.bodyQueue[body.Ref.ID].Ref.ID != "" {
		s.mu.Unlock()
		return
	}
	if s.bodyBytes+body.Ref.Bytes > 64<<20 {
		s.bodyDone[body.Ref.ID] = false
		s.mu.Unlock()
		s.proj.RejectBody(body.Ref.ID)
		return
	}
	s.bodyBytes += body.Ref.Bytes
	s.bodyQueue[body.Ref.ID] = body
	s.mu.Unlock()
	s.signal()
}

func convItemBodiesReady(it wire.ConvItem, done map[string]bool) bool {
	if it.Result != nil && it.Result.Ref != nil && !done[it.Result.Ref.ID] {
		return false
	}
	if it.Shell != nil && it.Shell.Ref != nil && !done[it.Shell.Ref.ID] {
		return false
	}
	for _, change := range it.Changes {
		if change.Ref != nil && !done[change.Ref.ID] {
			return false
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
		return "refused", 0
	}
}

func (l *RelayLink) onConvHelloAck(caps []string) {
	enabled := l.cfg.Archive && wire.HasCap(caps, wire.CapConvStoreV1)
	l.convStoreAck.Store(enabled)
	l.convStreams.Range(func(_, value any) bool {
		s := value.(*convStream)
		s.mu.Lock()
		if !enabled {
			s.mode = convStreamLegacy
		} else if s.mode != convStreamLegacy && s.mode != convStreamClosed {
			s.mode = convStreamOpening
			s.resync = nil
			s.openAt = time.Time{}
		}
		s.mu.Unlock()
		s.signal()
		return true
	})
}
