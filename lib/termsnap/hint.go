package termsnap

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// ClaudeHintLine：这一行是 Claude 输入框里的灰字，不是谁敲进去的字。灰色的提示不止「Try "…"」：空会话里的示例、
// 一轮结束后的输入建议（prompt suggestion，任意一整句话，包括中文）、第一条消息排队之后的「Press up to edit queued
// messages」……认的是属性边界——「❯」之后每个可见字符都是在暗色（SGR 2）状态下写出的，用户敲的字不是——而不是可见文字，
// 所以提示怎么换都不会被误当成草稿。不能用正则认「ESC[2m」：真机里暗色有 ESC[2m、ESC[39;2m（取消前景色同时变暗）等
// 写法，而用户敲的字是 ESC[38;2;255;255;255m（里面也有个 2，是 RGB 的色彩空间标记，不是暗色）。全屏渲染把整段当一个
// 暗色段；经典渲染把词间空格留成不暗的，空白不参与判断。
// cursorFirst：Claude Code 2.1.330 在空框里把假光标（反色）画在灰字的第一个字上，放行这一格。
// 读屏导出与 daemon 读输入框都传 true。
func ClaudeHintLine(line string, cursorFirst bool) bool {
	at := strings.Index(line, "❯")
	if at < 0 {
		return false
	}
	return allVisibleDim(line[at+len("❯"):], cursorFirst)
}

// allVisibleDim 逐个读 ESC[…m，维护「暗色」与「反色」状态；每个非空白可见字符都在暗色下写出、且至少有一个，才返回 true。
// cursorFirst 时第一个可见字允许是反色而不暗（假光标压在灰字第一个字上）。
func allVisibleDim(s string, cursorFirst bool) bool {
	dim, rev, seen, first := false, false, false, true
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			end := i + 2
			for end < len(s) && s[end] >= 0x30 && s[end] <= 0x3f { // 参数字节（含 ? 等私有标记）
				end++
			}
			paramEnd := end
			for end < len(s) && s[end] >= 0x20 && s[end] <= 0x2f { // 中间字节
				end++
			}
			if end >= len(s) {
				return false // 序列没写完：认不出
			}
			if s[end] == 'm' && end == paramEnd && !strings.ContainsAny(s[i+2:paramEnd], "?<=>") {
				dim, rev = applySGRDim(dim, rev, s[i+2:paramEnd])
			}
			i = end + 1
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == '\r' || unicode.IsSpace(r) {
			continue
		}
		if !dim && !(first && cursorFirst && rev) {
			return false
		}
		seen, first = seen || dim, false
	}
	return seen
}

// applySGRDim 按一条 SGR 的参数表更新暗色与反色状态：0 / 空 复位，2 变暗，22 取消，7 反色，27 取消；
// 38 / 48 / 58 后面的颜色参数整体跳过。
func applySGRDim(dim, rev bool, params string) (bool, bool) {
	if params == "" {
		return false, false
	}
	parts := strings.Split(params, ";")
	for k := 0; k < len(parts); k++ {
		switch parts[k] {
		case "", "0":
			dim, rev = false, false
		case "2":
			dim = true
		case "22":
			dim = false
		case "7":
			rev = true
		case "27":
			rev = false
		case "38", "48", "58":
			if k+1 < len(parts) && parts[k+1] == "5" {
				k += 2
			} else if k+1 < len(parts) && parts[k+1] == "2" {
				k += 4
			}
		}
	}
	return dim, rev
}
