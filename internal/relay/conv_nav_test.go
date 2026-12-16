package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestReadConversationStoredMatchesPage(t *testing.T) {
	a, dc := waitProjectionRig(t)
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
		a.replyConversationSnapshot("s-waits", sent.RequestID, mustFrame(t, wire.TypeConvSnapshot, tail))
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
	page, stored, code := a.readConversation(t.Context(), "userA", req)
	if !stored || code != "" || len(page.Items) != 4 {
		t.Fatalf("stored page: stored=%t, code=%q, items=%d", stored, code, len(page.Items))
	}
	// afterSeq=0 reads forward from the start; only a request without the cursor gets the newest page.
	var fromStart wire.ConvSnapshotRequest
	if err := json.Unmarshal([]byte(`{"sessionId":"s-waits","afterSeq":0,"limit":4}`), &fromStart); err != nil {
		t.Fatal(err)
	}
	if head, _, _ := a.readConversation(t.Context(), "userA", fromStart); len(head.Items) != 4 || head.Items[0].Seq != 1 || !head.More {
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
}

func TestConvFlightKeyNavFields(t *testing.T) {
	base := wire.ConvSnapshotRequest{SessionID: "s"}
	cases := []wire.ConvSnapshotRequest{{SessionID: "s", AroundSeq: 4}, {SessionID: "s", IndexOnly: true}, {SessionID: "s", Index: true}, {SessionID: "s", IndexSinceSeq: 3}}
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
	a.requestConversationSnapshot("m-waits", w1, wire.ConvSnapshotRequest{SessionID: "s-waits", RequestID: "window"})
	a.requestConversationSnapshot("m-waits", w2, wire.ConvSnapshotRequest{SessionID: "s-waits", RequestID: "delta", Epoch: "epoch-waits", SinceRev: first.Rev})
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
		a.replyConversationSnapshot(req.SessionID, req.RequestID, mustFrame(t, wire.TypeConvSnapshot, snap))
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
	a.serveRecordSnapshot(waiter, req)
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
			a.replyConversationSnapshot(sent.SessionID, sent.RequestID, mustFrame(t, wire.TypeConvSnapshot, snap))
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
			a.requestConversationSnapshot(machine, waiter, request)
			second := request
			second.RequestID = "client-2"
			a.requestConversationSnapshot(machine, waiter, second)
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
				flight.until = flight.until.Add(-tc.age)
			}
			a.convRequests.mu.Unlock()
			if flight == nil {
				t.Fatal("missing snapshot flight")
			}
			if tc.sweep {
				other := wire.ConvSnapshotRequest{SessionID: session, RequestID: "other", Limit: 30}
				a.requestConversationSnapshot(machine, newMCPConvWaiter(actor), other)
				select {
				case <-dc.send:
				case <-time.After(time.Second):
					t.Fatal("missing daemon request for the later window")
				}
			} else {
				// The reply arrives through the daemon read loop's conversation ingress.
				response := wire.ConvSnapshot{SessionID: session, RequestID: sent.RequestID, Epoch: "e-nav", Rev: 1, Support: wire.ConvSupport{Supported: true}, Items: []wire.ConvItem{}}
				a.enqueueConvIngress(machine, session, mustFrame(t, wire.TypeConvSnapshot, response))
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
				a.replyConversationSnapshot(req.SessionID, req.RequestID, mustFrame(t, wire.TypeConvSnapshot, snap))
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
		a.replyConversationSnapshot(req.SessionID, req.RequestID, mustFrame(t, wire.TypeConvSnapshot, snap))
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
