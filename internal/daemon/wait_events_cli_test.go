package daemon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/daemon/daemontest/assertions"
)

func TestBriefWaitEventsKeepsSubmissionRef(t *testing.T) {
	var events []any
	if err := json.Unmarshal([]byte(`[
		{"kind":"submission.requested","detail":{"submissionId":"sb_123","submissionVersion":1,"laneKey":"J","kind":"report","summary":"Ready","body":"Long body"}},
		{"kind":"submission.requested","detail":{"summary":"Old event"}}
	]`), &events); err != nil {
		t.Fatal(err)
	}
	brief := briefWaitEvents(events)
	if len(brief) != 2 {
		t.Fatalf("brief: %#v", brief)
	}
	for key, want := range map[string]any{
		"kind": "submission.requested", "submissionId": "sb_123", "submissionVersion": float64(1),
		"laneKey": "J", "submissionKind": "report", "summary": "Ready",
	} {
		if brief[0][key] != want {
			t.Errorf("%s = %v, want %v", key, brief[0][key], want)
		}
	}
	if _, ok := brief[0]["body"]; ok {
		t.Fatal("body appeared in brief output")
	}
	for _, key := range []string{"submissionId", "submissionVersion", "laneKey", "submissionKind"} {
		if _, ok := brief[1][key]; ok {
			t.Errorf("old event unexpectedly has %s", key)
		}
	}
}

func TestRunWaitEventsUsesCanonicalTool(t *testing.T) {
	socket, dir, err := mcpSocketPath()
	assertions.Want(t, err == nil, "socket path: %v", err)
	defer os.RemoveAll(dir)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	assertions.Want(t, err == nil, "listen: %v", err)
	defer listener.Close()
	deadline := time.Now().Add(5 * time.Second)
	_ = listener.SetDeadline(deadline)
	var stdout bytes.Buffer
	exit := make(chan int, 1)
	go func() {
		exit <- runWaitEvents([]string{"--socket", socket, "--session", "s-fixture", "--cursor", "c1", "--timeout", "5s"}, &stdout, io.Discard)
	}()
	conn, err := listener.AcceptUnix()
	assertions.Want(t, err == nil, "accept: %v", err)
	defer conn.Close()
	_ = conn.SetDeadline(deadline)
	frames := bufio.NewScanner(conn)
	for _, want := range []string{`"sessionId":"s-fixture"`, "initialize", "notifications/initialized", `"name":"kite_wait_events"`} {
		assertions.Want(t, frames.Scan() && strings.Contains(frames.Text(), want), "expected %q in socket frame: %s (%v)", want, frames.Text(), frames.Err())
	}
	_, err = io.WriteString(conn, `{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"{\"cursor\":\"c2\",\"events\":[{\"kind\":\"action.user_update\"},{\"kind\":\"session.ended\"}]}"}]}}`+"\n")
	assertions.Want(t, err == nil, "respond: %v", err)
	assertions.Want(t, <-exit == waitExitEvent, "wait-events failed: %s", &stdout)
	var result struct{ Cursor, Next string }
	assertions.Want(t, json.Unmarshal(stdout.Bytes(), &result) == nil && result.Cursor == "c2", "unexpected event result: %s", &stdout)
	assertions.Want(t, strings.Contains(result.Next, "kite_list_action_todos") && strings.Contains(result.Next, "kite_get_action_resume_pack") &&
		strings.Contains(result.Next, "kite_read_session_screen") && strings.HasSuffix(result.Next, "--cursor c2"), "unexpected next: %q", result.Next)
}
