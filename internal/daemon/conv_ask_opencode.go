package daemon

import (
	"image/color"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/convproj"
)

var openCodeAskOptionRE = regexp.MustCompile(`^\s*([❯]?)\s*([0-9]+)\.\s+(.+?)\s*$`)
var openCodeStyledOptionRE = regexp.MustCompile(`^\s*┃\s*([0-9]+)\.\s+(.+?)\s*$`)

func sameOpenCodeColor(a, b color.Color) bool {
	if a == nil || b == nil {
		return false
	}
	ar, ag, ab, aa := a.RGBA()
	br, bg, bb, ba := b.RGBA()
	return ar == br && ag == bg && ab == bb && aa == ba
}

// askScreen 是提问卡驱动读屏的唯一入口。其它家走 questionScreen（Claude 带滚动历史，
// 见 conv_ask_screen.go）；OpenCode 的这一屏只是驱动用的证明，卡片内容仍只来自原生
// 表单 / 导出。OpenCode 用边框强调色同时标出选中项的序号与标签，两处颜色都对上才算选中。
func (s *ptySession) askScreen() string {
	if s.convVendor != convproj.VendorOpenCode {
		return convCanonicalScreen(s.questionScreen())
	}
	s.emuMu.Lock()
	defer s.emuMu.Unlock()
	if s.emu == nil || s.modes != nil && s.modes.seen[2026] {
		return ""
	}
	lines := convViewportLines(s.emu)
	for y, line := range lines {
		if m := openCodeStyledOptionRE.FindStringSubmatchIndex(line); m != nil {
			border := utf8.RuneCountInString(line[:strings.Index(line, "┃")])
			number := utf8.RuneCountInString(line[:m[2]])
			label := utf8.RuneCountInString(line[:m[4]])
			a, b, c := s.emu.CellAt(border, y), s.emu.CellAt(number, y), s.emu.CellAt(label, y)
			if a != nil && b != nil && c != nil && sameOpenCodeColor(a.Style.Fg, b.Style.Fg) && sameOpenCodeColor(a.Style.Fg, c.Style.Fg) {
				line = "❯ " + strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "┃"))
			}
		}
		lines[y] = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "┃"))
	}
	return strings.Join(lines, "\n")
}
func openCodeQuestionFooter(screen string) bool {
	return strings.Contains(strings.Join(strings.Fields(screen), " "), "↑↓ select enter submit esc dismiss")
}
func parseOpenCodeAsk(screen string) (askPanel, bool) {
	p := askPanel{cursor: -1}
	if !openCodeQuestionFooter(screen) {
		return p, false
	}
	lines := strings.Split(screen, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "Questions" {
			start = i
		}
	}
	if start < 0 {
		return p, false
	}
	prompt := []string{}
	for _, line := range lines[start+1:] {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "↑↓ select") {
			break
		}
		if m := openCodeAskOptionRE.FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[2])
			if n != len(p.rows)+1 {
				return p, false
			}
			row := askRow{n: n, label: m[3], kind: askRowOption}
			if row.label == "Type your own answer" {
				row.kind = askRowFree
			}
			if m[1] != "" {
				if p.cursor >= 0 {
					return p, false
				}
				p.cursor = len(p.rows)
			}
			p.rows = append(p.rows, row)
		} else if len(p.rows) == 0 && line != "" {
			prompt = append(prompt, line)
		}
	}
	p.prompt = strings.Join(prompt, " ")
	return p, p.prompt != "" && len(p.rows) > 0 && p.cursor >= 0
}

func openCodeAskPanelGone(screen string) bool {
	return !strings.Contains(screen, "Questions") && !openCodeQuestionFooter(screen)
}
