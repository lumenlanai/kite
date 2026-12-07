// Package assertions shares helpers between the daemon and its edition tests.
package assertions

import (
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func Want(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

func MCPInstructionsText(t *testing.T, res map[string]any) string {
	t.Helper()
	text, _ := res["instructions"].(string)
	if text == "" {
		t.Fatalf("initialize response has no instructions: %+v", res)
	}
	return text
}

func MustFrame(t *testing.T, typ wire.Type, payload any) wire.Frame {
	t.Helper()
	frame, err := wire.NewFrame(typ, payload)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}
