package daemon

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestTermInputPasteIntentUsesCurrentMode(t *testing.T) {
	for _, variant := range []struct{ on, submit bool }{{}, {submit: true}, {on: true}, {on: true, submit: true}} {
		on, submit := variant.on, variant.submit
		for _, text := range []string{"中国", "第一行\n第二行", "前\t后"} {
			t.Run(fmt.Sprintf("mode=%v/submit=%v/%q", on, submit, text), func(t *testing.T) {
				receipts := make(chan wire.TermInputResult, 1)
				p := NewProcSupervisor(context.Background(), &Config{}, func(frame wire.Frame) {
					var got wire.TermInputResult
					if frame.Type == wire.TypeTermInputResult && frame.Decode(&got) == nil {
						receipts <- got
					}
				}, nil, zap.NewNop())
				backend := &promptWriteRecorder{}
				const sid = "paste-test"
				ps := newPTYSession(p, sid, ttySpec{promptEnterSettle: time.Nanosecond}, "", backend, 100, 30)
				t.Cleanup(func() { closeFixtureEmulator(ps) })
				p.sessions[sid] = ps
				if on {
					ps.modes.scan([]byte("\x1b[?2004h"))
				}
				frame, err := wire.NewFrame(wire.TypeTermInput, wire.TermInput{
					SessionID: sid, RequestID: "paste-request", DataB64: base64.StdEncoding.EncodeToString([]byte(text)), Paste: true, Submit: submit,
				})
				if err != nil {
					t.Fatal(err)
				}
				(&RelayLink{sup: p, log: p.log}).dispatch(frame)
				want, reason := []string{text}, ""
				if text != "中国" && on {
					want[0] = "\x1b[200~" + text + "\x1b[201~"
				}
				if submit && !on && text != "中国" {
					want, reason = nil, wire.TermInputCodePasteUnavailable
				} else if submit {
					want = append(want, "\r")
				}
				select {
				case receipt := <-receipts:
					var writes []string
					for _, write := range backend.writes {
						writes = append(writes, write.data)
					}
					if !slices.Equal(writes, want) || receipt.Reason != reason {
						t.Fatalf("writes %q and receipt %+v, want %q / %q", writes, receipt, want, reason)
					}
				case <-time.After(time.Second):
					t.Fatal("no terminal input receipt")
				}
			})
		}
	}
}
