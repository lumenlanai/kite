package daemon

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// convReplayPassLimit only guards against a replay that hangs. A pass over the
// large fixture takes about 1 s, but about 9 s under -race on an idle runner and
// more beside other packages, so the guard sits at ten times the idle figure.
const convReplayPassLimit = 90 * time.Second

func TestConvStreamClaudeResumeFromCursor(t *testing.T) {
	fixture := loadReopenLarge(t)
	var positions []convproj.Line
	var size int64
	for _, record := range fixture {
		end := size + int64(len(record.raw)) + 1
		positions = append(positions, convproj.Line{Data: record.raw, Off: size, End: end})
		size = end
	}
	if len(positions) < 2 {
		t.Fatal("fixture did not have a replayable prefix")
	}
	var initialSeqs []int64
	var initial *convproj.Projection
	var notified, leaked int
	initial = convproj.New(convproj.Options{SessionID: "stream-test", Vendor: convproj.VendorClaude,
		Ingest: func(p convproj.IngestProgress) {
			// Until the uploader has taken these sequences, no batch may cover them.
			if len(p.Final) > 0 {
				notified++
				if _, at := initial.IngestBatch(nil, 0); at[0].Through >= p.Final[0] {
					leaked++
				}
			}
			initialSeqs = append(initialSeqs, p.Final...)
		}})
	initial.FeedBatchNoDefer(positions, time.Now().UnixMilli())
	initial.ProcessExited(time.Now().UnixMilli())
	items, through, _ := initial.IngestItems(initialSeqs, nil)
	if len(items) == 0 || through == 0 || notified == 0 || leaked != 0 {
		t.Fatalf("fixture produced no final items, or a batch passed notified items: notified=%d leaked=%d", notified, leaked)
	}
	var committed []wire.ConvSeqID
	for _, input := range items {
		item := input.Item
		committed = append(committed, wire.ConvSeqID{Seq: item.Seq, IDHash: fmt.Sprintf("%x", sha256.Sum256([]byte(item.ID))), Ver: item.Ver})
	}
	var replayed []int64
	resumed := convproj.New(convproj.Options{SessionID: "stream-test", Vendor: convproj.VendorClaude,
		Ingest: func(p convproj.IngestProgress) { replayed = append(replayed, p.Final...) }})
	file := "reopen-large.jsonl"
	cursor := wire.ConvCursor{Files: []string{file}, ReadOff: positions[1].Off}
	stream := &convStream{mode: convStreamOpening, wake: make(chan struct{}, 1),
		resync: &wire.ConvStreamState{Cursor: &cursor, MaxSeq: through, Through: through, Committed: committed}}
	sess := &ptySession{convProj: resumed, convStream: stream}
	tail := nativeTail{path: file, offset: size - 4<<10, align: true}
	if !sess.applyConvResync(&tail) || tail.offset != cursor.ReadOff || tail.align {
		t.Fatalf("resumed tail: %+v, want byte %d", tail, cursor.ReadOff)
	}
	// A cursor pinned at the beginning can replay committed items, but it
	// preserves their sequence and does not enqueue them a second time.
	resumed.Seed(through, wire.ConvCursor{Files: []string{file}}, committed)
	resumed.FeedBatchNoDefer(positions, time.Now().UnixMilli())
	resumed.ProcessExited(time.Now().UnixMilli())
	if len(replayed) != 0 {
		t.Fatalf("replayed confirmed sequences: %v", replayed)
	}
	// An ended session whose reader has exited still finishes a resync: a fresh
	// uploader replays the record from the relay cursor and sends the End.
	dir := t.TempDir()
	var raw bytes.Buffer
	for _, line := range positions {
		raw.Write(line.Data)
		raw.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, file), raw.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// C1: the native projection starts before the relay confirms storage.
	waiting := &RelayLink{send: make(chan linkItem, 8), cfg: &Config{Archive: true}, sup: &ProcSupervisor{ctx: ctx}}
	deferred := waiting.newConvStream("stream-deferred", convproj.VendorClaude, "", "", dir)
	if deferred == nil {
		t.Fatal("C1: no uploader before hello.ack")
	}
	opts := convproj.Options{SessionID: deferred.session, Vendor: convproj.VendorClaude}
	deferred.options(&opts)
	deferredProj := convproj.New(opts)
	deferred.open(deferredProj, false, 0)
	deferredProj.FeedBatchNoDefer(positions[:len(positions)/2], time.Now().UnixMilli())
	deferred.mu.Lock()
	pending, bodies, history := len(deferred.pending), len(deferred.bodyQueue), deferred.req.HasHistory
	deferred.mu.Unlock()
	if pending != 0 || bodies != 0 || deferred.diag.Load().blockedOn != "capability" || deferred.firstSentAt.Load() != 0 {
		t.Fatalf("C1: before hello.ack pending=%d bodies=%d diag=%+v", pending, bodies, deferred.diag.Load())
	}
	if !history {
		t.Error("C1: native records were dropped without marking history")
	}
	refs, previews := 0, 0
	for _, it := range deferredProj.RecordNoFinalize(convproj.RecordOptions{}).Items {
		if it.Result != nil && it.Result.Ref != nil || it.Shell != nil && it.Shell.Ref != nil {
			refs++
		}
		for _, change := range it.Changes {
			if change.Ref != nil {
				refs++
			}
		}
		if it.Result != nil && it.Result.Bytes > 2000 && it.Result.Preview != "" {
			previews++
		}
	}
	if refs != 0 || previews == 0 {
		t.Fatalf("C1: before hello.ack %d body references stayed, %d long outputs kept a preview", refs, previews)
	}
	readOpen := func() wire.ConvStreamOpen {
		t.Helper()
		var req wire.ConvStreamOpen
		select {
		case f := <-waiting.send:
			if f.Type != "conv.stream.open" || f.Decode(&req) != nil || req.SessionID != "stream-deferred" {
				t.Fatalf("unexpected open frame: %s %+v", f.Type, req)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("hello.ack did not open the stream")
		}
		return req
	}
	active := &ptySession{convProj: deferredProj, convStream: deferred}
	active.convRebuild() // The record is replaced before the relay confirms storage.
	waiting.onConvHelloAck([]string{wire.CapConvStoreV1})
	if req := readOpen(); !req.HasHistory {
		t.Fatal("C1: open sent hasHistory=false after dropping native records")
	}
	// C2: a detached reply leaves an active session waiting for the next hello.ack.
	deferred.onState(wire.ConvStreamState{State: "detached"})
	if !deferred.flush(time.Now().Add(time.Minute)) || deferred.diag.Load().blockedOn != "reconnect" || len(waiting.send) != 0 {
		t.Fatalf("C2: detached uploader did not wait for reconnect: diag=%+v queued=%d", deferred.diag.Load(), len(waiting.send))
	}
	waiting.onConvHelloAck([]string{wire.CapConvStoreV1})
	readOpen()
	existing := waiting.newConvStream("stream-existing", convproj.VendorClaude, "", "", dir)
	existing.req.Existing = true
	existing.onState(wire.ConvStreamState{State: "detached"})
	if existing.mode != "legacy" || existing.flush(time.Now()) {
		t.Fatal("C2: detached Existing uploader did not exit through legacy")
	}
	deferred.onState(wire.ConvStreamState{State: "backfilling"})
	if resync := deferred.takeResync(); resync == nil {
		t.Fatal("C1: backfilling reply did not request resync")
	} else {
		deferred.restoreResync(resync)
	}
	sparse := filepath.Join(t.TempDir(), file)
	if err := os.WriteFile(sparse, raw.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(sparse, (256<<20)+7); err != nil {
		t.Fatal(err)
	}
	replay := nativeTail{path: sparse}
	if !active.applyConvResync(&replay) || replay.offset != 7 || !replay.align || !deferred.incomplete || deferred.req.Incomplete != "head_skipped" {
		t.Fatalf("C1: resync that skipped the prefix did not mark the record incomplete: %+v, incomplete=%t reason=%q", replay, deferred.incomplete, deferred.req.Incomplete)
	}
	// C2: the uploader has streamed; a batch is in flight when the relay detaches it.
	for deadline := time.Now().Add(5 * time.Second); deferred.firstSentAt.Load() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("C2: uploader replaced before hello.ack sent no batch after the Seed")
		}
	}
	nextFrame := func(typ wire.Type) linkItem {
		for deadline := time.After(5 * time.Second); ; {
			select {
			case f := <-waiting.send:
				if f.Type == typ {
					return f
				}
			case <-deadline:
				t.Fatalf("no %s frame", typ)
			}
		}
	}
	// C2: after a connection without the capability the relay answers
	// backfilling with no detached reply; a hello.ack before the resync is
	// taken clears it, and the next backfilling requests it again.
	storeCap := []string{wire.CapConvStoreV1}
	backfill := wire.ConvStreamState{State: "backfilling", Cursor: &wire.ConvCursor{Files: []string{file}, ReadOff: positions[1].Off}}
	waiting.onConvHelloAck(nil)
	for _, after := range []string{"a connection without the capability", "a hello.ack that cleared the resync"} {
		waiting.onConvHelloAck(storeCap)
		nextFrame(wire.TypeConvStreamOpen)
		deferred.onState(backfill)
		resync := deferred.takeResync()
		if resync == nil {
			t.Fatalf("C2: backfilling after %s did not request resync", after)
		}
		deferred.restoreResync(resync)
	}
	if revived := (nativeTail{path: filepath.Join(dir, file)}); !active.applyConvResync(&revived) {
		t.Fatal("C2: streamed uploader did not resync")
	}
	var staleBatch wire.ConvIngest
	if f := nextFrame(wire.TypeConvIngest); f.Decode(&staleBatch) != nil {
		t.Fatal("C2: invalid batch before detached")
	}
	waiting.onConvHelloAck(storeCap)
	nextFrame(wire.TypeConvStreamOpen)
	deferred.onState(wire.ConvStreamState{State: "detached"})
	if deferred.firstSentAt.Load() != 0 || deferred.diag.Load().blockedOn != "reconnect" {
		t.Fatalf("C2: waiting for reconnect kept the upload timer: firstSentAt=%d diag=%+v", deferred.firstSentAt.Load(), deferred.diag.Load())
	}
	waiting.onConvHelloAck(storeCap)
	nextFrame(wire.TypeConvStreamOpen)
	deferred.onState(backfill)
	revive := deferred.takeResync()
	if revive == nil {
		t.Fatal("C2: revived backfilling reply did not request resync")
	}
	deferred.restoreResync(revive)
	if revived := (nativeTail{path: filepath.Join(dir, file)}); !active.applyConvResync(&revived) {
		t.Fatal("C2: revived uploader did not resync")
	}
	deferred.markCaughtUp() // the tailer reaches the end of the record after the resync
	caught, firstBatch := 0, int64(0)
	for idle := time.After(5 * time.Second); idle != nil; {
		select {
		case f := <-waiting.send:
			var req wire.ConvIngest
			if f.Type == wire.TypeConvIngest && f.Decode(&req) == nil {
				if firstBatch == 0 {
					firstBatch = req.Batch
				}
				if req.CaughtUp {
					caught, idle = caught+1, time.After(time.Second)
				}
				deferred.onAck(wire.ConvIngestAck{Batch: req.Batch, Result: "ok", Through: req.Through})
			}
		case <-idle:
			idle = nil
		}
	}
	if caught != 1 || firstBatch == staleBatch.Batch {
		t.Fatalf("C2: revived uploader sent %d CaughtUp batches, first batch %d, stale batch %d", caught, firstBatch, staleBatch.Batch)
	}
	deferred.end(100, wire.ConvRecordOutcome{}, true)
	var last wire.ConvIngest
	if f := nextFrame(wire.TypeConvIngest); f.Decode(&last) != nil || last.End == nil || last.End.Complete || last.End.Incomplete != "head_skipped" {
		t.Fatalf("C1: End after the skipped prefix: %+v", last.End)
	}
	ended := &RelayLink{send: make(chan linkItem, 64), cfg: &Config{Archive: true}, sup: &ProcSupervisor{ctx: ctx}}
	ended.convStoreAck.Store(true)
	stored := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer stored.Close()
	ended.cfg.Token, ended.http, ended.httpBase = "fixture", stored.Client(), stored.URL
	old := ended.newConvStream("stream-test", convproj.VendorClaude, "", "", dir)
	old.reread = func(end wire.ConvIngestEnd) {
		ended.replayEndedConv(old.session, convproj.VendorClaude, dir, filepath.Join(dir, file), end.EndedAt, end.Complete)
	}
	state := wire.ConvStreamState{State: "live", Cursor: &cursor, MaxSeq: through, Through: through, Committed: committed}
	old.end(100, wire.ConvRecordOutcome{}, true)
	old.resync = &state
	// Two other ended sessions already replay on this machine: the reread waits for a slot.
	busy := ended.convReplaySem()
	busy <- struct{}{}
	busy <- struct{}{}
	if old.flush(time.Now()) {
		t.Fatal("ended uploader kept waiting for its exited reader")
	}
	select {
	case f := <-ended.send:
		t.Fatalf("reread started past the machine's replay limit: %s", f.Type)
	case <-time.After(300 * time.Millisecond):
	}
	<-busy
	// refuse rejects the first reanchor batch: the replay reopens and sends it again.
	finish := func(link *RelayLink, complete bool, state wire.ConvStreamState, refuse bool) {
		t.Helper()
		opens, refused, reanchored := 0, 0, 0
		for deadline := time.After(convReplayPassLimit); ; {
			select {
			case f := <-link.send:
				value, _ := link.convStreams.Load("stream-test")
				uploader := value.(*convStream)
				var batch wire.ConvIngest
				switch {
				case f.Type == "conv.stream.open":
					var req wire.ConvStreamOpen
					if opens != refused || f.Decode(&req) != nil || !req.Existing {
						t.Fatalf("unexpected orphan open: %+v", req)
					}
					opens++
					deadline = time.After(convReplayPassLimit) // each replay pass has the same time
					uploader.onState(state)
				case f.Type == "conv.ingest" && f.Decode(&batch) == nil:
					if refuse && refused == 0 && len(batch.Reanchor) > 0 {
						refused++
						uploader.onAck(wire.ConvIngestAck{Batch: batch.Batch, Result: "refused", Code: "batch_invalid"})
						continue
					}
					reanchored += len(batch.Reanchor)
					uploader.onAck(wire.ConvIngestAck{Batch: batch.Batch, Result: "ok", Through: batch.Through})
					if batch.End != nil {
						if opens != 1+refused || complete && !batch.End.Complete || refuse && (refused != 1 || reanchored == 0) {
							t.Fatalf("orphan opens=%d End=%+v", opens, batch.End)
						}
						return
					}
				}
			case <-deadline:
				t.Fatalf("replayed uploader did not send the End: opens=%d refused=%d", opens, refused)
			}
		}
	}
	finish(ended, false, state, false)
	// The relay cursor names a replaced file: the replay rebuilds and reanchors every committed item.
	rebuilt := &RelayLink{send: make(chan linkItem, 64), cfg: ended.cfg, sup: &ProcSupervisor{ctx: ctx}, http: ended.http, httpBase: ended.httpBase}
	rebuilt.convStoreAck.Store(true)
	go rebuilt.replayEndedConv("stream-test", convproj.VendorClaude, dir, filepath.Join(dir, file), 100, true)
	finish(rebuilt, false, wire.ConvStreamState{State: "live", Cursor: &wire.ConvCursor{Files: []string{"replaced.jsonl"}}, MaxSeq: through, Through: through, Committed: committed}, true)
	claudeDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	project := filepath.Join(claudeDir, "projects", encodeClaudeCwd(dir))
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, file), raw.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	orphan := &RelayLink{send: make(chan linkItem, 64), cfg: ended.cfg, sup: &ProcSupervisor{ctx: ctx,
		state: &sessionStateStore{path: filepath.Join(dir, "tui-sessions.json")}}, http: ended.http, httpBase: ended.httpBase}
	if err := orphan.sup.state.upsertChecked(persistedSession{SessionID: "stream-test", Vendor: "claude-code", Workspace: dir,
		ResumeKey: "reopen-large", Ended: true, EndedAtUnix: 1, CleanExit: true}); err != nil {
		t.Fatal(err)
	}
	orphan.onConvHelloAck([]string{"conv.store.v1"})
	finish(orphan, true, state, false)
	link := &RelayLink{cfg: &Config{Archive: true}}
	link.convStoreAck.Store(true)
	// A relay that cannot decode the open refuses the stream: it ends there and uploads nothing.
	refused := &convStream{link: link, session: "stream-refused", mode: convStreamOpening, wake: make(chan struct{}, 1), pending: map[int64]struct{}{}}
	refused.onState(wire.ConvStreamState{SessionID: refused.session, Code: "open_invalid"})
	if last := refused.lastReject.Load(); refused.mode != convStreamClosed || last == nil || last.Code != "open_invalid" || link.convOpenRefused.Load() != 1 || refused.flush(time.Now()) {
		t.Fatalf("open_invalid did not end the stream refused: mode=%q", refused.mode)
	}
	// The capability is dropped first and the process ends after: the End goes
	// to the old record and the uploader exits.
	lost := &RelayLink{cfg: &Config{Archive: true}, sup: &ProcSupervisor{ctx: ctx}}
	lost.convStoreAck.Store(true)
	gone := lost.newConvStream("stream-lost", convproj.VendorClaude, "", "", "")
	gone.open(convproj.New(convproj.Options{SessionID: gone.session, Vendor: convproj.VendorClaude}), false, 0)
	lost.onConvHelloAck(nil)
	if gone.end(100, wire.ConvRecordOutcome{}, true) {
		t.Fatal("End after the capability was dropped stayed with the uploader")
	}
	select {
	case <-gone.done:
	case <-time.After(5 * time.Second):
		t.Fatal("uploader kept running after the capability was dropped")
	}
	for _, archive := range []bool{true, false} {
		candidate := &RelayLink{cfg: &Config{Archive: archive}}
		candidate.onConvHelloAck([]string{"conv.store.v1"})
		if wire.HasCap(candidate.caps(), "conv.store.v1") != archive || candidate.convStoreAck.Load() != archive ||
			(candidate.newConvStream("capability", "claude-code", "", "", "") != nil) != archive {
			t.Fatalf("archive=%t: capability, ack, or uploader differs from configuration", archive)
		}
	}

	stream.link = link
	stream.session = "stream-test"
	stream.mode = convStreamOpening
	stream.pending = make(map[int64]struct{})
	fresh := convproj.New(convproj.Options{SessionID: stream.session, Vendor: convproj.VendorClaude, Ingest: stream.add})
	stream.proj = fresh
	fresh.FeedBatchNoDefer(positions, time.Now().UnixMilli())
	fresh.ProcessExited(time.Now().UnixMilli())
	if !stream.end(100, wire.ConvRecordOutcome{}, true) {
		t.Fatal("end while opening was dropped")
	}
	stream.onState(wire.ConvStreamState{State: "live", Through: through})
	if !stream.flush(time.Now()) || len(stream.pending) == 0 || stream.inflight == nil || len(stream.inflight.Items) == 0 {
		t.Fatal("same generation open did not send pending items")
	}
	first := stream.inflight
	stream.onAck(wire.ConvIngestAck{Batch: first.Batch, Result: "ok", Through: first.Through})
	stream.flush(time.Now())
	for _, input := range first.Items {
		if _, pending := stream.pending[input.Item.Seq]; pending {
			t.Fatalf("ack left confirmed sequence %d pending", input.Item.Seq)
		}
	}
	// An older in-flight version must not remove the projection's newer
	// version, even when both have the same sequence number.
	newer := first.Items[0].Item
	stale := first.Items[0]
	stale.Item.Ver--
	stream.pending[newer.Seq] = struct{}{}
	stream.inflight = &wire.ConvIngest{Batch: first.Batch + 1, Items: []wire.ConvIngestItem{stale}}
	stream.onAck(wire.ConvIngestAck{Batch: stream.inflight.Batch, Result: "ok"})
	stream.flush(time.Now())
	if _, pending := stream.pending[newer.Seq]; !pending {
		t.Fatal("ack removed a newer item at the same sequence")
	}
	stream.mode = convStreamClosing
	stream.inflight = &wire.ConvIngest{Batch: first.Batch + 2, End: &wire.ConvIngestEnd{EndedAt: 100}}
	stream.onAck(wire.ConvIngestAck{Batch: stream.inflight.Batch, Result: "refused", Code: "batch_invalid"})
	if stream.inflight != nil || stream.mode != convStreamStreaming {
		t.Fatal("refusing one batch stopped the stream")
	}
	clear(stream.pending)
	if !stream.flush(time.Now()) || stream.inflight != nil {
		t.Fatal("a refused batch was sent again without waiting")
	}
	if !stream.flush(time.Now().Add(2*time.Second)) || stream.inflight == nil || stream.inflight.End == nil {
		t.Fatal("a refused batch dropped the End instead of sending it again")
	}
	item := wire.ConvIngestItem{Item: wire.ConvItem{ID: "large", Seq: 1, Ver: 1,
		Kind: wire.ConvKindUser, Text: strings.Repeat("x", 300<<10)}}
	req := wire.ConvIngest{SessionID: stream.session, Batch: 1}
	fitConvBatch(stream.session, &req, []wire.ConvIngestItem{item, item}, make([]convproj.IngestPosition, 3), 2, nil, false)
	if len(req.Items) != 1 || len(req.Items[0].Item.Text) != 300<<10 || convIngestFrameSize(req) > 4<<20 {
		t.Fatalf("large single item did not fit independently: items=%d bytes=%d", len(req.Items), convIngestFrameSize(req))
	}

	long := link.newConvStream("large-answer", "claude-code", "", "", "")
	longOpt := convproj.Options{SessionID: long.session, Vendor: convproj.VendorClaude}
	long.options(&longOpt)
	long.proj, long.mode = convproj.New(longOpt), convStreamStreaming
	if !long.proj.OpenWaiting(convproj.WaitingSpec{MenuID: "wide", Kind: "question", Queued: true}) {
		t.Fatal("could not open queued question")
	}
	long.proj.ResolveWaiting("wide", "answered", strings.Repeat("中", 174763))
	long.force = true
	long.flush(time.Now())
	if batch, rejected := long.inflight, long.lastReject.Load(); batch == nil || len(batch.Items) != 1 || batch.Items[0].Item.Seq != 1 ||
		batch.Items[0].Item.Answer != "" || len(batch.Items[0].Item.Text) > 4096 || batch.Items[0].Item.Result != nil || rejected == nil || rejected.Code != "item_too_large" {
		t.Fatalf("oversize answer was not replaced in its sequence: reject=%+v", rejected)
	}
	item.Item.Text = strings.Repeat("中", 1363) + "x" + "ghp_" + strings.Repeat("k", 36) + strings.Repeat("中", 200000)
	fitConvBatch(stream.session, &req, []wire.ConvIngestItem{item}, make([]convproj.IngestPosition, 2), 1, nil, false)
	if preview := req.Items[0].Item.Text; len(preview) > 4096 || strings.Contains(preview, "ghp_") {
		t.Fatalf("oversize summary: bytes=%d retained token prefix=%t", len(preview), strings.Contains(preview, "ghp_"))
	}
	// RB-17：分叉的父记录在已确认的读起点之前，扫描前缀找到它并发 HideFromSrc；前缀读不到也按缺父节点放行。
	forkDir := t.TempDir()
	forked := filepath.Join(forkDir, "forked.jsonl")
	prefix := `{"type":"user","uuid":"a","message":{"role":"user","content":"一"}}` + "\n" +
		`{"type":"assistant","uuid":"b","parentUuid":"a","message":{"role":"assistant","content":[]}}` + "\n"
	if err := os.WriteFile(forked, []byte(prefix), 0o600); err != nil {
		t.Fatal(err)
	}
	fork := convproj.New(convproj.Options{SessionID: "rb17", Vendor: convproj.VendorClaude})
	fork.Seed(0, wire.ConvCursor{Files: []string{"forked.jsonl"}}, nil)
	for _, path := range []string{forked, filepath.Join(forkDir, "missing.jsonl")} {
		parentWait := &convStream{mode: convStreamStreaming, wake: make(chan struct{}, 1), parent: "a"}
		resolveConvPrefixParent(&ptySession{sessionID: "rb17", convProj: fork, convStream: parentWait}, path, int64(len(prefix)))
		if parentWait.missingParent() != "" || (path == forked) != (parentWait.hideFromSrc != nil) {
			t.Fatalf("%s: parent=%q hide=%+v", filepath.Base(path), parentWait.parent, parentWait.hideFromSrc)
		}
	}
	// A body the relay keeps answering 503 is given up after five tries;
	// the item behind it then goes out with its preview.
	var puts atomic.Int32
	blobs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		puts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer blobs.Close()
	link.sup, link.http, link.httpBase = &ProcSupervisor{ctx: context.Background()}, blobs.Client(), blobs.URL
	stream.mode, stream.inflight = convStreamStreaming, nil
	stream.bodyQueue, stream.bodyDone = map[string]convproj.ConvBody{}, map[string]string{}
	ref := wire.ConvBodyRef{ID: "body-503", Bytes: 1}
	stream.uploadBody(convproj.ConvBody{Ref: ref, Text: "x"})
	for range 5 {
		stream.bodyRetryAt = time.Time{}
		stream.flush(time.Now())
	}
	held := wire.ConvItem{ID: "held", Result: &wire.ConvActionResult{Preview: "x", Ref: &ref}}
	if puts.Load() != 5 || stream.bodyDone[ref.ID] != "blob_timeout" || !stream.prepareBodyRefs(&held) || held.Result.Ref != nil {
		t.Fatalf("body after five 503s: puts=%d result=%q ref=%v", puts.Load(), stream.bodyDone[ref.ID], held.Result.Ref)
	}
	// A 429 only paces uploads: it waits for Retry-After and never times the
	// body out. A refused body does not hold back the End queued behind it.
	var throttled atomic.Int32
	var open atomic.Bool
	paced := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/body-bad"):
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"session_mismatch"}`)
		case strings.HasSuffix(r.URL.Path, "/"+fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Repeat("y", 4096))))):
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = io.WriteString(w, `{"error":"blob_quota"}`)
		case open.Load():
			w.WriteHeader(http.StatusOK)
		default:
			throttled.Add(1)
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer paced.Close()
	link.http, link.httpBase = paced.Client(), paced.URL
	idle := &convStream{link: link, session: "stream-paced", mode: convStreamStreaming, wake: make(chan struct{}, 1),
		pending: map[int64]struct{}{}, bodyQueue: map[string]convproj.ConvBody{}, bodyDone: map[string]string{}}
	idle.proj = convproj.New(convproj.Options{SessionID: idle.session, Vendor: convproj.VendorClaude, Ingest: idle.add})
	idle.uploadBody(convproj.ConvBody{Ref: wire.ConvBodyRef{ID: "body-429", Bytes: 1}, Text: "x"})
	for range convBodyAttempts + 1 {
		idle.flush(time.Now())
		if time.Until(idle.bodyRetryAt) < 500*time.Millisecond {
			t.Fatalf("throttled body did not wait for Retry-After: %v", time.Until(idle.bodyRetryAt))
		}
		idle.bodyRetryAt = time.Time{}
	}
	if throttled.Load() != convBodyAttempts+1 || idle.bodyDone["body-429"] != "" {
		t.Fatalf("429 counted as a failure: puts=%d result=%q", throttled.Load(), idle.bodyDone["body-429"])
	}
	open.Store(true)
	idle.uploadBody(convproj.ConvBody{Ref: wire.ConvBodyRef{ID: "body-bad", Bytes: 1}, Text: "x"})
	idle.end(100, wire.ConvRecordOutcome{}, true)
	// The pass began a minute ago; the batch after the uploads is stamped now.
	if !idle.flush(time.Now().Add(-time.Minute)) || time.Until(idle.retryAt) <= 0 || idle.bodyDone["body-429"] != "ok" || idle.bodyDone["body-bad"] != "session_mismatch" ||
		idle.inflight == nil || idle.inflight.End == nil {
		t.Fatalf("a refused body held back the End: done=%v inflight=%+v", idle.bodyDone, idle.inflight)
	}
	tool := link.newConvStream("body-limits", "deepseek-harness", "", "", "")
	toolOptions := convproj.Options{SessionID: tool.session, Vendor: convproj.VendorDSH}
	tool.options(&toolOptions)
	tool.proj, tool.mode = convproj.New(toolOptions), convStreamStreaming
	tool.proj.DSHAction("big", "example", "command", "example", "done", "", 1)
	tool.proj.DSHActionOutcome("big", &wire.ConvActionResult{Preview: strings.Repeat("中", 2796203), Bytes: 8388609}, nil, nil)
	itemResult := tool.proj.Snapshot(wire.ConvSnapshotRequest{}).Items[0].Result
	if itemResult == nil || itemResult.Ref != nil || itemResult.Bytes != 8388609 || itemResult.Preview == "" || len(tool.bodyQueue) != 0 {
		t.Fatalf("oversize body did not retain preview without upload: %+v", itemResult)
	}
	tool.proj.DSHActionOutcome("big", &wire.ConvActionResult{Preview: strings.Repeat("y", 4096), Bytes: 4096}, nil, nil)
	before := tool.proj.Snapshot(wire.ConvSnapshotRequest{}).Items[0].Result
	if before.Ref == nil {
		t.Fatal("body below the limit did not queue an upload")
	}
	tool.flush(time.Now())
	after := tool.proj.Snapshot(wire.ConvSnapshotRequest{}).Items[0].Result
	if tool.bodyDone[before.Ref.ID] != "blob_quota" || after.Ref != nil || after.Preview != before.Preview {
		t.Fatalf("quota refusal did not preserve the preview: %+v", after)
	}
}

func TestConvStreamCodexRollbackAppendsGeneration(t *testing.T) {
	link := &RelayLink{send: make(chan linkItem, 16), cfg: &Config{Archive: true}}
	link.convStoreAck.Store(true)
	stream := link.newConvStream("rollback", convproj.VendorCodex, "", "", "")
	var block chan struct{} // set: the next delta waits there once
	opt := convproj.Options{SessionID: stream.session, Vendor: convproj.VendorCodex, Sink: func(wire.ConvDelta) {
		if b := block; b != nil {
			block = nil
			b <- struct{}{}
			<-b
		}
	}}
	stream.options(&opt)
	proj := convproj.New(opt)
	stream.proj, stream.mode = proj, convStreamStreaming
	session := &ptySession{convProj: proj, convStream: stream, convVendor: convproj.VendorCodex}
	feedFrom := func(proj *convproj.Projection, generation, first, count int, start int64) int64 {
		proj.SetSource(fmt.Sprintf("rollout-%d.jsonl", generation))
		lines := make([]convproj.Line, 0, count)
		if generation == 2 {
			// Late items in this rollout belong to a completed turn.
			ordinal := int64(generation*1000 + first - 1)
			raw := []byte(fmt.Sprintf(`{"ordinal":%d,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn"}}`, ordinal))
			lines = append(lines, convproj.Line{Data: raw, Off: start, End: start + int64(len(raw)) + 1, Ordinal: ordinal})
			start = lines[0].End
		}
		for i := first; i < first+count; i++ {
			ordinal := int64(generation*1000 + i)
			raw := []byte(fmt.Sprintf(`{"timestamp":"2026-11-01T00:00:00Z","ordinal":%d,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn","item":{"type":"UserMessage","id":"g%d-%d","content":[{"type":"text","text":"%s"}]}}}`, ordinal, generation, i, strings.Repeat("回放正文。", 20)))
			end := start + int64(len(raw)) + 1
			lines = append(lines, convproj.Line{Data: raw, Off: start, End: end, Ordinal: ordinal, Anchor: strconv.FormatInt(ordinal, 10)})
			start = end
		}
		proj.FeedBatchNoDefer(lines, time.Now().UnixMilli())
		return start
	}
	feed := func(generation, count int) { feedFrom(proj, generation, 1, count, 0) }
	feed(0, 1)
	stream.force = true
	firstSent := time.Now()
	// Batching began 15 s before the batch was queued; the ACK wait counts from the queueing.
	if !stream.flush(firstSent.Add(-15*time.Second)) || stream.inflight == nil {
		t.Fatal("initial batch did not go in flight")
	}
	first := stream.inflight.Batch
	link.convStreams.Store(stream.session, stream)
	stream.onAck(wire.ConvIngestAck{Batch: first, Result: "retry", RetryAfterMs: 1000})
	if diag := link.collectConvDiag(firstSent); diag.BlockedOn != "batch_retry" || diag.NextRetryInMS < 1000 {
		t.Fatalf("batch retry diagnostics: %+v", diag)
	}
	retryAt := firstSent.Add(61 * time.Second)
	if !stream.flush(retryAt) {
		t.Fatal("stream stopped during retry")
	}
	if diag := link.collectConvDiag(retryAt); diag.Streams != 1 || diag.InflightAgeMSMax > 61000 || diag.InflightAgeMSMax < 60000 ||
		diag.BlockedOn != "batch_ack" || diag.NextRetryInMS != 30000 || diag.ProjectionItemsMax == 0 {
		t.Fatalf("retry lost first send time or diagnostic fields: %+v", diag)
	}
	feed(0, 300)
	session.convRebuild()
	feed(0, 120)
	session.convRebuildSettled()
	feed(1, 2)
	session.convRebuild()
	feed(2, 2)
	session.convRebuildSettled()
	stream.onAck(wire.ConvIngestAck{Batch: first, Result: "ok"})
	if diag := link.collectConvDiag(retryAt); diag.InflightAgeMSMax != 0 {
		t.Fatalf("ack did not clear in-flight age: %+v", diag)
	}
	var received [3]int
	var generation, frozenBatches int
	var removed wire.ConvSeqRange
	var gen2 []wire.ConvSeqID
	checkedHides := false
	for i := 0; i < 12; i++ {
		if !stream.flush(time.Now().Add(3*time.Second)) || stream.inflight == nil {
			break
		}
		req := stream.inflight
		if req.Gen != generation || len(req.Items) > 128 || (len(req.Items) > 1 && convIngestFrameSize(*req) > 256<<10) {
			t.Fatalf("batch %d: generation=%d want=%d items=%d", req.Batch, req.Gen, generation, len(req.Items))
		}
		received[generation] += len(req.Items)
		if generation == 0 && len(req.Items) > 0 {
			frozenBatches++
		}
		for _, input := range req.Items {
			it := input.Item
			if generation == 0 && it.ID == "rollback:g0-121" {
				removed.From = it.Seq
			}
			if generation == 0 && it.ID == "rollback:g0-300" {
				removed.To = it.Seq
			}
			if generation == 1 && strings.HasPrefix(it.ID, "rollback:g0-") {
				t.Fatalf("retained prefix was uploaded again: %s", it.ID)
			}
			if generation == 2 {
				gen2 = append(gen2, wire.ConvSeqID{Seq: it.Seq, Ver: it.Ver, IDHash: fmt.Sprintf("%x", sha256.Sum256([]byte(it.ID)))})
			}
		}
		if generation == 1 && !checkedHides {
			checkedHides = true
			if !slices.Equal(req.Hides, []wire.ConvSeqRange{removed}) {
				t.Fatalf("rollback hid %v, want only %v", req.Hides, removed)
			}
		}
		if req.Rebuild != nil {
			if req.Hide == nil || *req.Hide != (wire.ConvHideRange{Gen: generation}) {
				t.Fatalf("rebuild of generation %d hid an interval: %+v", generation, req.Hide)
			}
			generation++
		}
		stream.onAck(wire.ConvIngestAck{Batch: req.Batch, Result: "ok", Through: req.Through})
	}
	if generation != 2 || frozenBatches < 3 || received[0] < 300 || received[1] != 2 || received[2] != 2 || removed.From == 0 || removed.To < removed.From {
		t.Fatalf("lost or out-of-order frozen entries: batches=%d generation=%d received=%v", frozenBatches, generation, received)
	}
	feedTurn := func(kind string) {
		proj.FeedBatchNoDefer([]convproj.Line{{Data: []byte(fmt.Sprintf(`{"type":"event_msg","payload":{"type":%q,"turn_id":"t-open"}}`, kind))}}, time.Now().UnixMilli())
	}
	feedTurn("task_started")
	snap := session.conversationSnapshot(wire.ConvSnapshotRequest{Tail: true})
	if !snap.Tail || snap.Through == 0 || snap.Through != stream.ackThrough || snap.Turn == nil || snap.Turn.ID != "rollback:turn:t-open" {
		t.Fatalf("tail did not preserve acknowledged through or running turn: %+v", snap)
	}
	for _, it := range snap.Items {
		if it.Seq <= snap.Through {
			t.Fatalf("tail contains acknowledged sequence %d", it.Seq)
		}
	}
	if _, pending := stream.pending[snap.Turn.Seq]; pending {
		t.Fatal("running turn entered the upload queue")
	}
	// 入库流重新回到 opening 时，带编号的 Tail 按原请求号收到 snapshot_busy；回到 streaming 后收到 tail=true 的尾页；
	// 入库能力没协商下来时流会一直停在 opening，不拒绝，照常回快照。
	var sent []wire.Frame
	session.sup = NewProcSupervisor(t.Context(), &Config{}, func(f wire.Frame) { sent = append(sent, f) }, nil, zap.NewNop())
	t.Cleanup(session.sup.CloseAll)
	setMode := func(mode string, negotiated bool) {
		stream.mu.Lock()
		stream.mode = mode
		stream.mu.Unlock()
		link.convStoreAck.Store(negotiated)
	}
	setMode(convStreamOpening, true)
	session.emitConvSnapshot(wire.ConvSnapshotRequest{RequestID: "tail-opening", Tail: true})
	setMode(convStreamOpening, false)
	session.emitConvSnapshot(wire.ConvSnapshotRequest{RequestID: "tail-unnegotiated", Tail: true})
	setMode(convStreamStreaming, true)
	session.emitConvSnapshot(wire.ConvSnapshotRequest{RequestID: "tail-streaming", Tail: true})
	var denied wire.ConvSnapshotDenied
	var plain, tailed wire.ConvSnapshot
	if len(sent) != 3 || sent[0].Type != wire.TypeConvSnapshotDenied || sent[0].Decode(&denied) != nil ||
		denied.RequestID != "tail-opening" || denied.Reason != wire.ConvSnapshotDeniedBusy ||
		sent[1].Type != wire.TypeConvSnapshot || sent[1].Decode(&plain) != nil || plain.RequestID != "tail-unnegotiated" || plain.Tail ||
		sent[2].Type != wire.TypeConvSnapshot || sent[2].Decode(&tailed) != nil || tailed.RequestID != "tail-streaming" || !tailed.Tail {
		t.Fatalf("tail around the opening stream was answered with %d frames, denied %+v, unnegotiated tail=%t, streaming tail=%t", len(sent), denied, plain.Tail, tailed.Tail)
	}
	// 流在 opening 与 streaming 之间来回切（如确认被拒后重建）时，每个带编号的 Tail 只会得到 busy 或 tail=true 的尾页，不会得到网页要丢掉的整窗。
	sent = nil
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for mode := convStreamOpening; ; mode = map[string]string{convStreamOpening: convStreamStreaming, convStreamStreaming: convStreamOpening}[mode] {
			select {
			case <-stop:
				return
			default:
			}
			stream.mu.Lock()
			stream.mode = mode
			stream.mu.Unlock()
		}
	}()
	for range 300 {
		session.emitConvSnapshot(wire.ConvSnapshotRequest{RequestID: "tail-flip", Tail: true})
	}
	close(stop)
	<-stopped
	setMode(convStreamStreaming, true)
	for _, f := range sent {
		var snap wire.ConvSnapshot
		if f.Type != wire.TypeConvSnapshotDenied && (f.Type != wire.TypeConvSnapshot || f.Decode(&snap) != nil || !snap.Tail) {
			t.Fatalf("tail while the stream flipped was answered with %s, tail=%t", f.Type, snap.Tail)
		}
	}
	stream.force = true
	stream.flush(time.Now())
	if batch := stream.inflight; batch != nil {
		for _, input := range batch.Items {
			if input.Item.Seq == snap.Turn.Seq {
				t.Fatal("running turn was uploaded")
			}
		}
		stream.onAck(wire.ConvIngestAck{Batch: batch.Batch, Result: "ok", Through: batch.Through})
	}
	feedTurn("task_complete")
	stream.flush(time.Now().Add(3 * time.Second))
	if batch := stream.inflight; batch == nil || len(batch.Items) != 1 || batch.Items[0].Item.Seq != snap.Turn.Seq {
		t.Fatal("completed turn did not enter the next batch exactly once")
	}
	// A refused rebuild reopens the stream; the next batch uses the relay's generation.
	stream.inflight = &wire.ConvIngest{Batch: stream.nextBatch + 1, Gen: 2, Rebuild: &wire.ConvRebuild{NewGen: 3}}
	stream.onAck(wire.ConvIngestAck{Batch: stream.inflight.Batch, Result: "refused", Code: "batch_invalid"})
	if stream.mode != convStreamOpening {
		t.Fatalf("refused rebuild left mode %q", stream.mode)
	}
	cursor := wire.ConvCursor{Gen: 2, Files: []string{"rollout-2.jsonl"}}
	stream.onState(wire.ConvStreamState{State: "live", Gen: 2, Cursor: &cursor, MaxSeq: proj.Snapshot(wire.ConvSnapshotRequest{TurnOnly: true}).LastSeq})
	if tail := (nativeTail{path: "rollout-2.jsonl"}); !session.applyConvResync(&tail) {
		t.Fatal("refused rebuild did not resync")
	}
	feed(2, 3)
	if !stream.flush(time.Now().Add(3*time.Second)) || stream.inflight == nil || stream.inflight.Gen != 2 || stream.inflight.Rebuild != nil || len(stream.inflight.Items) == 0 {
		t.Fatalf("batch after a refused rebuild: %+v", stream.inflight)
	}
	// Refused again while the relay has no cursor yet: the stream still resyncs.
	stream.inflight = &wire.ConvIngest{Batch: stream.nextBatch + 1, Gen: 2, Rebuild: &wire.ConvRebuild{NewGen: 3}}
	stream.onAck(wire.ConvIngestAck{Batch: stream.inflight.Batch, Result: "refused", Code: "batch_invalid"})
	stream.onState(wire.ConvStreamState{State: "live", Gen: 2, MaxSeq: proj.Snapshot(wire.ConvSnapshotRequest{TurnOnly: true}).LastSeq})
	if tail := (nativeTail{path: "rollout-2.jsonl", offset: 1}); !session.applyConvResync(&tail) || tail.offset != 0 {
		t.Fatal("refused rebuild without a relay cursor did not resync")
	}
	stream.mode, stream.reseed = convStreamOpening, true
	mismatch := wire.ConvCursor{Gen: 2, Files: []string{"rollout-other.jsonl"}}
	last := gen2[1].Seq
	stream.onState(wire.ConvStreamState{State: "live", Gen: 2, Cursor: &mismatch, MaxSeq: last, Committed: gen2})
	if tail := (nativeTail{path: "rollout-2.jsonl", offset: 99}); !session.applyConvResync(&tail) || tail.offset != 0 {
		t.Fatal("mismatched cursor did not restart reading from the beginning")
	}
	feed(2, 1)
	session.convCatchUp(false)
	stream.flush(time.Now().Add(3 * time.Second))
	if batch := stream.inflight; batch == nil || batch.Rebuild == nil || batch.Rebuild.NewGen != 3 || batch.Hide == nil || *batch.Hide != (wire.ConvHideRange{Gen: 2}) {
		t.Fatalf("mismatched cursor did not roll to the next generation: %+v", batch)
	}
	stream.onAck(wire.ConvIngestAck{Batch: stream.inflight.Batch, Result: "ok", Through: stream.inflight.Through})
	stream.flush(time.Now())
	// The retained item is not sent again; it is moved to the new generation at its position in the current file.
	if batch := stream.inflight; batch == nil || batch.Gen != 3 || len(batch.Items) != 0 || !slices.Equal(batch.Hides, []wire.ConvSeqRange{{From: last, To: last}}) ||
		len(batch.Reanchor) != 1 || batch.Reanchor[0].ID != "rollback:g2-1" || batch.Reanchor[0].Seq != gen2[0].Seq || batch.Reanchor[0].Ver != gen2[0].Ver || batch.Reanchor[0].Src.Pos != 2001 {
		t.Fatalf("mismatched cursor did not reuse the retained item and hide only %d: %+v", last, batch)
	}
	const rollout = "rollout-2.jsonl"
	start := wire.ConvCursor{Gen: 3}
	gone := []wire.ConvSeqRange{{From: 131, To: 131}}
	seqID := func(id string, seq, ver int64) wire.ConvSeqID {
		return wire.ConvSeqID{Seq: seq, Ver: ver, IDHash: fmt.Sprintf("%x", sha256.Sum256([]byte(id)))}
	}
	committed := make([]wire.ConvSeqID, 0, 131)
	for i := 1; i <= 130; i++ {
		committed = append(committed, seqID(fmt.Sprintf("rollback:g2-%d", i), int64(i), 1))
	}
	committed = append(committed, seqID("rollback:g1-gone", 131, 1))
	resync := func(s *ptySession, cursor wire.ConvCursor, through int64, ids []wire.ConvSeqID) int64 {
		t.Helper()
		s.convStream.onState(wire.ConvStreamState{SessionID: "rollback", State: "live", Gen: cursor.Gen, Cursor: &cursor, Through: through, MaxSeq: through, Committed: ids})
		tail := nativeTail{path: rollout}
		if !s.applyConvResync(&tail) {
			t.Fatalf("did not seed at relay cursor %+v", cursor)
		}
		return tail.offset
	}
	restart := func(cursor wire.ConvCursor, through int64, ids []wire.ConvSeqID) (*ptySession, int64) {
		l := &RelayLink{send: make(chan linkItem, 4), cfg: &Config{Archive: true}}
		l.onConvHelloAck([]string{"conv.store.v1"})
		st := l.newConvStream("rollback", convproj.VendorCodex, "", "", "")
		o := opt
		st.options(&o)
		st.proj = convproj.New(o)
		l.convStreams.Store(st.session, st)
		s := &ptySession{convProj: st.proj, convStream: st, convVendor: convproj.VendorCodex}
		return s, resync(s, cursor, through, ids)
	}
	nextBatch := func(s *ptySession) wire.ConvIngest {
		t.Helper()
		s.convStream.flush(time.Now().Add(time.Duration(s.convStream.nextBatch+1) * time.Minute))
		if len(s.convStream.link.send) != 1 {
			t.Fatalf("expected one ingestion frame after flush, got %d", len(s.convStream.link.send))
		}
		f := <-s.convStream.link.send
		var req wire.ConvIngest
		if f.Type != wire.TypeConvIngest || f.Decode(&req) != nil {
			t.Fatalf("expected conv.ingest, got %s", f.Type)
		}
		return req
	}
	ack := func(s *ptySession, req wire.ConvIngest) {
		s.convStream.onAck(wire.ConvIngestAck{Batch: req.Batch, Result: "ok", Through: req.Through})
	}
	newGeneration := func(req wire.ConvIngest, gen int) {
		t.Helper()
		if req.Rebuild == nil || req.Rebuild.NewGen != gen || !reflect.DeepEqual(req.Cursor, wire.ConvCursor{Gen: gen}) {
			t.Fatalf("expected rebuild to generation %d: rebuild=%+v cursor=%+v", gen, req.Rebuild, req.Cursor)
		}
	}
	var readEnd int64 // the byte after the last fixture line
	replay := func() (*ptySession, wire.ConvIngest) {
		t.Helper()
		s, _ := restart(mismatch, 131, committed)
		readEnd = feedFrom(s.convProj, 2, 1, 131, 0)
		rebuild := nextBatch(s)
		newGeneration(rebuild, 3)
		ack(s, rebuild)
		req := nextBatch(s)
		if len(req.Items) != 1 || req.Items[0].Item.Seq != 132 || !reflect.DeepEqual(req.Cursor, start) {
			t.Fatalf("replay batch should send only seq 132 at the rebuild start: cursor=%+v items=%d", req.Cursor, len(req.Items))
		}
		return s, req
	}
	var replayed, firstReanchor, released wire.ConvIngest
	var s *ptySession
	for _, ending := range []bool{true, false} {
		s, replayed = replay()
		ack(s, replayed)
		if ending {
			s.convStream.end(time.Now().UnixMilli(), wire.ConvRecordOutcome{}, true)
		}
		s.convCatchUp(false)
		firstReanchor = nextBatch(s)
		if firstReanchor.End != nil || len(firstReanchor.Reanchor) != 128 || !slices.Equal(firstReanchor.Hides, gone) || !reflect.DeepEqual(firstReanchor.Cursor, start) {
			t.Fatalf("first reanchor batch must hold the cursor and End: reanchors=%d hides=%v cursor=%+v end=%+v", len(firstReanchor.Reanchor), firstReanchor.Hides, firstReanchor.Cursor, firstReanchor.End)
		}
		ack(s, firstReanchor)
		released = nextBatch(s)
		if len(released.Reanchor) != 2 || len(released.Hides) != 0 || !slices.Equal(released.Cursor.Files, []string{rollout}) || released.Cursor.ReadOff != readEnd || (released.End != nil) != ending {
			t.Fatalf("last reanchor batch: reanchors=%d hides=%v cursor=%+v end=%+v", len(released.Reanchor), released.Hides, released.Cursor, released.End)
		}
	}
	item := replayed.Items[0].Item
	persisted := append(slices.Clone(committed), seqID(item.ID, item.Seq, item.Ver))
	retained := append(slices.Clone(committed[:130]), persisted[131])
	releasedIDs := []wire.ConvSeqID{persisted[131]}
	for _, r := range append(firstReanchor.Reanchor, released.Reanchor...) {
		releasedIDs = append(releasedIDs, seqID(r.ID, r.Seq, r.Ver))
	}
	checkRecovery := func(s *ptySession) {
		t.Helper()
		feedFrom(s.convProj, 2, 1, 131, 0)
		s.convCatchUp(false)
		rebuild := nextBatch(s)
		newGeneration(rebuild, 4)
		ack(s, rebuild)
		a := nextBatch(s)
		ack(s, a)
		b := nextBatch(s)
		if len(a.Reanchor) != 128 || len(b.Reanchor) != 3 || !slices.Equal(append(a.Hides, b.Hides...), gone) {
			t.Fatalf("recovery changed the reanchors or hidden range: %d + %d, %v + %v", len(a.Reanchor), len(b.Reanchor), a.Hides, b.Hides)
		}
		for i, r := range append(a.Reanchor, b.Reanchor...) {
			if seqID(r.ID, r.Seq, r.Ver) != retained[i] {
				t.Fatalf("recovery changed committed identity at reanchor %d: %+v", i, r)
			}
		}
	}
	s, _ = restart(replayed.Cursor, 132, persisted)
	checkRecovery(s)
	s, off := restart(released.Cursor, 132, releasedIDs)
	req := nextBatch(s)
	if req.Rebuild != nil || len(req.Reanchor) != 0 || len(req.Hides) != 0 || req.HideFromSrc != nil || off != readEnd {
		t.Fatalf("restart after committed reanchors replayed the rebuild: off=%d want %d first batch=%+v", off, readEnd, req)
	}
	ack(s, req)
	feedFrom(s.convProj, 2, 133, 1, readEnd)
	req = nextBatch(s)
	if req.Rebuild != nil || req.Gen != 3 || !slices.Equal(req.Cursor.Files, []string{rollout}) ||
		len(req.Reanchor) != 0 || len(req.Hides) != 0 || req.HideFromSrc != nil ||
		len(req.Items) != 1 || req.Items[0].Item.Seq != 133 {
		t.Fatalf("restart after committed reanchors did not send only seq 133: %+v", req)
	}
	s, req = replay()
	s.convRebuild()
	ack(s, req)
	frozen := nextBatch(s)
	if frozen.Rebuild != nil || len(frozen.Items) != 1 || !reflect.DeepEqual(frozen.Cursor, start) {
		t.Fatalf("frozen replay batch crossed the rebuild start: cursor=%+v items=%d", frozen.Cursor, len(frozen.Items))
	}
	ack(s, frozen)
	newGeneration(nextBatch(s), 4)
	s, _ = restart(frozen.Cursor, 132, persisted)
	newGeneration(nextBatch(s), 4)
	reseed := func(s *ptySession) {
		s.convStream.link.onConvHelloAck([]string{"conv.store.v1"})
		s.convStream.reseed = true // This reopen requires a Seed even when the relay cursor matches.
		resync(s, cursor, 131, committed)
	}
	for _, settled := range []bool{true, false} {
		s, _ = replay()
		if settled {
			s.convCatchUp(false)
		}
		reseed(s)
		st := s.convStream
		stale := st.inflight != nil || len(st.frozen) != 0 || st.carry != nil || len(st.hides) != 0 || st.hideFromSrc != nil
		if req := nextBatch(s); req.Gen != 2 || len(req.Reanchor) != 0 || len(req.Hides) != 0 || !reflect.DeepEqual(req.Cursor, cursor) || stale {
			t.Fatalf("matching Seed retained old batches (settled=%t): gen=%d reanchors=%d hides=%v cursor=%+v stale=%t", settled, req.Gen, len(req.Reanchor), req.Hides, req.Cursor, stale)
		}
	}
	// A record replaced while another goroutine delivers: its Rebuild waits
	// behind that delivery and arrives after the matching Seed.
	s, _ = replay()
	s.convCatchUp(false)
	b, delivered := make(chan struct{}), make(chan struct{})
	block = b
	go func() { feedFrom(s.convProj, 2, 133, 1, readEnd); close(delivered) }()
	<-b
	s.convRebuild()
	reseed(s)
	b <- struct{}{}
	<-delivered
	s.convStream.end(time.Now().UnixMilli(), wire.ConvRecordOutcome{}, true)
	// The second pass sends what the first one dropped as unknown.
	now := time.Now().Add(time.Hour)
	s.convStream.flush(now)
	s.convStream.flush(now)
	req = wire.ConvIngest{}
	if len(s.convStream.link.send) != 1 || (<-s.convStream.link.send).Decode(&req) != nil ||
		req.Gen != 2 || req.Rebuild != nil || !reflect.DeepEqual(req.Cursor, cursor) || req.End == nil {
		t.Fatalf("stale rebuild after the Seed held the next batch: gen=%d cursor=%+v end=%+v", req.Gen, req.Cursor, req.End)
	}
	s, req = replay()
	ack(s, req)
	s.convCatchUp(false)
	req = nextBatch(s)
	s.convStream.onAck(wire.ConvIngestAck{Batch: req.Batch, Result: "refused", Code: "batch_invalid"})
	if s.convStream.mode != convStreamOpening || !s.convStream.reseed {
		t.Fatalf("refused reanchor batch did not reopen for Seed: mode=%s reseed=%t", s.convStream.mode, s.convStream.reseed)
	}
	resync(s, replayed.Cursor, 132, persisted)
	checkRecovery(s)
	// The refused batch was replayed in full after the reopen, so the record still ends complete.
	ack(s, *s.convStream.inflight)
	s.convStream.end(time.Now().UnixMilli(), wire.ConvRecordOutcome{}, true)
	if req = nextBatch(s); req.End == nil || !req.End.Complete {
		t.Fatalf("a refusal replayed after reopening marked the record incomplete: %+v", req.End)
	}
	// RB-16：80 MiB 旧文件、回滚点在前 20 MiB；首次补录的 state 不带游标，Seed 之后保留的前缀仍要进对话。
	dir := t.TempDir()
	oldPath, newPath := filepath.Join(dir, "rollout-old.jsonl"), filepath.Join(dir, "rollout-new.jsonl")
	var old bytes.Buffer
	pad := strings.Repeat("x", 4<<10)
	for i := 1; old.Len() < 80<<20; i++ {
		if i == 4000 {
			// The rollback-point line cannot be read and is longer than the replay window.
			fmt.Fprintf(&old, `{"timestamp":"2026-11-01T00:00:00Z","ordinal":%d,"payload":%s`+"\n", i, strings.Repeat("x", 33<<20))
			continue
		}
		fmt.Fprintf(&old, `{"timestamp":"2026-11-01T00:00:00Z","ordinal":%d,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn","item":{"type":"UserMessage","id":"old-%d","content":[{"type":"text","text":"%s"}]}}}`+"\n", i, i, pad)
	}
	meta := `{"type":"session_meta","payload":{"id":"new","history_base":{"thread_id":"old","end_ordinal_exclusive":4000}}}` + "\n"
	if os.WriteFile(oldPath, old.Bytes(), 0o600) != nil || os.WriteFile(newPath, []byte(meta), 0o600) != nil {
		t.Fatal("write rollouts")
	}
	backfill := convproj.New(convproj.Options{SessionID: "rb16", Vendor: convproj.VendorCodex})
	resumed := &codexPanelTailer{chain: []string{oldPath, newPath}, nativeTail: nativeTail{path: newPath},
		sess: &ptySession{convProj: backfill, convVendor: convproj.VendorCodex, convStream: &convStream{mode: convStreamOpening,
			wake: make(chan struct{}, 1), resync: &wire.ConvStreamState{State: "backfilling"}}}}
	resumed.resync()
	kept := map[string]bool{}
	for req := (wire.ConvSnapshotRequest{}); ; {
		snap := backfill.TailSnapshot(req, 0)
		for _, it := range snap.Items {
			kept[it.ID] = true
		}
		if !snap.More || len(snap.Items) == 0 {
			break
		}
		req.AfterSeq = snap.Items[len(snap.Items)-1].Seq
	}
	if !kept["rb16:old-3999"] || kept["rb16:old-4000"] {
		t.Fatalf("retained prefix not rebuilt: %d items", len(kept))
	}
}

func waitingOf(items []wire.ConvItem) *wire.ConvItem {
	for i := range items {
		if items[i].Kind == wire.ConvKindWaiting {
			return &items[i]
		}
	}
	return nil
}

func TestClaudeCompactScreenReadsStatusRowOnly(t *testing.T) {
	for _, tt := range []struct {
		sample, status string
		height         int
		want           convproj.CompactScreen
	}{
		{"compact_short_120x40", "Compacting conversation…", 40, convproj.CompactScreenCompacting},
		{"compact_big_120x30", "Garnishing…", 30, convproj.CompactScreenOther},
	} {
		t.Run(tt.sample, func(t *testing.T) {
			stem := filepath.Join("testdata", "term_compact", tt.sample)
			raw, err := os.ReadFile(stem + ".pty")
			if err != nil {
				t.Fatal(err)
			}
			cuts, err := os.ReadFile(stem + ".cuts")
			if err != nil {
				t.Fatal(err)
			}
			emu := drainedEmu(t, 120, tt.height)
			pos := 0
			for _, cut := range strings.Fields(string(cuts)) {
				end, err := strconv.Atoi(cut)
				if err != nil || end <= pos || end > len(raw) {
					t.Fatalf("录制切点 %q 无效：%v", cut, err)
				}
				if _, err := emu.Write(raw[pos:end]); err != nil {
					t.Fatal(err)
				}
				pos = end
				screen := convCanonicalScreen([]byte(convViewport(emu)))
				rows := strings.Split(screen, "\n")
				if _, _, ok := inputBoxRows("claude-code", rows); !ok || !strings.Contains(screen, tt.status) {
					continue
				}
				if got := claudeCompactScreen(screen); got != tt.want {
					t.Fatalf("真实状态屏应识别为 %v，得到 %v：\n%s", tt.want, got, screen)
				}
				// 构造正文行，保留短语和真实帧的输入框。
				for i, row := range rows {
					if strings.Contains(row, tt.status) {
						rows[i] = "Compacting conversation… 是这次要修的字样"
					}
				}
				if got := claudeCompactScreen(strings.Join(rows, "\n")); got != convproj.CompactScreenUnknown {
					t.Fatalf("正文里的字样不应当成状态行：%v", got)
				}
				return
			}
			t.Fatalf("录制里未见输入框与状态 %q 同时出现", tt.status)
		})
	}
}

// reopenLargeLine is one record of the real Claude Code transcript fixture,
// with the identifiers that must differ between copies.
type reopenLargeLine struct {
	raw       []byte
	ids       []string
	timestamp string
}

func loadReopenLarge(t *testing.T) []reopenLargeLine {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "convproj", "testdata", "claude", "reopen-large.jsonl.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	var out []reopenLargeLine
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var rec struct {
			UUID      string  `json:"uuid"`
			Parent    *string `json:"parentUuid"`
			Timestamp string  `json:"timestamp"`
			Message   struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		ids := []string{rec.UUID}
		if rec.Parent != nil {
			ids = append(ids, *rec.Parent)
		}
		var blocks []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			ToolUseID string `json:"tool_use_id"`
		}
		if json.Unmarshal(rec.Message.Content, &blocks) == nil {
			for _, b := range blocks {
				if b.Type == "tool_use" {
					ids = append(ids, b.ID)
				}
				if b.Type == "tool_result" {
					ids = append(ids, b.ToolUseID)
				}
			}
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return id == "" })
		slices.Sort(ids)
		out = append(out, reopenLargeLine{raw: line, ids: slices.Compact(ids), timestamp: rec.Timestamp})
	}
	return out
}

// copyOf rewrites one record for copy k: record and tool identifiers get a copy
// prefix so copies never overwrite each other, and copy k starts k*shift after
// copy 0. The whole timeline moves a year back so every copy stays history.
func (l reopenLargeLine) copyOf(t *testing.T, k int, shift time.Duration) []byte {
	out := l.raw
	for _, id := range l.ids {
		out = bytes.ReplaceAll(out, []byte(`"`+id+`"`), []byte(fmt.Sprintf(`"c%d-%s"`, k, id)))
	}
	if l.timestamp != "" {
		at, err := time.Parse(time.RFC3339Nano, l.timestamp)
		if err != nil {
			t.Fatal(err)
		}
		moved := at.Add(time.Duration(k)*shift - 365*24*time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
		out = bytes.Replace(out, []byte(`"timestamp":"`+l.timestamp+`"`), []byte(`"timestamp":"`+moved+`"`), 1)
	}
	return out
}

// C5: a long, still running Claude Code session opens with a light first window.
func TestConvSnapshotLongClaudeSessionFirstPaint(t *testing.T) {
	const sid, minItems, copyShift = "s-first-paint", 50000, 48 * time.Hour
	began := time.Now()
	source := loadReopenLarge(t)
	sup, sink := hardeningSup(t)
	ps := newPTYSession(sup, sid, ttySpecFor("claude-code"), "", &promptWriteRecorder{}, 100, 35)
	ps.configureConv("claude-code")
	sup.mu.Lock()
	sup.sessions[sid] = ps
	sup.mu.Unlock()
	t.Cleanup(func() {
		sup.mu.Lock()
		delete(sup.sessions, sid)
		sup.mu.Unlock()
		closeFixtureEmulator(ps)
	})

	var offset int64
	linesOf := func(k int) []convproj.Line {
		out := make([]convproj.Line, 0, len(source))
		for _, l := range source {
			data := l.copyOf(t, k, copyShift)
			out = append(out, convproj.Line{Data: data, Off: offset, End: offset + int64(len(data)) + 1})
			offset += int64(len(data)) + 1
		}
		return out
	}
	itemCount := func() int { return len(ps.convProj.RecordNoFinalize(convproj.RecordOptions{}).Items) }
	ps.convProj.FeedBatchNoDefer(linesOf(0), time.Now().UnixMilli())
	perCopy := itemCount()
	if perCopy == 0 {
		t.Fatal("fixture projected no items")
	}
	copies := (minItems + perCopy - 1) / perCopy
	for k := 1; k < copies; k++ {
		ps.convProj.FeedBatchNoDefer(linesOf(k), time.Now().UnixMilli())
	}
	items := itemCount()
	loaded := time.Since(began)
	if items < minItems {
		t.Fatalf("fixture invalid: %d copies projected %d items, need %d", copies, items, minItems)
	}

	// The session keeps running: later records arrive 20 lines at a time.
	tail := linesOf(copies)
	var tailMu sync.Mutex
	feed := func() {
		tailMu.Lock()
		defer tailMu.Unlock()
		if len(tail) < 20 {
			t.Error("tail records exhausted")
			return
		}
		ps.convProj.FeedBatch(tail[:20], time.Now().UnixMilli())
		tail = tail[20:]
	}
	frameFor := func(requestID string) wire.Frame {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for i := len(sink.frames) - 1; i >= 0; i-- {
			var env struct {
				RequestID string `json:"requestId"`
			}
			f := sink.frames[i]
			if f.Type == wire.TypeConvSnapshot && f.Decode(&env) == nil && env.RequestID == requestID {
				return f
			}
		}
		t.Fatalf("no snapshot frame for %s", requestID)
		return wire.Frame{}
	}

	// ① and ②: first-paint requests while the transcript keeps growing.
	stop := make(chan struct{})
	fed := make(chan struct{})
	go func() {
		defer close(fed)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				feed()
			}
		}
	}()
	var paint []time.Duration
	maxBytes := 0
	for i := range 20 {
		id := fmt.Sprintf("first-%d", i)
		start := time.Now()
		sup.SnapshotConv(wire.ConvSnapshotRequest{SessionID: sid, RequestID: id, Limit: 60})
		paint = append(paint, time.Since(start))
		maxBytes = max(maxBytes, len(frameFor(id).Payload))
		time.Sleep(10 * time.Millisecond)
	}
	close(stop)
	<-fed
	slices.Sort(paint)
	p95 := paint[18]

	t.Logf("C5 items=%d copies=%d load=%v firstPaintP95=%v firstPaintMaxBytes=%d", items, copies, loaded, p95, maxBytes)
	if p95 > 200*time.Millisecond {
		t.Errorf("first paint p95 = %v, want <= 200ms", p95)
	}
	if maxBytes > 128<<10 {
		t.Errorf("first paint payload = %d bytes, want <= 128KiB", maxBytes)
	}
	core, logs := observer.New(zap.WarnLevel)
	log := zap.New(core)
	sup.log = log
	synctest.Test(t, func(t *testing.T) {
		link := &RelayLink{log: log, send: make(chan linkItem, 1)}
		sup.emitScanned = func(sf scannedFrame) emitTiming {
			time.Sleep(310 * time.Millisecond) // Virtual time spent at the send boundary.
			return link.emitScanned(sf)
		}
		sup.SnapshotConv(wire.ConvSnapshotRequest{SessionID: sid, RequestID: "slow-send", Limit: 60})
		rows := logs.FilterMessage("对话快照偏慢").TakeAll()
		if len(rows) != 1 || rows[0].ContextMap()["buildMs"] != int64(0) ||
			rows[0].ContextMap()["sendMs"] != int64(310) || rows[0].ContextMap()["status"] != int64(1) {
			t.Fatalf("slow snapshot must time build and send separately: %+v", rows)
		}
	})
	now := time.Now()
	link := &RelayLink{cfg: &Config{Heartbeat: time.Hour}, log: log, send: make(chan linkItem, 3), queueNow: func() time.Time { return now }}
	sup.emitScanned = link.emitScanned
	sup.SnapshotConv(wire.ConvSnapshotRequest{SessionID: sid, RequestID: "queue-first", Limit: 60})
	tree, _ := wire.NewFrame("file.tree.response", wire.FileTreeResponse{ReqID: "tree-after-snapshot", Root: "/home/user/work"})
	link.emit(tree)
	now = now.Add(100 * time.Millisecond)
	stat, _ := wire.NewFrame("file.stat.response", wire.FileStatResponse{ReqID: "stat-at-threshold", Status: "ok"})
	link.emit(stat)
	sup.SnapshotConv(wire.ConvSnapshotRequest{SessionID: sid, RequestID: "queue-full", Limit: 60})
	rows := logs.FilterMessage("对话快照偏慢").FilterField(zap.Int("status", 2)).All()
	if len(rows) != 1 || rows[0].ContextMap()["kind"] != "latest" {
		t.Fatalf("slow snapshot log: %+v", rows)
	}
	for _, field := range []string{"marshalMs", "guardMs", "queueMs"} {
		if _, ok := rows[0].ContextMap()[field]; !ok {
			t.Fatalf("missing %s", field)
		}
	}
	now = now.Add(2 * time.Second)
	written := make(chan wire.Type, 3)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			var f wire.Frame
			if c.ReadJSON(&f) != nil {
				return
			}
			written <- f.Type
		}
	}))
	defer relay.Close()
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(relay.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	pumpDone := make(chan struct{})
	defer close(pumpDone)
	go link.writePump(ws, link.send, nil, nil, pumpDone, func() { _ = ws.Close() }, 1)
	for _, want := range []wire.Type{"conv.snapshot", "file.tree.response", "file.stat.response"} {
		select {
		case got := <-written:
			if got != want {
				t.Fatalf("written %s, want %s", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("write pump did not write %s", want)
		}
	}
	row := logs.FilterMessage("上行帧排队偏慢").FilterField(zap.String("type", "file.tree.response")).All()
	if len(row) != 1 {
		t.Fatalf("file tree queue log: %+v", row)
	}
	fields := row[0].ContextMap()
	if fields["queueMs"] != int64(2100) || fields["convAhead"] != int64(1) ||
		fields["depth"] != int64(1) || fields["bytes"] != int64(len(tree.Payload)) {
		t.Fatalf("file tree queue log fields: %+v", fields)
	}
	if rows := logs.FilterMessage("上行帧排队偏慢").FilterField(zap.String("type", "file.stat.response")).All(); len(rows) != 0 {
		t.Fatalf("frame queued for exactly 2 seconds must not log a warning: %+v", rows)
	}

	// A long running turn leaves through at the start: the tail frame stays bounded.
	tailSnap := ps.convProj.TailSnapshot(wire.ConvSnapshotRequest{SessionID: sid, Tail: true}, 0)
	tailFrame, err := wire.NewFrame(wire.TypeConvSnapshot, tailSnap)
	tailRaw, _ := json.Marshal(tailFrame)
	if err != nil || len(tailSnap.Items) > 200 || !tailSnap.More || len(tailRaw) > 1<<20 {
		t.Errorf("tail frame: items=%d more=%v bytes=%d err=%v", len(tailSnap.Items), tailSnap.More, len(tailRaw), err)
	}
	// A first item whose JSON escapes past 1 MiB is cut with an ellipsis; every frame stays within 1 MiB.
	wide := convproj.New(convproj.Options{SessionID: "wide", Vendor: convproj.VendorClaude})
	wideLine := fmt.Sprintf(`{"type":"user","uuid":"w1","timestamp":%q,"message":{"role":"user","content":%q}}`, time.Now().UTC().Format(time.RFC3339Nano), strings.Repeat("&", 190000))
	wide.FeedBatchNoDefer([]convproj.Line{{Data: []byte(wideLine), End: int64(len(wideLine)) + 1}}, time.Now().UnixMilli())
	cutFirst := false
	for req, pages := (wire.ConvSnapshotRequest{SessionID: "wide", Tail: true}), 0; pages < 8; pages++ {
		snap := wide.TailSnapshot(req, 0)
		frame, err := wire.NewFrame(wire.TypeConvSnapshot, snap)
		raw, _ := json.Marshal(frame)
		if err != nil || len(raw) > 1<<20 {
			t.Fatalf("oversized first item: frame bytes=%d err=%v", len(raw), err)
		}
		for _, it := range snap.Items {
			cutFirst = cutFirst || strings.HasPrefix(it.Text, "&&&") && strings.HasSuffix(it.Text, "…")
		}
		if !snap.More || len(snap.Items) == 0 {
			break
		}
		req.AfterSeq = snap.Items[len(snap.Items)-1].Seq
	}
	if !cutFirst {
		t.Error("oversized first item was not cut to fit the tail frame")
	}
}

func TestSnapshotConvUnknownSessionAnswers(t *testing.T) {
	for _, requestID := range []string{"snapshot-correlation", ""} {
		link := &RelayLink{log: zap.NewNop(), send: make(chan linkItem, 1)}
		link.sup = &ProcSupervisor{emit: link.emit}
		frame, _ := wire.NewFrame(wire.TypeConvSnapshotRequest, wire.ConvSnapshotRequest{SessionID: "s-absent", RequestID: requestID})
		link.dispatch(frame)
		select {
		case frame := <-link.send:
			var denied wire.ConvSnapshotDenied
			if requestID == "" || frame.Type != "conv.snapshot.denied" || frame.Decode(&denied) != nil || denied.SessionID != "s-absent" ||
				denied.RequestID != "snapshot-correlation" || denied.Reason != "session_gone" {
				t.Fatalf("unknown session response to %q: %+v", requestID, frame.Frame)
			}
		case <-time.After(500 * time.Millisecond):
			if requestID != "" {
				t.Fatal("unknown session did not get a response")
			}
		}
	}
}
