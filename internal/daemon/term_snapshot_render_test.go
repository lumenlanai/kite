package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestAltScreenSnapshotKeepsProducerCursorVisibility(t *testing.T) {
	var output []byte
	sup := NewProcSupervisor(context.Background(), &Config{}, func(f wire.Frame) {
		if f.Type != wire.TypeTermOutput {
			return
		}
		var term wire.TermOutput
		if f.Decode(&term) == nil {
			output, _ = base64.StdEncoding.DecodeString(term.DataB64)
		}
	}, nil, zap.NewNop())
	ps := newPTYSession(sup, "s-cursor-visibility", ttySpecFor("claude-code"), "", &promptWriteRecorder{}, 176, 38)
	defer closeFixtureEmulator(ps)
	raw := tallPanelBytes(t, "claude-2.1.319-fullscreen-spinner-176x38.ansi")
	filter := newSecretOutputFilter(ps.sessionID, secretPTYIdleFlush)
	filtered := filter.Filter(bytes.Repeat(raw[:10577], 3), "test").Join(filter.Flush("test"))
	ps.emitAltCollapsed(filtered)
	if len(output) == 0 || len(output) >= len(filtered.Bytes()) {
		t.Fatal("expected a collapsed repaint")
	}
	last := func(b []byte) string {
		hide, show := strings.LastIndex(string(b), "\x1b[?25l"), strings.LastIndex(string(b), "\x1b[?25h")
		if hide > show {
			return "hidden"
		}
		if show >= 0 {
			return "visible"
		}
		return "missing"
	}
	if got := last(output); got != "hidden" {
		t.Fatalf("collapsed cursor: %s", got)
	}
	snapshot, _, _, _ := ps.Snapshot()
	if got := last(snapshot); got != "hidden" {
		t.Fatalf("snapshot cursor: %s", got)
	}
	filter = newSecretOutputFilter(ps.sessionID, secretPTYIdleFlush)
	show := append(bytes.Repeat(raw[:10577], 3), []byte("\x1b[?25h")...)
	filtered = filter.Filter(show, "test").Join(filter.Flush("test"))
	output = nil
	ps.emitAltCollapsed(filtered)
	if len(output) == 0 || len(output) >= len(filtered.Bytes()) || last(output) != "visible" {
		t.Fatalf("collapsed producer cursor: %s", last(output))
	}
	snapshot, _, _, _ = ps.Snapshot()
	if got := last(snapshot); got != "visible" {
		t.Fatalf("producer showed cursor: %s", got)
	}
}
