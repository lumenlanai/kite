package daemon

import (
	"context"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/wire"
)

func TestDSHBusyMessageDeliveredOnceAtTurnEnd(t *testing.T) {
	t.Run("first prompt title", func(t *testing.T) {
		for _, tc := range []struct {
			prompt, title string
			resumed       bool
		}{
			{" @guide.md  Explain  this. ", "Explain this.", false},
			{"先把这一段整理清楚，再检查更长的段落并逐条写出校验结果", "先把这一段整理清楚，", false},
			{"abcdefghijklmnopqrstuvwxyz012345", "abcdefghijklmnopqrstuvwx…", false},
			{"@guide.md", "", false},
			{"resume title", "", true},
		} {
			var titles []string
			session := newACPSession(dshOptions{SessionID: "s-title-fixture", LedgerDir: t.TempDir(), Emit: func(frame wire.Frame) {
				var title wire.SessionAITitle
				if frame.Type == wire.TypeSessionAITitle && frame.Decode(&title) == nil {
					if title.Explicit {
						t.Error("first prompt title must be replaceable")
					}
					titles = append(titles, title.Title)
				}
			}, Log: zap.NewNop()})
			session.resumed = tc.resumed
			for _, text := range []string{tc.prompt, "Second prompt"} {
				if err := session.openTurnLocked(&deliveryItem{cmd: wire.TermDeliver{Text: text}}); err != nil {
					t.Fatal(err)
				}
				session.closeTurnLocked("done", "")
			}
			if tc.title == "" && len(titles) != 0 || tc.title != "" && !slices.Equal(titles, []string{tc.title}) {
				t.Fatalf("%q: emitted titles %v, want %q", tc.prompt, titles, tc.title)
			}
		}
	})
	logCore, logs := observer.New(zap.InfoLevel)
	s := newACPSession(dshOptions{SessionID: "s-dsh-busy", LedgerDir: filepath.Join(t.TempDir(), "ledger"), Emit: func(wire.Frame) {}, Log: zap.New(logCore)})
	s.state = dshRunning
	core := s.deliveryCoreLocked()
	var prompts []string
	// Substitute only the ACP transport callback: admission, queue and durable
	// receipt transitions remain the production DSH delivery core.
	core.start = func(item *deliveryItem) { prompts = append(prompts, item.cmd.Text); core.written(item) }
	cmd := wire.TermDeliver{SessionID: s.id, DeliveryID: "busy-delivery", Text: "one busy message", Source: "mcp", Generation: "next-generation"}
	result := core.accept(cmd)
	if result.Outcome != wire.DeliverWaiting || result.Reason != wire.WaitTurn || len(prompts) != 0 {
		t.Fatalf("busy prompt was sent: %+v prompts=%v", result, prompts)
	}
	s.state = dshIdle
	core.pump()
	core.pump()
	if len(prompts) != 1 || prompts[0] != cmd.Text {
		t.Fatalf("turn-end prompt calls=%v", prompts)
	}
	item := s.inflight
	if item == nil || !core.finish(item, wire.DeliverDelivered, "", true, true) {
		t.Fatal("missing native completion settlement")
	}
	s.inflight = nil
	core.pump()
	if result = core.accept(cmd); result.Outcome != wire.DeliverDelivered || len(prompts) != 1 {
		t.Fatalf("replay resent busy message: %+v prompts=%v", result, prompts)
	}

	// rc6 P57: the agent closing its stdout ends the session; the read-loop return and the
	// first effective close both carry enough fields to tell which path closed it.
	s.handshakeAt = s.clock.Now()
	inR, inW := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, inR) }()
	s.peer = acp.NewPeer(inW, strings.NewReader(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"other"}}`+"\n"), nil, s.handleNotification)
	go s.watchPeer()
	s.serveACP(context.Background())
	served := logs.FilterMessage("DSH ACP 读循环返回").All()
	if len(served) != 1 || served[0].ContextMap()["result"] != "eof" || !slices.Equal(s.peerRecentMethods(), []string{"session/update"}) {
		t.Fatalf("read-loop return log=%+v recent=%v", served, s.peerRecentMethods())
	}
	closes := logs.FilterMessage("DSH 会话关闭").All()
	if len(closes) != 1 {
		t.Fatalf("close diagnostics=%+v", closes)
	}
	fields := closes[0].ContextMap()
	for _, key := range []string{"session", "via", "code", "message", "cause", "state", "inflight", "sinceHandshakeMs"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("close diagnostic misses %s: %+v", key, fields)
		}
	}
	if via := fields["via"]; via != dshCloseViaPeerDone && via != dshCloseViaDisconnect {
		t.Fatalf("close path=%v", via)
	}
	if fields["state"] != "idle" || fields["sinceHandshakeMs"].(int64) < 0 {
		t.Fatalf("close state fields=%+v", fields)
	}
	// The process-exit line names env vars and argv flags only; values never reach the log.
	if got := dshArgvShape([]string{"/opt/node/bin/node", "/opt/dsh/dsh.js", "--profile", "acp", "--patch=/tmp/p.json"}); !slices.Equal(got, []string{"node", "<value>", "--profile", "<value>", "--patch"}) {
		t.Fatalf("argv shape=%v", got)
	}
	if got := envVarNames([]string{"PWD=/w", "DEEPSEEK_API_KEY=placeholder", "PWD=/w"}); !slices.Equal(got, []string{"DEEPSEEK_API_KEY", "PWD"}) {
		t.Fatalf("env names=%v", got)
	}
}
