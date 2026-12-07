package relay

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestReadConversationNativeHistoryStateMatchesWeb(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		t.Run(map[bool]string{false: "replayed", true: "unavailable"}[unavailable], func(t *testing.T) {
			a := newTestApp()
			dc := seedOwnedMachine(a, "u-native", "m-native", "s-native")
			snapshot := wire.ConvSnapshot{SessionID: "s-native", Support: wire.ConvSupport{Vendor: "codex", Supported: true}, Items: []wire.ConvItem{}}
			if unavailable {
				snapshot.Support.Reason = wire.ConvReasonNativeHistoryUnavailable
			} else {
				snapshot.Items = []wire.ConvItem{{ID: "s-native:old-user", Seq: 1, Kind: wire.ConvKindUser, Text: "原生问题"}, {ID: "s-native:old-answer", Seq: 2, Kind: wire.ConvKindText, Text: "原生回答"}}
				snapshot.LastSeq = 2
			}
			type result struct {
				value any
				err   error
			}
			resultCh := make(chan result, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			go func() {
				value, err := a.navToolRead(ctx, "u-native", sessionToolArgs{SessionID: "s-native"})
				resultCh <- result{value, err}
			}()
			select {
			case message := <-dc.send:
				var req wire.ConvSnapshotRequest
				if message.json.Type != wire.TypeConvSnapshotRequest || message.json.Decode(&req) != nil {
					t.Fatalf("missing shared snapshot request: %+v", message.json)
				}
				snapshot.RequestID = req.RequestID
				a.replyConversationSnapshot(req.SessionID, req.RequestID, mustFrame(t, wire.TypeConvSnapshot, snapshot))
			case <-ctx.Done():
				t.Fatal("snapshot request not routed")
			}
			select {
			case result := <-resultCh:
				if result.err != nil {
					t.Fatal(result.err)
				}
				read, ok := result.value.(wire.ConversationRead)
				if !ok || read.Support == nil || !reflect.DeepEqual(*read.Support, snapshot.Support) || !reflect.DeepEqual(read.Items, snapshot.Items) {
					t.Fatalf("MCP lost Web snapshot history/state: %+v", result.value)
				}
			case <-ctx.Done():
				t.Fatal("MCP snapshot read timed out")
			}
		})
	}
}
