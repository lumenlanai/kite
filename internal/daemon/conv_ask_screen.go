package daemon

import (
	"strings"
	"unicode"

	uv "github.com/charmbracelet/ultraviolet"
	vt "github.com/charmbracelet/x/vt"
)

const (
	askActiveOpen  = "\x1d"
	askActiveClose = "\x1c"
)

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
	view := strings.Join(claudeAskAnnotateTabs(s.emu), "\n")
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

// claudeAskAnnotateTabs 把可见视口里页签行的当前激活页签包上内部标记，供解析器核对
// 「此刻停在哪一页」。旧版页签用背景色、新版用反显标出当前页；识别不出或同时多个时
// 不补标记，解析器会按无法定位处理，不猜。
func claudeAskAnnotateTabs(emu *vt.Emulator) []string {
	lines := make([]string, 0, emu.Height())
	for y := 0; y < emu.Height(); y++ {
		line, active := convStyledViewportLine(emu, y)
		if !claudeAskTabRowRE.MatchString(line) && !claudeAskTabRowNewRE.MatchString(line) {
			lines = append(lines, line)
			continue
		}
		runes := []rune(line)
		first, last := -1, -1
		for i, on := range active {
			if on {
				if first < 0 {
					first = i
				}
				last = i
			}
		}
		if first < 0 {
			lines = append(lines, line)
			continue
		}
		for first <= last && unicode.IsSpace(runes[first]) {
			first++
		}
		for first <= last && unicode.IsSpace(runes[last]) {
			last--
		}
		if first > last {
			lines = append(lines, line)
			continue
		}
		// 旧版共用一个「☐/☒/☑ + 空格」前缀；标记只包页签名，原拆法不变。
		if claudeAskTabRowRE.MatchString(line) && strings.ContainsRune("☐☒☑", runes[first]) {
			first++
			for first <= last && unicode.IsSpace(runes[first]) {
				first++
			}
		}
		if first > last {
			lines = append(lines, line)
			continue
		}
		label := string(runes[first : last+1])
		if strings.Contains(label, "Submit") {
			lines = append(lines, line)
			continue
		}
		lines = append(lines, string(runes[:first])+askActiveOpen+label+askActiveClose+string(runes[last+1:]))
	}
	return lines
}

func convStyledViewportLine(emu *vt.Emulator, y int) (string, []bool) {
	var b strings.Builder
	var active []bool
	for x := 0; x < emu.Width(); {
		cell := emu.CellAt(x, y)
		if cell != nil && cell.Content != "" {
			on := cell.Style.Attrs&uv.AttrReverse != 0 || cell.Style.Bg != nil
			for _, r := range cell.Content {
				b.WriteRune(r)
				active = append(active, on)
			}
			if cell.Width > 1 {
				x += cell.Width
			} else {
				x++
			}
		} else {
			b.WriteByte(' ')
			active = append(active, false)
			x++
		}
	}
	runes := []rune(strings.ReplaceAll(b.String(), "\u00a0", " "))
	for len(runes) > 0 && runes[len(runes)-1] == ' ' {
		runes = runes[:len(runes)-1]
		active = active[:len(active)-1]
	}
	return string(runes), active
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
