package relay

import (
	"context"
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
	go func() {
		v, e := a.navToolRead(ctx, "u-oc-read", sessionToolArgs{SessionID: "s-oc-read"})
		out <- response{v, e}
	}()
	select {
	case message := <-dc.send:
		var req wire.ConvSnapshotRequest
		if message.json.Decode(&req) != nil {
			t.Fatal("missing snapshot request")
		}
		snap.RequestID = req.RequestID
		a.replyConversationSnapshot(req.SessionID, req.RequestID, mustFrame(t, wire.TypeConvSnapshot, snap))
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case r := <-out:
		if r.err != nil {
			t.Fatal(r.err)
		}
		read, ok := r.v.(wire.ConversationRead)
		if !ok || read.Support == nil || !read.Support.Supported || read.Support.Vendor != "opencode" || !reflect.DeepEqual(read.Items, snap.Items) {
			t.Fatalf("Web/MCP shape diverged: %+v", r.v)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
