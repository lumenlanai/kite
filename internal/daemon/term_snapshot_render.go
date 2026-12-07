package daemon

import (
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/lumenlanai/kite/lib/termsnap"
)

type screenSource = termsnap.ScreenSource

func plaintextLine(line uv.Line) string { return termsnap.PlaintextLine(line) }
func renderScreenSnapshot(emu screenSource, modeRestore string, cursorVisible bool) []byte {
	return termsnap.RenderScreenSnapshot(emu, modeRestore, cursorVisible)
}
