package relay

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestSessionSubtasksSummary(t *testing.T) {
	a := newTestApp()
	dc := seedOwnedMachine(a, "u-subtask", "m-subtask", "s-subtask")
	summary := wire.ConvSubtaskSummary{SessionID: "s-subtask", Running: 2, Done: 1, Failed: 1, Stopped: 3, LongestRunningSince: 1000}
	send := func() { a.handleDaemonFrame("m-subtask", mustFrame(t, wire.TypeConvSubtasks, summary)) }
	fields := func() map[string]any {
		sess, _ := a.sessions.Get("s-subtask")
		view := a.sessionToolViewOf(sess, sessionPendingIndex{})
		raw, err := json.Marshal(view)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err = json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	send()
	if _, ok := fields()["subtasks"]; ok {
		t.Fatal("old daemon must omit subtasks key")
	}
	dc.convSubtaskCap = true
	send()
	sess, _ := a.sessions.Get("s-subtask")
	view := a.sessionSubtasksOf(sess, time.UnixMilli(6000))
	if view == nil || view.Running != 2 || view.Done != 1 || view.Failed != 1 || view.Stopped != 3 || view.LongestRunningMs != 5000 {
		t.Fatalf("summary=%+v", view)
	}
	if _, ok := fields()["subtasks"]; !ok {
		t.Fatal("capable daemon's summary missing from MCP view")
	}
	if _, _, err := a.sessions.DoneDurable("s-subtask", "", true); err != nil {
		t.Fatal(err)
	}
	sess, _ = a.sessions.Get("s-subtask")
	view = a.sessionSubtasksOf(sess, time.UnixMilli(7000))
	if view.Running != 0 || view.Stopped != 5 || view.LongestRunningMs != 0 {
		t.Fatalf("S4 terminal summary=%+v", view)
	}
	// A late running summary cannot revive children of an ended parent.
	send()
	sess, _ = a.sessions.Get("s-subtask")
	if sess.SubtaskSummary.Running != 0 || sess.SubtaskSummary.Stopped != 5 {
		t.Fatalf("late summary=%+v", sess.SubtaskSummary)
	}
	dc.convSubtaskCap = false
	if _, ok := fields()["subtasks"]; ok {
		t.Fatal("reconnected old daemon exposes stale summary")
	}
}

func TestReadConversationSubtask(t *testing.T) {
	raw, err := os.ReadFile("../../wire/testdata/conv_subtask.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Items []wire.ConvItem `json:"items"`
	}
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	a := newTestApp()
	dc := seedOwnedMachine(a, "u-subtask-read", "m-subtask-read", "s-subtask-read")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan any, 1)
	errors := make(chan error, 1)
	go func() {
		v, e := a.navToolRead(ctx, "u-subtask-read", sessionToolArgs{SessionID: "s-subtask-read"})
		if e != nil {
			errors <- e
			return
		}
		result <- v
	}()
	select {
	case message := <-dc.send:
		var request wire.ConvSnapshotRequest
		if message.json.Decode(&request) != nil {
			t.Fatal("snapshot request decode")
		}
		snapshot := wire.ConvSnapshot{SessionID: request.SessionID, RequestID: request.RequestID, Support: wire.ConvSupport{Vendor: "claude-code", Supported: true}, Items: fixture.Items, LastSeq: 4}
		a.replyConversationSnapshot(request.SessionID, request.RequestID, mustFrame(t, wire.TypeConvSnapshot, snapshot))
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case v := <-result:
		read, ok := v.(wire.ConversationRead)
		if !ok || !reflect.DeepEqual(read.Items, fixture.Items) {
			t.Fatalf("MCP dropped subtask fields: %+v", v)
		}
	case e := <-errors:
		t.Fatal(e)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// 带 subtaskId：同一条通道读子任务自己的过程（不是主对话的窗口）。
	dc.convSubtaskProcessCap = true
	go func() {
		v, e := a.navToolRead(ctx, "u-subtask-read", sessionToolArgs{SessionID: "s-subtask-read", SubtaskID: fixture.Items[0].ID})
		if e != nil {
			errors <- e
			return
		}
		result <- v
	}()
	var forwarded wire.ConvSubtaskRequest
	if m := <-dc.send; m.json.Type != wire.TypeConvSubtaskRequest || m.json.Decode(&forwarded) != nil || forwarded.ActionID != fixture.Items[0].ID {
		t.Fatalf("subtask request not forwarded: %+v", m.json)
	}
	a.handleDaemonFrame("m-subtask-read", mustFrame(t, wire.TypeConvSubtaskProcess, wire.ConvSubtaskProcess{SessionID: "s-subtask-read", RequestID: forwarded.RequestID, ActionID: forwarded.ActionID, OK: true, Items: fixture.Items[:1], LastSeq: 1}))
	select {
	case v := <-result:
		if got, ok := v.(wire.ConversationSubtaskRead); !ok || got.SubtaskID != fixture.Items[0].ID || got.Source != "live" || len(got.Items) != 1 {
			t.Fatalf("subtask process read: %+v", v)
		}
	case e := <-errors:
		t.Fatal(e)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// 子任务过程的回包只还给发起请求的那一方；对话不在进行直接回 ended 不转发，旧 daemon 回 outdated；MCP 的错误码按 映射。
func TestConvSubtaskProcessRoutesToRequester(t *testing.T) {
	a := newTestApp()
	dc := seedOwnedMachine(a, "u-st", "m-st", "s-st")
	web, other := fakeWebConn("u-st", false), fakeWebConn("u-st", false)
	req := wire.ConvSubtaskRequest{SessionID: "s-st", RequestID: "client-1", ActionID: "s-st:a1"}
	reasonOf := func(c *wsConn) string {
		var r wire.ConvSubtaskProcess
		select {
		case m := <-c.send:
			if m.json.Type != wire.TypeConvSubtaskProcess || m.json.Decode(&r) != nil || r.OK {
				t.Fatalf("frame %+v", m.json)
			}
		default:
			t.Fatal("no reply")
		}
		return r.Reason
	}
	a.requestConversationSubtask("u-st", web, req)
	if got := reasonOf(web); got != wire.ConvSubtaskProcessOutdated || len(dc.send) != 0 {
		t.Fatalf("daemon without the capability: %q forwarded=%d", got, len(dc.send))
	}
	dc.convSubtaskProcessCap = true
	a.requestConversationSubtask("u-st", web, req)
	var fwd wire.ConvSubtaskRequest
	if m := <-dc.send; m.json.Decode(&fwd) != nil || fwd.RequestID == "" || fwd.RequestID == "client-1" || fwd.ActionID != req.ActionID {
		t.Fatalf("forwarded %+v", fwd)
	}
	a.handleDaemonFrame("m-st", mustFrame(t, wire.TypeConvSubtaskProcess, wire.ConvSubtaskProcess{SessionID: "s-st", RequestID: fwd.RequestID, ActionID: fwd.ActionID, OK: true}))
	var got wire.ConvSubtaskProcess
	if m := <-web.send; m.json.Decode(&got) != nil || got.RequestID != "client-1" || !got.OK {
		t.Fatalf("requester got %+v", got)
	}
	if len(other.send) != 0 {
		t.Fatal("reply leaked to another connection")
	}
	read := func(reason string) error {
		done := make(chan error, 1)
		go func() {
			_, err := a.navToolRead(context.Background(), "u-st", sessionToolArgs{SessionID: "s-st", SubtaskID: "s-st:a1"})
			done <- err
		}()
		if reason != "" {
			var f wire.ConvSubtaskRequest
			if m := <-dc.send; m.json.Decode(&f) != nil {
				t.Fatal("decode")
			}
			a.handleDaemonFrame("m-st", mustFrame(t, wire.TypeConvSubtaskProcess, wire.ConvSubtaskProcess{SessionID: "s-st", RequestID: f.RequestID, ActionID: f.ActionID, Reason: reason}))
		}
		return <-done
	}
	for reason, code := range map[string]string{wire.ConvSubtaskProcessNotFound: "subtask_not_found", wire.ConvSubtaskProcessUnavailable: "subtask_unavailable", "brand_new": "subtask_unavailable"} {
		if err := read(reason); err == nil || err.Error() != code {
			t.Fatalf("%s → %v", reason, err)
		}
	}
	dc.convSubtaskProcessCap = false
	if err := read(""); err == nil || err.Error() != "machine_outdated" {
		t.Fatalf("old daemon → %v", err)
	}
	if _, _, err := a.sessions.DoneDurable("s-st", "", true); err != nil {
		t.Fatal(err)
	}
	dc.convSubtaskProcessCap = true
	a.requestConversationSubtask("u-st", web, req)
	if got := reasonOf(web); got != wire.ConvSubtaskProcessEnded || len(dc.send) != 0 {
		t.Fatalf("ended conversation: %q forwarded=%d", got, len(dc.send))
	}
	if err := read(""); err == nil || err.Error() != "session_not_running" {
		t.Fatalf("ended → %v", err)
	}
}
