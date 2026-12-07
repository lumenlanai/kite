package daemon

import (
	vt "github.com/charmbracelet/x/vt"

	"github.com/lumenlanai/kite/lib/termsnap"
)

type emuStringSanitizer = termsnap.StringSanitizer

func writeSanitized(emu *vt.Emulator, z *emuStringSanitizer, data []byte) {
	termsnap.WriteSanitized(emu, z, data)
}
