package daemon

import (
	"strings"

	uv "github.com/charmbracelet/ultraviolet"
)

// menuScreen preserves the current viewport's styling for menu detection, without
// replaying scrollback. A cleared menu is history, not a selectable input target.
// Snapshot remains unchanged for browser replay and archived terminal content.
func (s *ptySession) menuScreen() []byte {
	s.emuMu.Lock()
	if s.emu == nil {
		s.emuMu.Unlock()
		data, _, _, _ := s.Snapshot()
		return data
	}
	defer s.emuMu.Unlock()
	if s.sup != nil {
		s.sup.runtimeCheck.menuRenders.Add(1)
	}
	var b strings.Builder
	for y := 0; y < s.emu.Height(); y++ {
		line := make(uv.Line, s.emu.Width())
		for x := range line {
			if c := s.emu.CellAt(x, y); c != nil {
				line[x] = *c
			}
		}
		b.WriteString(line.Render())
		b.WriteString("\x1b[0m\r\n")
	}
	return []byte(b.String())
}

// 等待卡的识别与落地前的校验读同一块完整的纯文本视口；带样式的终端菜单尾部启发式不适用于 conv 编号。
func (s *ptySession) conversationScreen() []byte {
	s.emuMu.Lock()
	defer s.emuMu.Unlock()
	if s.emu == nil || s.modes != nil && s.modes.seen[2026] {
		return nil
	}
	return []byte(convViewport(s.emu))
}
