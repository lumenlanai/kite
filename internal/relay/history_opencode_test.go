package relay

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func TestReadConversationOpenCode(t *testing.T) {
	p := convproj.New(convproj.Options{SessionID: "s-oc-read", Vendor: convproj.VendorOpenCode, Version: "2.0.32"})
	raw, err := os.ReadFile("../convproj/testdata/opencode/oc-a-tui-export.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = p.ReplayOpenCodeExport(raw); err != nil {
		t.Fatal(err)
	}
	snap := p.Snapshot(wire.ConvSnapshotRequest{Limit: 1000})
	a := newTestApp()
	dc := seedOwnedMachine(a, "u-oc-read", "m-oc-read", "s-oc-read")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type response struct {
		v   any
		err error
	}
	out := make(chan response, 1)
	for _, tc := range []struct {
		args  string
		check func(wire.ConversationRead) bool
	}{
		{`{"sessionId":"s-oc-read"}`, func(read wire.ConversationRead) bool { // Web and MCP share one shape
			return read.Support != nil && read.Support.Supported && read.Support.Vendor == "opencode" && reflect.DeepEqual(read.Items, snap.Items)
		}},
		// An explicit afterSeq=0 on a live session reaches the daemon's projection and reads from the start.
		{`{"sessionId":"s-oc-read","afterSeq":0,"limit":2}`, func(read wire.ConversationRead) bool {
			return len(snap.Items) > 2 && len(read.Items) == 2 && read.Items[0].Seq <= snap.Items[0].Seq && read.Items[1].ID != snap.Items[len(snap.Items)-1].ID
		}},
	} {
		args, err := decodeSessionToolArgs(json.RawMessage(tc.args))
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			v, e := a.navToolRead(ctx, "u-oc-read", args)
			out <- response{v, e}
		}()
		select {
		case message := <-dc.send:
			var req wire.ConvSnapshotRequest
			if message.json.Decode(&req) != nil {
				t.Fatal("missing snapshot request")
			}
			page := snap
			if args.AfterSeqSet {
				page = p.Snapshot(req)
			}
			page.RequestID = req.RequestID
			a.replyConversationSnapshot(req.SessionID, req.RequestID, mustFrame(t, wire.TypeConvSnapshot, page))
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case r := <-out:
			if read, ok := r.v.(wire.ConversationRead); r.err != nil || !ok || !tc.check(read) {
				t.Fatalf("%s: %+v err=%v", tc.args, r.v, r.err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
