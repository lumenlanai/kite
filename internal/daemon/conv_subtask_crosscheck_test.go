package daemon

import (
	"os"
	"reflect"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/wire"
)

func TestSubtaskBackgroundOnlyCrossChecks(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	p := convproj.New(convproj.Options{SessionID: "s-hook-child", Vendor: convproj.VendorClaude})
	raw, err := os.ReadFile("../convproj/testdata/subtask/claude-completed.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	p.FeedBatchNoDefer(subtaskLines(raw), time.Now().UnixMilli())
	sup := &ProcSupervisor{log: zap.New(core), sessions: map[string]adapter.Session{}}
	sup.sessions["s-hook-child"] = &ptySession{convVendor: convproj.VendorClaude, convProj: p}
	before := p.Snapshot(wire.ConvSnapshotRequest{Limit: 1000})
	link := &RelayLink{sup: sup}
	link.stashTUIEventBody("s-hook-child", "token", "event", tuiEventBody{Background: []wire.BackgroundTask{{Type: "local_agent", Status: "running"}}})
	if logs.Len() != 1 {
		t.Fatalf("terminal native child mismatch warnings=%d", logs.Len())
	}
	if after := p.Snapshot(wire.ConvSnapshotRequest{Limit: 1000}); !reflect.DeepEqual(after, before) {
		t.Fatal("Stop hook changed authoritative native child state")
	}
	for _, task := range []wire.BackgroundTask{{Type: "local_bash", Status: "running"}, {Type: "local_agent", Status: "completed"}} {
		link.stashTUIEventBody("s-hook-child", "token", "event2", tuiEventBody{Background: []wire.BackgroundTask{task}})
	}
	if logs.Len() != 1 {
		t.Fatal("background commands or terminal hooks treated as running children")
	}
}
