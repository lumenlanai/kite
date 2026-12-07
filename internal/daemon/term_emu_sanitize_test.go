package daemon

import (
	"strings"
	"testing"

	vt "github.com/charmbracelet/x/vt"
)

func drainedEmu(t *testing.T, w, h int) *vt.Emulator {
	t.Helper()
	e, closeEmulator := newDrainedEmu(w, h)
	t.Cleanup(closeEmulator)
	return e
}

func newDrainedEmu(w, h int) (*vt.Emulator, func()) {
	// Use the production response-pipe shutdown: join Read before Close touches
	// the upstream emulator's unsynchronised closed flag.
	s := newPTYSession(nil, "test-emulator", ttySpec{}, "", fakeSizeBackend{}, uint16(w), uint16(h))
	return s.emu, s.closeEmulator
}

func screenInputRow(screen string) string {
	rows := strings.Split(screen, "\n")
	for i := len(rows) - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(rows[i]), "❯") {
			return strings.TrimRight(rows[i], "  ")
		}
	}
	return ""
}
