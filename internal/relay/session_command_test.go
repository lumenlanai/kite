package relay

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestSessionCommandRoutesWithSendPermission(t *testing.T) {
	a := newTestApp()
	const owner, machine, sid = "userA", "m-command", "s-command"
	dc := seedOwnedMachine(a, owner, machine, "")
	web := fakeWebConn(owner, false)
	other := fakeWebConn(owner, false)
	a.hub.addWeb(web)
	a.hub.addWeb(other)
	start := wire.SessionStarted{SessionID: sid, MachineID: machine, Agent: "deepseek", Workspace: "~/work", Transport: wire.SessionTransportACP}
	storeStart := func() {
		t.Helper()
		if err := a.sessions.start(start, ""); err != nil {
			t.Fatal(err)
		}
	}
	const args = `"a b"  c `
	request := wire.SessionCommandRequest{ReqID: "web-command", SessionID: sid, Text: "/mcp " + args}
	webCommand := func(actor string, conn *wsConn, req wire.SessionCommandRequest) {
		t.Helper()
		a.handleWebCommandCtx(actor, "", "", conn, mustFrame(t, wire.TypeSessionCommandRequest, req))
	}
	readWeb := func(wantState, wantReason string) wire.SessionCommandResponse {
		t.Helper()
		var got wire.SessionCommandResponse
		select {
		case f := <-web.send:
			if f.json.Type != wire.TypeSessionCommandResponse || f.json.Decode(&got) != nil || got.State != wantState || got.Reason != wantReason {
				t.Fatalf("web reply = %+v, want %s/%s", got, wantState, wantReason)
			}
		default:
			t.Fatal("no web reply")
		}
		return got
	}
	tool := func(ctx context.Context) ([]byte, error) {
		raw, _ := json.Marshal(map[string]string{"sessionId": sid, "text": request.Text})
		result, err := a.sessionToolRead(ctx, owner, sessiontools.RunCommand, raw)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	}
	storeStart()
	webCommand(owner, web, request)
	readWeb("unavailable", "not_supported")
	if got, err := tool(t.Context()); err != nil || !strings.Contains(string(got), `"reason":"not_supported"`) || len(dc.send) != 0 {
		t.Fatalf("old daemon tool response = %s, %v", got, err)
	}
	commands := []wire.ConvCommand{{Name: "mcp", ArgsHint: "server_name"}}
	start.RuntimeOptions = &wire.RuntimeOptions{Source: "startup", At: time.Now(), Commands: commands}
	storeStart()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	toolDone := make(chan string, 1)
	go func() {
		got, err := tool(ctx)
		if err != nil {
			toolDone <- err.Error()
			return
		}
		toolDone <- string(got)
	}()
	reply := func(wantID string) {
		t.Helper()
		select {
		case f := <-dc.send:
			var req wire.SessionCommandRequest
			if f.json.Type != wire.TypeSessionCommandRequest || f.json.Decode(&req) != nil || req.Text != request.Text ||
				req.MachineID != machine || req.SessionID != sid || req.ReqID == "" || (wantID != "" && req.ReqID != wantID) {
				t.Fatalf("daemon request = %+v", req)
			}
			a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionCommandResponse, wire.SessionCommandResponse{
				ReqID: req.ReqID, SessionID: sid, State: "ok", Command: "mcp", Args: args,
			}))
		case <-ctx.Done():
			t.Fatal("no daemon command")
		}
	}
	reply("")
	gotTool := <-toolDone
	var toolResponse wire.SessionCommandResponse
	if err := json.Unmarshal([]byte(gotTool), &toolResponse); err != nil || toolResponse.State != "ok" ||
		toolResponse.Args != args || strings.Contains(gotTool, `"reqId"`) {
		t.Fatalf("MCP command response = %s", gotTool)
	}

	webCommand("userB", other, request)
	if len(dc.send) != 0 || len(other.send) != 0 {
		t.Fatal("unauthorized command reached the daemon or got an answer")
	}
	unknown := request
	unknown.Text = "/foo"
	webCommand(owner, web, unknown)
	if got := readWeb("unknown_command", ""); !slices.Equal(got.Commands, commands) || len(dc.send) != 0 {
		t.Fatalf("unknown command did not return capabilities inline: %+v", got)
	}
	webCommand(owner, web, request)
	reply(request.ReqID)
	if got := readWeb("ok", ""); got.Args != args || len(other.send) != 0 {
		t.Fatalf("command result was not directed to the originating tab: %+v", got)
	}
	entries := a.audit.Query(AuditQuery{Kind: "session.command", Limit: 20})
	if len(entries) == 0 || strings.Contains(entries[len(entries)-1].Target, args) || entries[len(entries)-1].Target != "mcp" {
		t.Fatalf("command audit must contain the command name only: %+v", entries)
	}

	if _, err := a.sessions.SetRuntimeOptions(sid, wire.RuntimeOptions{At: time.Now(), Source: "user_switch", Effort: "high"}); err != nil {
		t.Fatal(err)
	}
	old, _ := a.sessions.Get(sid)
	events, err := a.sessions.repo.LoadEvents(sid, 0, 100)
	if err != nil || len(events) == 0 {
		t.Fatalf("runtime options event was not stored: %v", err)
	}
	saved, err := json.Marshal(events[len(events)-1].Frame)
	if options := decodeRuntimeOptionsSnapshot(saved, sid, start.Agent); err != nil || options == nil || !slices.Equal(options.Commands, commands) {
		t.Fatalf("runtime command capabilities lost on readback: %s, %v", saved, err)
	}
	start.RuntimeOptions = nil
	storeStart()
	webCommand(owner, web, request)
	readWeb("unavailable", "not_supported")
	if !slices.Equal(sessionCommandSupport(old), commands) || len(dc.send) != 0 {
		t.Fatal("legacy resume changed the old snapshot or contacted the daemon")
	}
}
