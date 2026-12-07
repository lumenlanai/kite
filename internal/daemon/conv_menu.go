package daemon

import (
	"strings"
	"unicode/utf8"

	vt "github.com/charmbracelet/x/vt"
)

// 对话页的「等你回答」卡只认已核实的原生菜单：这里是屏幕上菜单的识别（detectConvMenu）与终端视口的纯文本读取。
// 它们只用来认菜单，不再从屏幕推对话内容——对话内容只来自智能体自己的原生记录（internal/convproj）。

// The same detector supplies conversation buttons and SelectMenu's stale guard.
// Native headers AND footers are mandatory. Unsupported multi-question panes and
// free-text options never become clickable conversation options.
func detectConvMenu(vendor string, screen []byte) (detectedMenu, string, bool) {
	// codex 的授权卡来自协议请求（codex_proto_requests.go），不读屏；其余智能体目前只有 Claude 的原生面板。
	panel := agentRows[vendor].tty.panel
	if panel == nil {
		return detectedMenu{}, "", false
	}
	p := panel([]byte(convCanonicalScreen(screen)))
	return p.menu, p.kind, p.ok
}

func convMenuCurrent(recognized bool, currentID, requestedID string) bool {
	return recognized && currentID == requestedID
}

func convClip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	s = convMaskBeforeClip(s)
	if len(s) <= limit {
		return s
	}
	s = s[:limit]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// A value split by a clipping boundary cannot be recognized by the later frame
// guard. Mask the complete rendered field first, retaining that final guard too.
func convMaskBeforeClip(s string) string {
	if !secretEgressActive() {
		return s
	}
	masked, hits := secretEgressGuard().Text([]byte(s))
	if hits > 0 {
		noteSecretHit("", secretExitScreen)
	}
	return string(masked)
}

// convViewportLines 读终端模拟器当前可见的那一屏（不含回滚区），每行去掉右侧空白。
func convViewportLines(emu *vt.Emulator) []string {
	lines := make([]string, 0, emu.Height())
	for y := 0; y < emu.Height(); y++ {
		var b strings.Builder
		for x := 0; x < emu.Width(); x++ {
			cell := emu.CellAt(x, y)
			if cell != nil && cell.Content != "" {
				b.WriteString(cell.Content)
				if cell.Width > 1 {
					x += cell.Width - 1
				}
			} else {
				b.WriteByte(' ')
			}
		}
		lines = append(lines, strings.ReplaceAll(strings.TrimRight(b.String(), " "), "\u00a0", " "))
	}
	return lines
}

func convViewport(emu *vt.Emulator) string {
	return strings.Join(convViewportLines(emu), "\n")
}
