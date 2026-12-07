package termsnap

import vt "github.com/charmbracelet/x/vt"

// ── 喂给屏幕模型之前，先把字符串类序列里的非 ASCII 字节转成 %XX（会话改名后标题漏进输入框的根修）──
//
// 根因（2026-09-28 EP05 录制实撞，真实 claude 2.1.284 字节复现，见 term_emu_sanitize_test.go）：
// Claude Code 每轮都用 OSC 0 把会话名写进终端窗口标题，一轮结束时是 `ESC ] 0 ; ✳ <新名字> BEL`。
// daemon 的屏幕模型 charmbracelet/x/vt 按**字节**走 ansi 解析表，而表里把 0x80–0x97、0x99、0x9A、0x9C
// 当作「任何状态下立即执行、回到正文」的 C1 控制符（0x9C 即 ST）。UTF-8 里这些值恰好都是多字节字符的
// 续字节——「✳」是 E2 9C B3、「有」是 E6 9C 89——于是 OSC 在标题中间就被截断，后半截 ` 厨房有道 第五期选题`
// 被当成正文画在光标处。一轮结束时光标停在输入行，那串字就进了屏幕模型的输入行。
//
// 网页实时流由 xterm.js 按 Unicode 解析，不受影响；出问题的是**补屏快照**（切标签、重连、观众回来时
// 由这个屏幕模型渲染）。Claude 的增量渲染又用「光标右移」跳过它认为没变的格子，那串字就一直留在网页
// 输入框里，像一段没提交的输入。用户的输入缓冲里从来没有它（发回车不会提交它），但看起来就是。
// Codex 不往窗口标题里写这类字符，所以同一时段的 Codex 会话没事。上游仍是同一张表。
//
// 修法只动喂给屏幕模型的那一份字节：OSC / DCS / SOS / PM / APC 这些字符串序列的载荷里，>=0x80 的字节
// 一律写成 %XX。屏幕模型从不需要把标题画出来；超链接（OSC 8）与工作目录（OSC 7）的载荷本就是 URI，
// 百分号编码仍是同一个地址。正文里的 UTF-8（汉字、制表符号）原样不动；网页、归档原始字节一概不动。

type StringSanitizer struct {
	state uint8
}

const (
	emuSanGround = iota
	emuSanEscape
	emuSanString
	emuSanStringEscape
)

// filter 流式处理一段输出：序列可以跨两次调用，状态留在结构体里。没有需要改的字节时原样返回 in（零分配）。
func (z *StringSanitizer) filter(in []byte) []byte {
	const hex = "0123456789ABCDEF"
	var out []byte
	for i := 0; i < len(in); i++ {
		c := in[i]
		if c == 0x18 || c == 0x1a { // CAN / SUB：任何状态下中止序列
			z.state = emuSanGround
			if out != nil {
				out = append(out, c)
			}
			continue
		}
		switch z.state {
		case emuSanGround:
			if c == 0x1b {
				z.state = emuSanEscape
			}
		case emuSanEscape:
			switch c {
			case ']', 'P', 'X', '^', '_':
				z.state = emuSanString
			case 0x1b:
			default:
				z.state = emuSanGround
			}
		case emuSanString:
			switch {
			case c == 0x07:
				z.state = emuSanGround
			case c == 0x1b:
				z.state = emuSanStringEscape
			case c >= 0x80:
				if out == nil {
					out = make([]byte, 0, len(in)+16)
					out = append(out, in[:i]...)
				}
				out = append(out, '%', hex[c>>4], hex[c&0x0f])
				continue
			}
		case emuSanStringEscape:
			if c == '\\' {
				z.state = emuSanGround
			} else {
				// ESC 后不是 ST：字符串到此结束，ESC 开启新的转义；这个字节按转义态再处理一遍。
				z.state = emuSanEscape
				i--
				continue
			}
		}
		if out != nil {
			out = append(out, c)
		}
	}
	if out == nil {
		return in
	}
	return out
}

// WriteSanitized 是所有 daemon 侧屏幕模型的唯一写入口（会话快照、配额探测、运行选项探测共用）。
func WriteSanitized(emu *vt.Emulator, z *StringSanitizer, data []byte) {
	if emu == nil || len(data) == 0 {
		return
	}
	_, _ = emu.Write(z.filter(data))
}
