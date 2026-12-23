package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/convproj"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

func TestReadConversationStoredMatchesPage(t *testing.T) {
	a, dc := waitProjectionRig(t)
	core, logs := observer.New(zap.InfoLevel)
	a.log = zap.New(core)
	a.convStore = newMemConvStore()
	seedConvStoreItems(t, a, "s-waits", 12)
	// A live session's newest MCP page joins the store with the daemon's unstored tail: the
	// tail is followed across frames (More, then afterSeq at the last item) and the merged
	// page still holds only the newest limit items.
	type readResult struct {
		v   any
		err error
	}
	liveRead := make(chan readResult, 1)
	go func() {
		v, err := a.sessionToolRead(t.Context(), "userA", sessiontools.ReadConversation, json.RawMessage(`{"sessionId":"s-waits","limit":4}`))
		liveRead <- readResult{v, err}
	}()
	for _, frame := range []struct {
		after int64
		seqs  []int64
		more  bool
	}{{0, []int64{13, 14}, true}, {14, []int64{15, 16}, false}} {
		var sent wire.ConvSnapshotRequest
		for sent.RequestID == "" {
			select {
			case msg := <-dc.send:
				if msg.json.Type == wire.TypeConvSnapshotRequest && msg.json.Decode(&sent) != nil {
					t.Fatalf("undecodable daemon request: %+v", msg.json)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("no tail request after seq %d", frame.after)
			}
		}
		if !sent.Tail || sent.AfterSeq != frame.after {
			t.Fatalf("tail request %+v, want afterSeq=%d", sent, frame.after)
		}
		tail := wire.ConvSnapshot{SessionID: "s-waits", RequestID: sent.RequestID, Support: wire.ConvSupport{Supported: true}, Tail: true, LastSeq: 16, More: frame.more}
		for _, seq := range frame.seqs {
			tail.Items = append(tail.Items, wire.ConvItem{ID: fmt.Sprintf("item-%06d", seq), Seq: seq, Ver: 1, Kind: wire.ConvKindUser, Text: "user message"})
		}
		replyFixtureSnapshot(t, a, "s-waits", mustFrame(t, wire.TypeConvSnapshot, tail))
	}
	select {
	case got := <-liveRead:
		var merged struct {
			wire.ConversationRead
			TailMissing bool `json:"tailMissing"`
		}
		raw, err := json.Marshal(got.v)
		if got.err != nil || err != nil || json.Unmarshal(raw, &merged) != nil {
			t.Fatalf("live read: %v %v", got.err, err)
		}
		var seqs []int64
		for _, item := range merged.Items {
			seqs = append(seqs, item.Seq)
		}
		if merged.TailMissing || !slices.Equal(seqs, []int64{13, 14, 15, 16}) || merged.OlderSeq != 13 || merged.LastSeq != 16 {
			t.Fatalf("live newest page: tailMissing=%t seqs=%v olderSeq=%d lastSeq=%d", merged.TailMissing, seqs, merged.OlderSeq, merged.LastSeq)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("live read did not return")
	}
	a.sessions.Done("s-waits", "completed")
	req := wire.ConvSnapshotRequest{SessionID: "s-waits", BeforeSeq: 11, Limit: 4}
	page, stored, code := a.readConversation(t.Context(), convCaller{actor: "userA"}, req)
	if !stored || code != "" || len(page.Items) != 4 {
		t.Fatalf("stored page: stored=%t, code=%q, items=%d", stored, code, len(page.Items))
	}
	// afterSeq=0 reads forward from the start; only a request without the cursor gets the newest page.
	var fromStart wire.ConvSnapshotRequest
	if err := json.Unmarshal([]byte(`{"sessionId":"s-waits","afterSeq":0,"limit":4}`), &fromStart); err != nil {
		t.Fatal(err)
	}
	if head, _, _ := a.readConversation(t.Context(), convCaller{actor: "userA"}, fromStart); len(head.Items) != 4 || head.Items[0].Seq != 1 || !head.More {
		t.Fatalf("afterSeq=0 page: more=%t items=%+v", head.More, head.Items)
	}
	// MCP keeps an explicit afterSeq=0 as the forward cursor from the start, like the web request.
	if result, err := a.sessionToolRead(t.Context(), "userA", sessiontools.ReadConversation, json.RawMessage(`{"sessionId":"s-waits","afterSeq":0,"limit":4}`)); err != nil {
		t.Fatal(err)
	} else if head := result.(wire.ConversationRead); len(head.Items) != 4 || head.Items[0].Seq != 1 {
		t.Fatalf("MCP afterSeq=0 page: %+v", head.Items)
	}
	result, err := a.sessionToolRead(t.Context(), "userA", sessiontools.ReadConversation, json.RawMessage(`{"sessionId":"s-waits","beforeSeq":11,"limit":4}`))
	if err != nil {
		t.Fatal(err)
	}
	read := result.(wire.ConversationRead)
	if read.Source != "store" || len(read.Items) != len(page.Items) {
		t.Fatalf("MCP page: source=%q, items=%d", read.Source, len(read.Items))
	}
	for i, item := range read.Items {
		want := page.Items[i]
		if item.Seq != want.Seq || item.ID != want.ID || item.Ver != want.Ver {
			t.Fatalf("MCP item %d = (%d,%s,%d), want (%d,%s,%d)", i, item.Seq, item.ID, item.Ver, want.Seq, want.ID, want.Ver)
		}
	}
	args, err := json.Marshal(map[string]any{"sessionId": "s-waits", "bodyRef": sha256Hex([]byte("test")), "beforeSeq": 0})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.sessionToolRead(t.Context(), "userA", sessiontools.ReadConversation, args); err == nil || err.Error() != "invalid_arguments" {
		t.Fatalf("bodyRef and beforeSeq must be exclusive: %v", err)
	}
	a.flushConvStats(t.Context())
	initial := logs.FilterMessage("对话快照路径统计").All()
	if len(initial) != 1 {
		t.Fatalf("statistics after joining the daemon tail: %+v", initial)
	}
	logs.TakeAll()
	latency, ok := initial[0].ContextMap()["latencyBuckets"].(map[string][7]int)
	if !ok || convLatencyTotal(latency["daemon"]) != 2 {
		t.Fatalf("expected both daemon tail replies in latency buckets: %+v", latency)
	}
	for _, probe := range []wire.ConvSnapshotRequest{req, {SessionID: "s-waits", Tail: true}} {
		a.readConversation(t.Context(), convCaller{actor: "userA"}, probe)
	}
	web := fakeWebConn("userA", false)
	a.serveConvRequest(t.Context(), web, wire.ConvSnapshotRequest{SessionID: "s-without-stream", RequestID: "missing"})
	nextConvTestFrame(t, web, "conv.snapshot.denied")
	a.serveConvRequest(t.Context(), web, wire.ConvSnapshotRequest{SessionID: "s-without-stream", RequestID: "missing-record", Record: true})
	frame := nextConvTestFrame(t, web, "conv.snapshot.denied")
	var recordDenial wire.ConvSnapshotDenied
	if err := frame.Decode(&recordDenial); err != nil || recordDenial.Reason != "record_missing" {
		t.Fatalf("missing record reply: %+v (%v)", frame, err)
	}
	synctest.Test(t, func(t *testing.T) {
		scheduler := schedule.New(func() bool { return true })
		for _, job := range scheduleRegistry.items {
			if job.lane != "conv" || job.build == nil {
				continue
			}
			spec, run := job.build(a)
			if spec.Name == "conv.stats.flush" {
				if _, err := scheduler.Register(spec, run); err != nil {
					t.Fatal(err)
				}
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer scheduler.Wait()
		defer cancel()
		scheduler.Start(ctx)
		synctest.Wait()
		time.Sleep(59 * time.Second) // Virtual time, before the first scheduled flush.
		synctest.Wait()
		stats := func() *observer.ObservedLogs { return logs.FilterMessage("对话快照路径统计") }
		if stats().Len() != 0 {
			t.Fatal("conversation statistics logged before a full minute")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		rows := stats().All()
		logs.TakeAll()
		want := map[string]int{"stored": 1, "daemon": 3, "daemon/no_stream": 2, "daemon/tail": 1, "record": 1}
		if len(rows) != 1 || rows[0].Message != "对话快照路径统计" || !reflect.DeepEqual(rows[0].ContextMap()["paths"], want) {
			t.Fatalf("one statistics line after a minute: %+v", rows)
		}
		fields := rows[0].ContextMap()
		denials := map[string]int{"web/session_gone": 1, "record/record_missing": 1}
		if !reflect.DeepEqual(fields["denials"], denials) {
			t.Fatalf("denials by source and code: %+v", fields["denials"])
		}
		buckets, ok := fields["latencyBuckets"].(map[string][7]int)
		if !ok || convLatencyTotal(buckets["stored"]) != 1 || convLatencyTotal(buckets["record"]) != 1 {
			t.Fatalf("stored and record latency buckets: %+v", fields["latencyBuckets"])
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if stats().Len() != 0 {
			t.Fatal("empty statistics window produced a log line")
		}
	})

	t.Run("web_write_queue", func(t *testing.T) {
		snapshot := mustFrame(t, "conv.snapshot", page)
		tree := mustFrame(t, "file.tree.response", wire.FileTreeResponse{ReqID: "opened-tree", Root: "/home/user/work"})
		router := gin.New()
		router.GET("/ws", func(ctx *gin.Context) {
			ws, err := (&websocket.Upgrader{}).Upgrade(ctx.Writer, ctx.Request, nil)
			if err != nil {
				t.Error(err)
				return
			}
			c := newWSConn(ws, a.log)
			defer c.close()
			c.observeWebQueue = true
			if !c.enqueue(snapshot) || !c.enqueue(tree) {
				t.Error("could not enqueue the snapshots")
				return
			}
			first, second := <-c.send, <-c.send
			if first.enqueuedAt.IsZero() || second.enqueuedAt.IsZero() {
				t.Error("the enqueue path did not stamp both frames")
				return
			}
			second.enqueuedAt = second.enqueuedAt.Add(-2100 * time.Millisecond)
			c.send <- first
			c.send <- second
			close(c.send)
			c.writePump()
		})
		server := httptest.NewServer(router)
		defer server.Close()
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ws.Close()
		if err := ws.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		for _, want := range []wire.Type{"conv.snapshot", "file.tree.response"} {
			var f wire.Frame
			if err := ws.ReadJSON(&f); err != nil || f.Type != want {
				t.Fatalf("write pump reply = %s %v, want %s", f.Type, err, want)
			}
		}
		slow := logs.FilterMessage("网页帧排队偏慢").All()
		if len(slow) != 1 {
			t.Fatalf("expected exactly one slow relay frame, got %+v", slow)
		}
		fields := slow[0].ContextMap()
		if fields["type"] != "file.tree.response" || fields["convAhead"] != int64(1) ||
			fields["depth"] != int64(0) || fields["bytes"] != int64(len(tree.Payload)) {
			t.Fatalf("slow relay frame log: %+v", fields)
		}
	})
}

func convLatencyTotal(buckets [7]int) int {
	total := 0
	for _, count := range buckets {
		total += count
	}
	return total
}

func TestConvFlightKeyNavFields(t *testing.T) {
	base := wire.ConvSnapshotRequest{SessionID: "s"}
	cases := []wire.ConvSnapshotRequest{{SessionID: "s", AfterSeqSet: true}, {SessionID: "s", AroundSeq: 4}, {SessionID: "s", IndexOnly: true}, {SessionID: "s", Index: true}, {SessionID: "s", IndexSinceSeq: 3}}
	for _, c := range cases {
		if convFlightKey(c) == convFlightKey(base) {
			t.Fatalf("requests merged: %+v", c)
		}
	}
}
func TestConvFlightKeyDeltaVsWindow(t *testing.T) {
	window := wire.ConvSnapshotRequest{SessionID: "s"}
	for _, delta := range []wire.ConvSnapshotRequest{{SessionID: "s", Epoch: "e"}, {SessionID: "s", SinceRev: 2}} {
		if convFlightKey(window) == convFlightKey(delta) {
			t.Fatalf("delta merged with window: %+v", delta)
		}
	}
	a, dc := waitProjectionRig(t)
	first := ingestWait(t, a, 2, waitItem(1))
	w1, w2 := newMCPConvWaiter("userA"), newMCPConvWaiter("userA")
	a.requestConversationSnapshot(t.Context(), "m-waits", w1, wire.ConvSnapshotRequest{SessionID: "s-waits", RequestID: "window"})
	a.requestConversationSnapshot(t.Context(), "m-waits", w2, wire.ConvSnapshotRequest{SessionID: "s-waits", RequestID: "delta", Epoch: "epoch-waits", SinceRev: first.Rev})
	var requests []wire.ConvSnapshotRequest
	for range 2 {
		select {
		case msg := <-dc.send:
			var req wire.ConvSnapshotRequest
			if msg.json.Type != wire.TypeConvSnapshotRequest || msg.json.Decode(&req) != nil {
				t.Fatal("missing snapshot request")
			}
			if len(requests) == 1 && req.SinceRev != 2 {
				t.Fatalf("daemon received relay revision: %+v", req)
			}
			requests = append(requests, req)
		default:
			t.Fatal("delta and window waiters were merged")
		}
	}
	for _, req := range requests {
		snap := wire.ConvSnapshot{SessionID: req.SessionID, RequestID: req.RequestID, Delta: req.SinceRev > 0, Items: []wire.ConvItem{}}
		replyFixtureSnapshot(t, a, req.SessionID, mustFrame(t, wire.TypeConvSnapshot, snap))
	}
	for _, tc := range []struct {
		w     *mcpConvWaiter
		delta bool
	}{{w1, false}, {w2, true}} {
		select {
		case frame := <-tc.w.ch:
			var snap wire.ConvSnapshot
			if frame.Type != wire.TypeConvSnapshot || frame.Decode(&snap) != nil || snap.Delta != tc.delta {
				t.Fatalf("wrong reply: %+v", snap)
			}
		default:
			t.Fatal("waiter got no reply")
		}
	}
}

func TestServeRecordSnapshotAroundAndIndex(t *testing.T) {
	p := convproj.New(convproj.Options{SessionID: "s-nav", Vendor: convproj.VendorDSH})
	for i := 0; i < 8; i++ {
		p.DSHUser(fmt.Sprint(i), "message", int64(i+1), "", "terminal", nil, nil)
	}
	rec := p.Record(convproj.RecordOptions{MachineID: "m-nav", Vendor: convproj.VendorDSH, EndedAt: 5000, Complete: true})
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	if _, err = z.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	store := &localArchiveStore{base: t.TempDir()}
	ctx := context.Background()
	row := SessionArchive{ID: "arch_nav", SessionID: "s-nav", AccountID: "u-nav", MachineID: "m-nav", Vendor: convproj.VendorDSH, Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC()}
	if err = store.Put(ctx, recordKeyOf(row), buf.Bytes(), "application/gzip"); err != nil {
		t.Fatal(err)
	}
	repo := newMemArchiveRepo()
	if err = repo.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err = repo.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateReady, Source: wire.ConvRecordSourceNative, Version: 1, Items: len(rec.Items), Digest: "digest-nav", At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	a := newTestApp()
	a.archiveRepo = repo
	a.archiveStore = store
	req := wire.ConvSnapshotRequest{SessionID: "s-nav", AroundSeq: 4, Limit: 4, Index: true}
	want := p.Snapshot(req)
	waiter := newMCPConvWaiter("u-nav")
	a.serveRecordSnapshot(t.Context(), waiter, req)
	var got wire.ConvSnapshot
	f := <-waiter.ch
	if f.Type != wire.TypeConvSnapshot || f.Decode(&got) != nil {
		t.Fatalf("frame %v", f.Type)
	}
	if !reflect.DeepEqual(got.Items, want.Items) || !reflect.DeepEqual(got.Index, want.Index) || got.OlderSeq != want.OlderSeq || got.More != want.More {
		t.Fatalf("record %+v live %+v", got, want)
	}
}
func TestReadConversationAroundAfter(t *testing.T) {
	a := newTestApp()
	for _, p := range []sessionToolArgs{{BeforeSeq: 1, AfterSeq: 2}, {BeforeSeq: 1, AroundSeq: 2}, {AfterSeq: 1, AroundSeq: 2}, {AfterSeq: -1}} {
		if _, err := a.navToolRead(context.Background(), "owner", p); err == nil || err.Error() != "invalid_arguments" {
			t.Fatalf("%+v: %v", p, err)
		}
	}
}

func TestReadConversationWindowsReachDaemon(t *testing.T) {
	for _, req := range []sessionToolArgs{{SessionID: "s-window-nav", AroundSeq: 5}, {SessionID: "s-window-nav", AfterSeq: 5}} {
		a := newTestApp()
		dc := seedOwnedMachine(a, "u-window-nav", "m-window-nav", "s-window-nav")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		type result struct {
			v   any
			err error
		}
		out := make(chan result, 1)
		go func() { v, e := a.navToolRead(ctx, "u-window-nav", req); out <- result{v, e} }()
		select {
		case msg := <-dc.send:
			var sent wire.ConvSnapshotRequest
			if msg.json.Decode(&sent) != nil || sent.AroundSeq != req.AroundSeq || sent.AfterSeq != req.AfterSeq {
				t.Fatalf("request %+v", sent)
			}
			snap := wire.ConvSnapshot{SessionID: sent.SessionID, RequestID: sent.RequestID, Support: wire.ConvSupport{Supported: true}, Items: []wire.ConvItem{{ID: "answer", Seq: 6}}}
			replyFixtureSnapshot(t, a, sent.SessionID, mustFrame(t, wire.TypeConvSnapshot, snap))
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case got := <-out:
			if got.err != nil {
				t.Fatal(got.err)
			}
			read, ok := got.v.(wire.ConversationRead)
			if !ok || len(read.Items) != 1 || read.Items[0].Seq != 6 {
				t.Fatalf("read %+v", got.v)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		cancel()
	}

	a := newTestApp()
	const actor, machine, session = "u-window-nav", "m-window-nav", "s-window-nav"
	dc := seedOwnedMachine(a, actor, machine, session)
	for _, tc := range []struct {
		name      string
		age       time.Duration
		wantReply bool
		sweep     bool // the expired flight is removed by a later request instead of a late reply
	}{{"6s", 6 * time.Second, true, false}, {"21s", 21 * time.Second, false, false}, {"swept", 21 * time.Second, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			// Two requests from one connection on one window: each keeps its own request ID.
			waiter := &mcpConvWaiter{who: actor, ch: make(chan wire.Frame, 2)}
			request := wire.ConvSnapshotRequest{SessionID: session, RequestID: "client", Limit: 60}
			a.requestConversationSnapshot(t.Context(), machine, waiter, request)
			second := request
			second.RequestID = "client-2"
			a.requestConversationSnapshot(t.Context(), machine, waiter, second)
			var sent wire.ConvSnapshotRequest
			select {
			case msg := <-dc.send:
				if msg.json.Type != wire.TypeConvSnapshotRequest || msg.json.Decode(&sent) != nil {
					t.Fatalf("missing daemon request: %+v", msg.json)
				}
			default:
				t.Fatal("missing daemon request")
			}
			a.convRequests.mu.Lock()
			flight := a.convRequests.pending[convFlightKey(request)]
			if flight != nil {
				flight.deadline = flight.deadline.Add(-tc.age)
			}
			a.convRequests.mu.Unlock()
			if flight == nil {
				t.Fatal("missing snapshot flight")
			}
			if tc.sweep {
				other := wire.ConvSnapshotRequest{SessionID: session, RequestID: "other", Limit: 30}
				a.requestConversationSnapshot(t.Context(), machine, newMCPConvWaiter(actor), other)
				select {
				case <-dc.send:
				case <-time.After(time.Second):
					t.Fatal("missing daemon request for the later window")
				}
			} else {
				// The reply arrives through the daemon read loop's conversation ingress.
				response := wire.ConvSnapshot{SessionID: session, RequestID: sent.RequestID, Epoch: "e-nav", Rev: 1, Support: wire.ConvSupport{Supported: true}, Items: []wire.ConvItem{}}
				a.enqueueConvIngress(machine, session, mustFrame(t, wire.TypeConvSnapshot, response), a.hub.DaemonGen(machine))
			}
			got := map[string]bool{}
			for range 2 {
				select {
				case frame := <-waiter.ch:
					var snapshot wire.ConvSnapshot
					var denied wire.ConvSnapshotDenied
					switch {
					case tc.wantReply && frame.Type == wire.TypeConvSnapshot && frame.Decode(&snapshot) == nil:
						got[snapshot.RequestID] = true
					case !tc.wantReply && frame.Type == wire.TypeConvSnapshotDenied && frame.Decode(&denied) == nil && denied.Reason == wire.ConvSnapshotDeniedBusy:
						got[denied.RequestID] = true
					default:
						t.Fatalf("unexpected snapshot reply: %+v", frame)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("the waiter got neither the snapshot nor an explicit expiry error: answered %v", got)
				}
			}
			if !got[request.RequestID] || !got[second.RequestID] {
				t.Fatalf("answered request IDs %v, want both %q and %q", got, request.RequestID, second.RequestID)
			}
		})
	}
}

func TestConversationOutline(t *testing.T) {
	for _, supported := range []bool{true, false} {
		t.Run(fmt.Sprint(supported), func(t *testing.T) {
			a := newTestApp()
			dc := seedOwnedMachine(a, "u-outline", "m-outline", "s-outline")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			type result struct {
				v   any
				err error
			}
			out := make(chan result, 1)
			go func() {
				v, e := a.navToolOutline(ctx, "u-outline", sessionToolArgs{SessionID: "s-outline", SinceSeq: 9})
				out <- result{v, e}
			}()
			select {
			case msg := <-dc.send:
				var req wire.ConvSnapshotRequest
				if msg.json.Type != wire.TypeConvSnapshotRequest || msg.json.Decode(&req) != nil || !req.IndexOnly || req.IndexSinceSeq != 9 {
					t.Fatalf("request %+v", req)
				}
				snap := wire.ConvSnapshot{SessionID: req.SessionID, RequestID: req.RequestID, Support: wire.ConvSupport{Supported: true}, Items: []wire.ConvItem{}}
				if supported {
					snap.Support.Features = []string{wire.ConvFeatureNavV1}
					snap.Index = &wire.ConvIndex{Entries: []wire.ConvIndexEntry{{Seq: 10, ID: "one"}}, Since: 9, More: true}
				}
				replyFixtureSnapshot(t, a, req.SessionID, mustFrame(t, wire.TypeConvSnapshot, snap))
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case got := <-out:
				if !supported {
					if got.err == nil || got.err.Error() != "outline_unsupported" {
						t.Fatalf("error %v", got.err)
					}
					return
				}
				if got.err != nil {
					t.Fatal(got.err)
				}
				idx, ok := got.v.(*wire.ConvIndex)
				if !ok || !idx.More || idx.Since != 9 || len(idx.Entries) != 1 || idx.Entries[0].Seq != 10 {
					t.Fatalf("result %+v", got.v)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestReadConversationAfterAtEnd(t *testing.T) {
	a := newTestApp()
	dc := seedOwnedMachine(a, "u-end", "m-end", "s-end")
	p := convproj.New(convproj.Options{SessionID: "s-end", Vendor: convproj.VendorDSH})
	p.DSHUser("one", "message", 1, "", "terminal", nil, nil)
	last := p.Snapshot(wire.ConvSnapshotRequest{}).LastSeq
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type result struct {
		v   any
		err error
	}
	out := make(chan result, 1)
	go func() {
		v, err := a.navToolRead(ctx, "u-end", sessionToolArgs{SessionID: "s-end", AfterSeq: last})
		out <- result{v, err}
	}()
	select {
	case msg := <-dc.send:
		var req wire.ConvSnapshotRequest
		if msg.json.Decode(&req) != nil || req.AfterSeq != last {
			t.Fatalf("request %+v", req)
		}
		snap := p.Snapshot(req)
		replyFixtureSnapshot(t, a, req.SessionID, mustFrame(t, wire.TypeConvSnapshot, snap))
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case got := <-out:
		if got.err != nil {
			t.Fatal(got.err)
		}
		read, ok := got.v.(wire.ConversationRead)
		if !ok || len(read.Items) != 0 || read.OlderSeq != 0 {
			t.Fatalf("read %+v", got.v)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func replyFixtureSnapshot(t *testing.T, a *App, session string, f wire.Frame) {
	t.Helper()
	machine, ok := a.sessions.MachineOf(session)
	if !ok {
		t.Fatalf("session %s has no daemon", session)
	}
	a.handleDaemonFrame(machine, f, a.hub.DaemonGen(machine))
}

func nextConvTestFrame(t *testing.T, conn *wsConn, kind wire.Type) wire.Frame {
	t.Helper()
	timeout := time.NewTimer(500 * time.Millisecond)
	defer timeout.Stop()
	for {
		select {
		case msg := <-conn.send:
			if kind == "" || msg.json.Type == kind {
				return msg.json
			}
		case <-timeout.C:
			t.Fatalf("no %q frame", kind)
		}
	}
}

func decodeConvTestRequest(t *testing.T, frame wire.Frame) (req wire.ConvSnapshotRequest) {
	t.Helper()
	if err := frame.Decode(&req); err != nil {
		t.Fatal(err)
	}
	return req
}

type convTestStore struct {
	convStore
	read func(context.Context) error
}

func (s convTestStore) stream(ctx context.Context, _ string) (convStoredStream, error) {
	return convStoredStream{}, s.read(ctx)
}

type convTestWaitRepo struct {
	SessionRepo
	load func() ([]sessionWait, error)
}

func (r convTestWaitRepo) LoadSessionWaits(string) ([]sessionWait, error) { return r.load() }

type convTestAudit struct {
	AuditSink
	release <-chan struct{}
}

func (a convTestAudit) Log(entry AuditEntry) {
	if entry.Kind == AuditConvSnapshotDenied {
		<-a.release
	}
}

// convStuckWaiter is a waiter whose delivery does not return until released.
type convStuckWaiter struct{ release <-chan struct{} }

func (w *convStuckWaiter) waiterActor() string { return "userA" }
func (w *convStuckWaiter) isMCP() bool         { return false }
func (w *convStuckWaiter) deliver(wire.Frame)  { <-w.release }

func TestConvFlightsAlwaysAnswered(t *testing.T) {
	for _, scenario := range []string{"ttl", "budget", "exactly_once", "waits_fail", "revoke", "disconnect", "replace", "daemon_denied"} {
		t.Run(scenario, func(t *testing.T) {
			a := newTestApp()
			dc := seedOwnedMachine(a, "userA", "m-flight", "s-flight")
			web := fakeWebConn("userA", false)
			now := time.Now()
			var advance atomic.Int64
			a.convRequests.now = func() time.Time { return now.Add(time.Duration(advance.Load())) }
			type alarm struct {
				delay time.Duration
				fire  func()
			}
			alarms := make(chan alarm, 8)
			a.convRequests.afterFunc = func(d time.Duration, fn func()) *time.Timer {
				alarms <- alarm{d, fn}
				return time.NewTimer(time.Hour)
			}
			switch scenario {
			case "budget":
				a.convStore = convTestStore{read: func(context.Context) error {
					advance.Store(int64(9 * time.Second))
					return sql.ErrNoRows
				}}
			case "waits_fail":
				a.sessions.repo = convTestWaitRepo{a.sessions.repo, func() ([]sessionWait, error) { return nil, errors.New("waits unavailable") }}
			}
			ask := func(web *wsConn, id string) {
				a.handleWebCommandCtx("userA", "", "", web, mustFrame(t, wire.TypeConvSnapshotRequest,
					wire.ConvSnapshotRequest{SessionID: "s-flight", RequestID: id}))
			}
			denial := func(web *wsConn, id, code string) {
				var got wire.ConvSnapshotDenied
				if f := nextConvTestFrame(t, web, ""); f.Type != "conv.snapshot.denied" || f.Decode(&got) != nil || got.RequestID != id || got.Reason != code {
					t.Fatalf("request %q: denial %+v, want %s", id, got, code)
				}
			}
			dispatch := func(kind wire.Type, payload any) {
				data, _ := json.Marshal(mustFrame(t, kind, payload))
				a.dispatchCurrentDaemonMessage("m-flight", dc, websocket.TextMessage, data)
			}
			noSecond := func() {
				t.Helper()
				select {
				case frame := <-web.send:
					t.Fatalf("extra frame: %+v", frame.json)
				case <-time.After(10 * time.Millisecond):
				}
			}
			ask(web, "client")
			var timer alarm
			select {
			case timer = <-alarms:
			case <-time.After(500 * time.Millisecond):
				t.Fatal("no deadline timer")
			}
			if scenario == "waits_fail" {
				denial(web, "client", "snapshot_busy")
				return
			}
			req := decodeConvTestRequest(t, nextConvTestFrame(t, dc, "conv.snapshot.request"))
			snap := wire.ConvSnapshot{SessionID: req.SessionID, RequestID: req.RequestID, Support: wire.ConvSupport{Supported: true}}
			switch scenario {
			case "ttl", "budget":
				want := 12 * time.Second
				if scenario == "budget" {
					want = 3 * time.Second
				}
				if timer.delay != want {
					t.Fatalf("timer=%v, want %v", timer.delay, want)
				}
				noSecond()
				advance.Store(int64(12 * time.Second))
				timer.fire()
				denial(web, "client", "snapshot_busy")
			case "exactly_once":
				dispatch("conv.snapshot", snap)
				nextConvTestFrame(t, web, "conv.snapshot")
				fresh := fakeWebConn("userA", false)
				ask(fresh, "new")
				newReq := decodeConvTestRequest(t, nextConvTestFrame(t, dc, "conv.snapshot.request"))
				timer.fire()
				dispatch("conv.snapshot", snap)
				snap.RequestID = newReq.RequestID
				dispatch("conv.snapshot", snap)
				nextConvTestFrame(t, fresh, "conv.snapshot")
			case "revoke":
				if _, err := a.authn.(*memAuthn).IssueOwnedChecked("m-flight", "other-owner", MachineScope{}); err != nil {
					t.Fatal(err)
				}
				dispatch("conv.snapshot", snap)
				denial(web, "client", "session_gone")
			case "disconnect":
				a.cleanupDaemonDisconnect("m-flight", dc)
				denial(web, "client", "snapshot_busy")
			case "replace":
				conn := openDaemonWS(t, a, "m-flight")
				log := startDaemonFrameLog(conn)
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: "m-flight", Version: "v0.49.0",
					Workspace: "~/work", RunningSessions: []string{"s-flight"}, HasRunningSessions: true,
					Agents: []wire.AgentInfo{{Name: "claude", Installed: true, Conversation: &wire.ConvSupport{Supported: true}}}}))
				denial(web, "client", "snapshot_busy")
				fresh := fakeWebConn("userA", false)
				ask(fresh, "new")
				f := log.wait(t, func(f wire.Frame) bool { return f.Type == "conv.snapshot.request" }, time.Second)
				newReq := decodeConvTestRequest(t, f)
				a.cleanupDaemonDisconnect("m-flight", dc)
				snap.RequestID = newReq.RequestID
				writeDaemonFrame(t, conn, mustFrame(t, "conv.snapshot", snap))
				nextConvTestFrame(t, fresh, "conv.snapshot")
			case "daemon_denied":
				stuck := make(chan struct{})
				unstick := sync.OnceFunc(func() { close(stuck) })
				defer unstick()
				a.requestConversationSnapshot(t.Context(), "m-flight", &convStuckWaiter{release: stuck},
					wire.ConvSnapshotRequest{SessionID: "s-flight", RequestID: "stuck"})
				dispatch("conv.snapshot.denied", wire.ConvSnapshotDenied{SessionID: "different", RequestID: req.RequestID, Reason: "session_gone"})
				noSecond()
				done := make(chan struct{})
				go func() {
					dispatch("conv.snapshot.denied", wire.ConvSnapshotDenied{SessionID: req.SessionID, RequestID: req.RequestID, Reason: "session_gone"})
					dispatch("heartbeat", wire.Heartbeat{})
					close(done)
				}()
				select {
				case <-done:
				case <-time.After(500 * time.Millisecond):
					t.Fatal("a slow waiter held the daemon read loop")
				}
				unstick()
				denial(web, "client", "session_gone")
				fresh := fakeWebConn("userA", false)
				ask(fresh, "unknown-code")
				unknown := decodeConvTestRequest(t, nextConvTestFrame(t, dc, "conv.snapshot.request"))
				dispatch("conv.snapshot.denied", wire.ConvSnapshotDenied{SessionID: unknown.SessionID, RequestID: unknown.RequestID, Reason: "unexpected"})
				denial(fresh, "unknown-code", "snapshot_busy")
			}
			noSecond()
		})
	}
}

func TestConvAdmissionIsolatesSessionsAndReaders(t *testing.T) {
	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m-admit", "s-admit")
	seedTUISession(t, a, "m-admit", "s-other", "claude")
	now := time.Now()
	var advance atomic.Int64
	a.convRequests.now = func() time.Time { return now.Add(time.Duration(advance.Load())) }
	ask := func(sid string, i int) *wsConn {
		web := fakeWebConn("userA", false)
		a.handleWebCommandCtx("userA", "", "", web, mustFrame(t, "conv.snapshot.request",
			wire.ConvSnapshotRequest{SessionID: sid, RequestID: fmt.Sprint(i), BeforeSeq: int64(i + 1)}))
		return web
	}
	a.cfg.DevAllowNoWebAuth = true
	useTestWebAuthn(a, disabledWebAuthn{})
	left := make(chan struct{})
	router := gin.New()
	router.GET("/v1/web/connect", func(c *gin.Context) { a.handleWebConnect(c); close(left) })
	server := httptest.NewServer(router)
	defer server.Close()
	page, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/web/connect", http.Header{"X-Kite-User": []string{"userA"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		advance.Store(int64(time.Duration(i) * 1100 * time.Millisecond)) // one read per second per page and session
		if err := page.WriteJSON(mustFrame(t, "conv.snapshot.request",
			wire.ConvSnapshotRequest{SessionID: "s-admit", RequestID: fmt.Sprint(i), BeforeSeq: int64(i + 1)})); err != nil {
			t.Fatal(err)
		}
		nextConvTestFrame(t, dc, "conv.snapshot.request")
	}
	var denied wire.ConvSnapshotDenied
	if f := nextConvTestFrame(t, ask("s-admit", 2), "conv.snapshot.denied"); f.Decode(&denied) != nil || denied.Reason != "account_inflight_limit" {
		t.Fatalf("third window: %+v", f)
	}
	reply := func(req wire.ConvSnapshotRequest) {
		replyFixtureSnapshot(t, a, req.SessionID, mustFrame(t, "conv.snapshot",
			wire.ConvSnapshot{SessionID: req.SessionID, RequestID: req.RequestID}))
	}
	ask("s-other", 2)
	other := decodeConvTestRequest(t, nextConvTestFrame(t, dc, "conv.snapshot.request"))
	if other.SessionID != "s-other" {
		t.Fatalf("second session request behind two active web windows: %+v", other)
	}
	reply(other)
	page.Close()
	select {
	case <-left:
	case <-time.After(time.Second):
		t.Fatal("page connection did not end")
	}
	ask("s-admit", 3)
	nextConvTestFrame(t, dc, "conv.snapshot.request")

	for round := range 2 {
		var pending []wire.ConvSnapshotRequest
		for i := range 8 {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{}, 1)
			go func() {
				_, _ = a.navToolRead(ctx, "userA", sessionToolArgs{SessionID: "s-admit", AroundSeq: int64(i + 1)})
				close(done)
			}()
			pending = append(pending, decodeConvTestRequest(t, nextConvTestFrame(t, dc, "conv.snapshot.request")))
			cancel()
			select {
			case <-done:
			case <-time.After(500 * time.Millisecond):
				t.Fatal("MCP request did not leave")
			}
		}
		bounded, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		_, err := a.navToolRead(bounded, "userA", sessionToolArgs{SessionID: "s-admit", AroundSeq: 10})
		canceled := bounded.Err()
		cancel()
		if err == nil || err.Error() != "search_unavailable" || canceled != nil || len(dc.send) != 0 {
			t.Fatalf("ninth MCP request should be refused without a daemon frame: %v", err)
		}
		ask("s-other", 30+round)
		other := decodeConvTestRequest(t, nextConvTestFrame(t, dc, "conv.snapshot.request"))
		if other.SessionID != "s-other" {
			t.Fatalf("unexpected session admitted: %s", other.SessionID)
		}
		reply(other)
		ask("s-admit", 40+round)
		reply(decodeConvTestRequest(t, nextConvTestFrame(t, dc, "conv.snapshot.request")))
		for _, req := range pending {
			reply(req)
		}
		advance.Store(int64(2 * time.Second))
	}

	var windows []wire.ConvSnapshotRequest
	for _, payload := range []string{
		`{"sessionId":"s-other","requestId":"latest","limit":4}`,
		`{"sessionId":"s-other","requestId":"from-start","afterSeq":0,"limit":4}`,
	} {
		a.handleWebCommandCtx("userA", "", "", fakeWebConn("userA", false),
			wire.Frame{Type: "conv.snapshot.request", Payload: json.RawMessage(payload)})
		windows = append(windows, decodeConvTestRequest(t, nextConvTestFrame(t, dc, "conv.snapshot.request")))
	}
	if windows[0].RequestID == windows[1].RequestID || windows[0].AfterSeqSet || !windows[1].AfterSeqSet || windows[1].AfterSeq != 0 {
		t.Fatalf("latest and from-start reads did not get distinct daemon requests: %+v", windows)
	}
	for _, req := range windows {
		reply(req)
	}

	a = newTestApp()
	dc = seedOwnedMachine(a, "userA", "m-full", "s-admit")
	t.Cleanup(func() { a.failGenFlights("m-full", dc.admissionGen) })
	var first wire.ConvSnapshotRequest
	for i := range 511 {
		waiter := newMCPConvWaiter(fmt.Sprintf("u-%d", i/8))
		a.requestConversationSnapshot(t.Context(), "m-full", waiter, wire.ConvSnapshotRequest{SessionID: "s-admit", RequestID: fmt.Sprint(i), BeforeSeq: int64(i + 1)})
		req := decodeConvTestRequest(t, nextConvTestFrame(t, dc, "conv.snapshot.request"))
		if i == 0 {
			first = req
		}
		a.dropConvWaiter(waiter)
	}

	ask("s-admit", 511)
	nextConvTestFrame(t, dc, "conv.snapshot.request")
	if f := nextConvTestFrame(t, ask("s-admit", 512), "conv.snapshot.denied"); f.Decode(&denied) != nil || denied.Reason != "snapshot_busy" {
		t.Fatalf("global bound must count 511 abandoned MCP flights and one web flight: %+v", f)
	}
	reply(first)
	ask("s-admit", 513)
	nextConvTestFrame(t, dc, "conv.snapshot.request")
}

type ingressAuditFixture struct {
	AuditSink
	log func(AuditEntry)
}

func (a ingressAuditFixture) Log(entry AuditEntry) { a.log(entry) }

type greetingNotifyFixture struct {
	ext.HostedNotificationCenter
	entered, disconnected chan struct{}
	release               <-chan struct{}
}

func (n greetingNotifyFixture) ConnectWeb(string) {
	close(n.entered)
	<-n.release
}

func (n greetingNotifyFixture) DisconnectWeb(string) { close(n.disconnected) }

func srvTestWait(t *testing.T, signal <-chan struct{}, limit time.Duration, failure string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(limit):
		t.Fatal(failure)
	}
}

func srvTestEventually(t *testing.T, condition func() bool, limit time.Duration, failure string) {
	t.Helper()
	ticks := time.NewTicker(time.Millisecond)
	defer ticks.Stop()
	timeout := time.NewTimer(limit)
	defer timeout.Stop()
	for !condition() {
		select {
		case <-ticks.C:
		case <-timeout.C:
			t.Fatal(failure)
		}
	}
}

func TestWebConnectReadsBeforeGreeting(t *testing.T) {
	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m-greet", "s-greet")
	notice, audit := make(chan struct{}), make(chan struct{})
	releaseNotice, releaseAudit := sync.OnceFunc(func() { close(notice) }), sync.OnceFunc(func() { close(audit) })
	defer releaseNotice()
	defer releaseAudit()
	connecting, disconnected := make(chan struct{}), make(chan struct{})
	a.notifyCenter = greetingNotifyFixture{entered: connecting, disconnected: disconnected, release: notice}
	auditing := make(chan struct{})
	audited := make(chan AuditKind, 2)
	a.audit = ingressAuditFixture{AuditSink: a.audit, log: func(entry AuditEntry) {
		switch entry.Kind {
		case AuditWebConnect:
			close(auditing)
			<-audit
			audited <- entry.Kind
		case AuditWebDisconnect:
			audited <- entry.Kind
		}
	}}

	a.cfg.FleetDelta = true
	a.cfg.DevAllowNoWebAuth = true
	useTestWebAuthn(a, disabledWebAuthn{})
	left := make(chan struct{})
	router := gin.New()
	router.GET("/v1/web/connect", func(c *gin.Context) { a.handleWebConnect(c); close(left) })
	server := httptest.NewServer(router)
	defer server.Close()
	page, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/web/connect?fleetDelta=1", http.Header{"X-Kite-User": []string{"userA"}})
	mcpCheck.NoError(t, err)
	defer page.Close()
	frames := startDaemonFrameLog(page)
	srvTestWait(t, connecting, time.Second, "web greeting did not reach notification center")
	conn := a.hub.snapshotWebs()[0]
	conn.fleetSendMu.Lock()
	unlock := sync.OnceFunc(conn.fleetSendMu.Unlock)
	defer unlock()
	mcpCheck.NoError(t, page.WriteJSON(mustFrame(t, "conv.snapshot.request", wire.ConvSnapshotRequest{SessionID: "s-greet", RequestID: "before-greeting", BeforeSeq: 7})))
	select {
	case out := <-dc.send:
		if req := decodeConvTestRequest(t, out.json); req.SessionID != "s-greet" || req.BeforeSeq != 7 {
			t.Fatalf("unexpected daemon request: %+v", req)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("web request waited for the greeting")
	}

	isGreetingFrame := func(f wire.Frame) bool {
		return f.Type == wire.TypeFleetSnapshot || f.Type == wire.TypeApprovalSnapshot ||
			f.Type == wire.TypeFleetDelta || f.Type == wire.TypeFleetSame
	}
	frames.mu.Lock()
	premature := slices.ContainsFunc(frames.frames, isGreetingFrame)
	frames.mu.Unlock()
	if premature {
		t.Fatal("greeting frame arrived while the greeting was blocked")
	}
	releaseNotice()
	unlock()
	if frame := frames.wait(t, isGreetingFrame, time.Second); frame.Type != wire.TypeFleetSnapshot {
		t.Fatalf("expected full fleet snapshot before approval snapshot, got %s", frame.Type)
	}
	if frame := frames.wait(t, isGreetingFrame, time.Second); frame.Type != wire.TypeApprovalSnapshot {
		t.Fatalf("expected approval snapshot after full fleet snapshot, got %s", frame.Type)
	}
	srvTestWait(t, auditing, time.Second, "web connect audit was not reached")
	_ = page.Close()
	srvTestEventually(t, func() bool { return a.hub.WebCount() == 0 }, time.Second, "closed web remained registered")
	select {
	case <-disconnected:
		t.Fatal("notification disconnect ran before greeting finished")
	case first := <-audited:
		t.Fatalf("web audit ran before greeting finished: %s", first)
	case <-time.After(100 * time.Millisecond):
	}
	releaseAudit()
	srvTestWait(t, left, time.Second, "web disconnect did not finish after greeting")
	if first, second := <-audited, <-audited; first != AuditWebConnect || second != AuditWebDisconnect {
		t.Fatalf("web audit order: %s then %s", first, second)
	}
}

// 旧版手机应用（caps 一个都不带）打开在跑的对话，电脑端从入库位置续读过、内存里只有入库之后的条目：
// 首屏、电脑端主动推送、实时增量、往上翻、断线重连都不丢历史、不重取；同看的新网页与未刷新的旧网页仍走库里首屏。page 里的归并规则照旧版应用的 iOS / Android 实现。
func TestConvLegacyAppKeepsHistory(t *testing.T) {
	a, dc := waitProjectionRig(t)
	a.convStore = newMemConvStore()
	seedConvStoreItems(t, a, "s-waits", 300)
	a.cfg.DevAllowNoWebAuth = true
	useTestWebAuthn(a, disabledWebAuthn{})
	router := gin.New()
	router.GET("/v1/web/connect", a.handleWebConnect)
	server := httptest.NewServer(router)
	defer server.Close()

	whole := []string{"item-000150", "item-000300", "reply", "card"}
	var daemonRev atomic.Int64 // 电脑端自己的版本号；发给网页的版本号由 relay 另编
	daemonRev.Store(20)
	var mu sync.Mutex
	unstored := []string{"reply", "card"} // 库里到 300，电脑端内存里从 301 起
	window := func(req wire.ConvSnapshotRequest) wire.ConvSnapshot {
		mu.Lock()
		defer mu.Unlock()
		snap := wire.ConvSnapshot{SessionID: "s-waits", RequestID: req.RequestID, Epoch: "live", Rev: daemonRev.Load(), Tail: req.Tail, Support: wire.ConvSupport{Supported: true}}
		if req.Tail {
			snap.Through = 300
		}
		for i, id := range unstored {
			if seq := int64(301 + i); seq > req.AfterSeq {
				snap.Items = append(snap.Items, wire.ConvItem{ID: id, Seq: seq, Kind: wire.ConvKindText})
			}
		}
		return snap
	}
	fromDaemon := func(kind wire.Type, payload any) {
		if f, err := wire.NewFrame(kind, payload); err == nil {
			a.handleDaemonFrame("m-waits", f, a.hub.DaemonGen("m-waits"))
		}
	}
	var daemonReads atomic.Int32
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case msg := <-dc.send:
				var req wire.ConvSnapshotRequest
				if msg.json.Type == wire.TypeConvSnapshotRequest && msg.json.Decode(&req) == nil {
					daemonReads.Add(1)
					fromDaemon(wire.TypeConvSnapshot, window(req))
				}
			case <-done:
				return
			}
		}
	}()

	type page struct {
		ws      *websocket.Conn
		frames  *daemonFrameLog
		epoch   string
		rev     int64
		items   map[string]bool
		pending string
		older   int64 // 更早一页的游标
		paging  bool
		reloads int
	}
	open := func(p *page, query, requestID string) {
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/web/connect"+query, http.Header{"X-Kite-User": []string{"userA"}})
		mcpCheck.NoError(t, err)
		t.Cleanup(func() { _ = ws.Close() })
		p.ws, p.frames, p.pending, p.paging = ws, startDaemonFrameLog(ws), requestID, false
		mcpCheck.NoError(t, ws.WriteJSON(mustFrame(t, wire.TypeConvWatch, wire.ConvWatch{SessionIDs: []string{"s-waits"}})))
		mcpCheck.NoError(t, ws.WriteJSON(mustFrame(t, wire.TypeConvSnapshotRequest, wire.ConvSnapshotRequest{SessionID: "s-waits", RequestID: requestID, Limit: 200})))
	}
	// next 取下一帧对话内容并按旧版应用的规则归并。
	next := func(p *page) (snap wire.ConvSnapshot, delta wire.ConvDelta) {
		f := p.frames.wait(t, func(f wire.Frame) bool {
			return f.Type == wire.TypeConvSnapshot || f.Type == wire.TypeConvEvent || f.Type == wire.TypeConvSnapshotDenied
		}, 3*time.Second)
		switch f.Type {
		case wire.TypeConvSnapshot:
			mcpCheck.NoError(t, f.Decode(&snap))
			asked := p.pending != "" && snap.RequestID == p.pending
			pushed := p.pending == "" && snap.RequestID == "" && (p.epoch == "" || snap.Epoch != p.epoch || snap.Rev > p.rev)
			if asked {
				p.pending = ""
			}
			if asked && p.paging {
				p.paging = false
				if snap.Epoch != p.epoch || snap.Rev != p.rev {
					p.reloads++
					return snap, delta
				}
				for _, item := range snap.Items {
					p.items[item.ID] = true
				}
				p.older = snap.OlderSeq
			} else if (asked || pushed) && (snap.Epoch != p.epoch || snap.Rev >= p.rev) {
				p.epoch, p.rev, p.items, p.older = snap.Epoch, snap.Rev, map[string]bool{}, snap.OlderSeq
				for _, item := range snap.Items {
					p.items[item.ID] = true
				}
			}
		case wire.TypeConvEvent:
			mcpCheck.NoError(t, f.Decode(&delta))
			switch {
			case p.epoch == "" || delta.Epoch != p.epoch || delta.Rev > p.rev+1:
				p.reloads++
			case delta.Rev == p.rev+1:
				p.items[delta.Item.ID], p.rev = true, delta.Rev
			}
		default:
			t.Fatalf("snapshot denied: %s", f.Payload)
		}
		return snap, delta
	}
	complete := func(p *page, when string) {
		for _, id := range whole {
			if !p.items[id] {
				t.Errorf("%s: %q is gone, page holds %d items", when, id, len(p.items))
				return
			}
		}
	}
	live := func(id string) {
		fromDaemon(wire.TypeConvEvent, wire.ConvDelta{SessionID: "s-waits", Epoch: "live", Rev: daemonRev.Add(1), Op: "upsert", Item: &wire.ConvItem{ID: id, Seq: 4, Kind: wire.ConvKindText}})
	}

	var app, web, staleWeb page
	open(&app, "", "first")
	next(&app)
	complete(&app, "first open")
	if app.older == 0 {
		t.Errorf("first open: no way back to earlier history")
	}
	open(&web, "?caps=conv.stored.v1", "web")
	open(&staleWeb, "?caps=decision-kinds,groups.v1,bots.v1", "stale")
	for _, p := range []*page{&web, &staleWeb} {
		if snap, _ := next(p); !snap.Stored || len(snap.Items) != 200 {
			t.Fatalf("web first page: stored=%t items=%d", snap.Stored, len(snap.Items))
		}
	}

	// 电脑端推的是尾页；版本往前走了、多了一条，应用要换上新窗口且历史还在。
	mu.Lock()
	unstored = append(unstored, "pushed")
	mu.Unlock()
	daemonRev.Add(1)
	fromDaemon(wire.TypeConvSnapshot, window(wire.ConvSnapshotRequest{Tail: true}))
	next(&app)
	complete(&app, "pushed snapshot")
	if !app.items["pushed"] {
		t.Errorf("pushed snapshot: the app kept the old window")
	}
	for _, p := range []*page{&web, &staleWeb} {
		if snap, _ := next(p); !snap.Tail || len(snap.Items) != 3 {
			t.Fatalf("web push: tail=%t items=%d", snap.Tail, len(snap.Items))
		}
	}

	// 电脑端续读后主动推整窗（tail=false，只有续读之后的几条）：旧应用换成含库里历史的整窗，网页收原帧。
	daemonRev.Add(1)
	fromDaemon(wire.TypeConvSnapshot, window(wire.ConvSnapshotRequest{}))
	if snap, _ := next(&app); snap.RequestID != "" || len(snap.Items) != 200 {
		t.Errorf("pushed whole window: id=%q items=%d", snap.RequestID, len(snap.Items))
	}
	complete(&app, "pushed whole window")
	for _, p := range []*page{&web, &staleWeb} {
		if snap, _ := next(p); snap.Tail || len(snap.Items) != 3 {
			t.Fatalf("web whole push: tail=%t items=%d", snap.Tail, len(snap.Items))
		}
	}

	live("reply")
	stored, err := wire.NewFrame(wire.TypeConvEvent, wire.ConvDelta{SessionID: "s-waits", Op: wire.ConvOpStored})
	mcpCheck.NoError(t, err)
	a.broadcastConversation("s-waits", stored) // 入库通知由 relay 自己发
	live("card")
	for delta := (wire.ConvDelta{}); delta.Item == nil || delta.Item.ID != "card"; {
		_, delta = next(&app)
	}
	if app.reloads != 0 {
		t.Errorf("live updates made the app reload %d times", app.reloads)
	}
	for _, p := range []*page{&web, &staleWeb} {
		for _, want := range []string{"upsert", wire.ConvOpStored, "upsert"} {
			if _, delta := next(p); delta.Op != want {
				t.Fatalf("web delta %q, want %q", delta.Op, want)
			}
		}
	}
	if got := daemonReads.Load(); got != 3 { // 旧应用的首屏与两次推送各一次，网页一次都没有
		t.Errorf("daemon reads = %d, want 3", got)
	}

	// 输出还在走时往上翻：拿到库里更早的内容，不重取，也不惊动电脑端。
	time.Sleep(1100 * time.Millisecond) // poll-ok: 等过每连接每对话一秒一次的受理间隔
	if app.older == 0 {
		t.Fatal("nothing to page back to")
	}
	live("reply")
	next(&app)
	app.pending, app.paging = "older", true
	mcpCheck.NoError(t, app.ws.WriteJSON(mustFrame(t, wire.TypeConvSnapshotRequest, wire.ConvSnapshotRequest{SessionID: "s-waits", RequestID: "older", BeforeSeq: app.older, Limit: 200})))
	next(&app)
	if !app.items["item-000001"] || app.older != 0 || app.reloads != 0 || daemonReads.Load() != 3 {
		t.Errorf("paging back: first item=%t older=%d reloads=%d daemon reads=%d", app.items["item-000001"], app.older, app.reloads, daemonReads.Load())
	}

	_ = app.ws.Close()
	app.reloads = 0
	open(&app, "", "again")
	next(&app)
	complete(&app, "reconnect")
	live("reply")
	next(&app)
	if app.reloads != 0 {
		t.Errorf("after reconnect the app reloaded %d times", app.reloads)
	}

	// 电脑离线拿不到整窗：仍用库里的历史回话。
	a.hub.removeDaemon("m-waits", dc)
	var offline page
	open(&offline, "", "offline")
	if snap, _ := next(&offline); !snap.Stored || snap.RequestID != "offline" || len(snap.Items) != 200 {
		t.Fatalf("offline reply: stored=%t id=%q items=%d", snap.Stored, snap.RequestID, len(snap.Items))
	}
}

// 电脑端推尾页时，替旧读法连接的读取合成一次，不占用同账号网页的在途名额，只发给仍在看的连接。
func TestConvLegacyPushSpendsNoUserQuota(t *testing.T) {
	a, dc := waitProjectionRig(t)
	a.convStore = newMemConvStore()
	seedConvStoreItems(t, a, "s-waits", 3)
	watch := func(c *wsConn, ids ...string) {
		a.handleConvWatch(c, mustFrame(t, wire.TypeConvWatch, wire.ConvWatch{SessionIDs: ids}))
	}
	open := func(legacy bool) *wsConn {
		c := fakeWebConn("userA", false)
		c.legacyConv = legacy
		a.hub.addWeb(c)
		watch(c, "s-waits")
		return c
	}
	first, second, gone := open(true), open(true), open(true)
	webs := []*wsConn{open(false), open(false)}
	tail := wire.ConvSnapshot{SessionID: "s-waits", Epoch: "live", Rev: 1, Tail: true, Through: 3, Support: wire.ConvSupport{Supported: true},
		Items: []wire.ConvItem{{ID: "reply", Seq: 4, Kind: wire.ConvKindText}}}
	replyFixtureSnapshot(t, a, "s-waits", mustFrame(t, wire.TypeConvSnapshot, tail))
	read := decodeConvTestRequest(t, nextConvTestFrame(t, dc, wire.TypeConvSnapshotRequest))

	// 那次读取还没回来，网页自己的两个请求照样受理。
	for i, c := range webs {
		a.handleWebCommandCtx("userA", "", "", c, mustFrame(t, wire.TypeConvSnapshotRequest,
			wire.ConvSnapshotRequest{SessionID: "s-waits", RequestID: "web", Tail: true, AfterSeq: int64(i + 1)}))
		nextConvTestFrame(t, dc, wire.TypeConvSnapshotRequest)
	}

	watch(gone)
	tail.RequestID = read.RequestID
	replyFixtureSnapshot(t, a, "s-waits", mustFrame(t, wire.TypeConvSnapshot, tail))
	for _, c := range []*wsConn{first, second} {
		var got wire.ConvSnapshot
		mcpCheck.NoError(t, nextConvTestFrame(t, c, wire.TypeConvSnapshot).Decode(&got))
		if got.RequestID != "" || got.Tail || len(got.Items) != 4 {
			t.Fatalf("pushed window: id=%q tail=%t items=%d", got.RequestID, got.Tail, len(got.Items))
		}
	}
	quiet := time.After(200 * time.Millisecond)
	for {
		select {
		case msg := <-gone.send:
			if msg.json.Type == wire.TypeConvSnapshot {
				t.Fatal("window sent to a page that stopped watching")
			}
		case msg := <-dc.send:
			if msg.json.Type == wire.TypeConvSnapshotRequest {
				t.Fatal("one push read the computer twice")
			}
		case <-quiet:
			return
		}
	}
}
