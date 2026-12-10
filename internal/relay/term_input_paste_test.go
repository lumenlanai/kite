package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestDirectTerminalPasteRouting(t *testing.T) {
	const owner, machine, sid, batch = "alice", "m-paste", "s-paste", "batch-paste"
	const text = "前文\n后文"
	for _, vendor := range []string{"qwen-code", "unregistered-sample"} {
		t.Run(vendor, func(t *testing.T) {
			app := newTestApp()
			conn := seedOwnedMachine(app, owner, machine, "")
			conn.termPasteCap, conn.termInputReceiptCap = true, true
			seedTUISession(t, app, machine, sid, vendor)
			app.handleDaemonFrame(machine, mustFrame(t, wire.TypeTermQuestions, wire.TermQuestions{SessionID: sid, BatchID: batch, Count: 1, Mode: "answer"}))
			collectDaemonFrames(conn)
			result := make(chan error, 1)
			go func() {
				raw, _ := json.Marshal(sessionToolArgs{SessionID: sid, BatchID: batch, Text: text, Submit: true, Key: "paste-fixture-mcp"})
				_, err := app.agentToolCall(context.Background(), agentCredential{Owner: owner, Scopes: []string{"sessions.write"}}, sessiontools.Input, raw)
				result <- err
			}()
			select {
			case msg := <-conn.send:
				var input wire.TermInput
				if msg.json.Type != wire.TypeTermInput || msg.json.Decode(&input) != nil ||
					!input.Paste || !input.Submit || input.RequestID == "" ||
					input.DataB64 != base64.StdEncoding.EncodeToString([]byte(text)) {
					t.Fatalf("unexpected paste frame: %+v", msg.json)
				}
				dispatchDaemonFixtureFrame(t, app, machine, conn, mustFrame(t, wire.TypeTermInputResult, wire.TermInputResult{
					SessionID: sid, RequestID: input.RequestID, Result: "failed", Reason: "paste_unavailable",
				}))
			case err := <-result:
				t.Fatalf("tool returned before a paste frame: %v", err)
			case <-time.After(time.Second):
				t.Fatal("no direct paste frame")
			}
			select {
			case err := <-result:
				if err == nil || err.Error() != "paste_unavailable" || len(collectDaemonFrames(conn)) != 0 {
					t.Fatalf("tool rejection or follow-up frames were wrong: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("tool did not return daemon rejection")
			}
		})
	}
	app := newTestApp()
	legacy := seedOwnedMachine(app, owner, machine, "")
	seedTUISession(t, app, machine, sid, "claude-code")
	web := fakeWebConn(owner, false)
	app.handleWebCommandCtx(owner, "", "", web, mustFrame(t, wire.TypeTermInput, wire.TermInput{
		SessionID: sid, Paste: true, DataB64: base64.StdEncoding.EncodeToString([]byte(text)),
	}))
	frames := collectDaemonFrames(legacy)
	var got wire.TermInput
	want := base64.StdEncoding.EncodeToString([]byte("\x1b[200~前文\n后文\x1b[201~"))
	if len(frames) != 1 || frames[0].Decode(&got) != nil || got.Paste || got.Submit || got.DataB64 != want {
		t.Fatalf("legacy paste: %+v", frames)
	}
}
