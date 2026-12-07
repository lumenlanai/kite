package daemon

import "strings"

// questionScrollbackLines 是读提问面板时往回多带的历史行数。
const questionScrollbackLines = 120

// questionScreen 是读 Claude 提问面板用的那一屏：最近滚出屏顶的历史行 + 可见视口。
// 题面和选项说明一长、或网页窗口一窄（终端随观看端缩小），面板就比视口高，
// 顶上的分隔线与页签行滚进了历史——只读视口就永远认不出这张面板（2026-11-06 实撞：
// 网页卡一直停在「正在读取题目」）。判「面板已消失」仍只看视口，不受历史里旧面板影响。
func (s *ptySession) questionScreen() []byte {
	s.emuMu.Lock()
	defer s.emuMu.Unlock()
	if s.emu == nil || s.modes != nil && s.modes.seen[2026] {
		return nil
	}
	view := convViewport(s.emu)
	if !askScreenScrollback(s.convVendor) || s.emu.IsAltScreen() {
		return []byte(view)
	}
	sb := s.emu.Scrollback()
	if sb == nil {
		return []byte(view)
	}
	lines := sb.Lines()
	if len(lines) > questionScrollbackLines {
		lines = lines[len(lines)-questionScrollbackLines:]
	}
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(strings.ReplaceAll(strings.TrimRight(plaintextLine(line), " "), "\u00a0", " "))
		b.WriteByte('\n')
	}
	b.WriteString(askViewMark)
	b.WriteByte('\n')
	b.WriteString(view)
	return []byte(b.String())
}

// askViewMark 单独占一行，隔开 questionScreen 里的历史行与可见视口。
const askViewMark = "\x1fkite-view\x1f"

// askViewOnly 取 questionScreen 里的可见视口部分；判「面板已消失」只看它——
// 面板交出后，滚进历史的那半截旧面板还留在那里，不能让它把面板认成还在。
func askViewOnly(screen string) string {
	if i := strings.LastIndex(screen, askViewMark+"\n"); i >= 0 {
		return screen[i+len(askViewMark)+1:]
	}
	return screen
}

// askWholeScreen 去掉分隔行，得到历史 + 视口连起来的整段，供解析面板。
func askWholeScreen(screen string) string {
	return strings.Replace(screen, askViewMark+"\n", "", 1)
}
