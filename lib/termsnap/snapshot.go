package termsnap

import (
	"regexp"
	"strconv"
	"strings"

	uv "github.com/charmbracelet/ultraviolet"
	vt "github.com/charmbracelet/x/vt"
)

// Snapshot painting uses absolute coordinates and the whole screen. Restore
// the producer's origin/margins only after painting, before live deltas resume.
var snapshotGeometryMode = regexp.MustCompile(`\x1b\[(?:\?6[hl]|[0-9;]*r)`)

// ScreenSource 是渲染快照所需的 VT 模拟器只读视图（*vt.Emulator / *vt.SafeEmulator 均满足）。
// 抽成接口便于单测构造、也让 ptySession 用普通 *vt.Emulator + 自带 emuMu 把「喂字节 / Resize / 渲染」
// 串成原子，避免 SafeEmulator 各方法独立加锁导致多次调用间被并发 Write 撕裂。
type ScreenSource interface {
	Width() int
	Height() int
	IsAltScreen() bool
	CellAt(x, y int) *uv.Cell
	CursorPosition() uv.Position
	Scrollback() *vt.Scrollback
}

// PlaintextLine 把一行 VT 单元格渲染成**纯文本**（无 ANSI/SGR），供 termstream 归档取可读文本
// 空单元格记一个空格；行尾空白由调用方裁掉。
func PlaintextLine(line uv.Line) string {
	var b strings.Builder
	for i := range line {
		if c := line[i]; c.Content != "" {
			b.WriteString(c.Content)
		} else {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// RenderScreenSnapshot 把 VT 模拟器的「当前屏幕 + scrollback + 光标」渲染成一段**自包含、可重放**的字节流。
//
// 取代旧「裸 ring 拷贝」快照：旧法把最近 256KB 原始 PTY 字节直接回放进新 xterm——claude 是
// Ink(React) TUI、靠**相对光标移动 + 擦行**做差分重绘，一旦会话超 256KB、ring 按任意字节边界截断，回放就从某历史帧
// 半截开始、累积相对状态被破坏 → 光标悬空、输入框丢失、残影（会话越长越易触发）。
//
// 本法改为：daemon 侧用真·VT 模拟器吃下所有 PTY 字节、维护权威屏幕网格 + scrollback；快照时把**当前状态**渲染成
// 一段「清屏 → 历史行 → 当前屏 → 光标归位」的干净序列。灌进一个全新 xterm（已知初态）即重建同样的可滚历史 + 活动区，
// 且光标落在真实位置——后续 live 差分流（claude 假定光标在此）才能无缝接上。不管会话多长，快照永远只一屏 + 有界历史。
func RenderScreenSnapshot(emu ScreenSource, modeRestore string, cursorVisible bool) []byte {
	if emu == nil {
		return nil
	}
	w, h := emu.Width(), emu.Height()
	if w <= 0 || h <= 0 {
		return nil
	}
	var b strings.Builder
	// 全量复位：绘制期间隐藏光标（防重放时光标乱跳）+ home + 清屏 + 清 scrollback。
	// fresh xterm 本已干净，但显式幂等——兼容「重连到一个非空 xterm」（背景图重建等）也能从已知初态重建。
	b.WriteString("\x18\x1b[?6l\x1b[r\x1b[?25l\x1b[H\x1b[2J\x1b[3J")
	geometry := strings.Join(snapshotGeometryMode.FindAllString(modeRestore, -1), "")
	modeRestore = snapshotGeometryMode.ReplaceAllString(modeRestore, "")
	// 重置 claude 在会话期间设过的私有模式（app 光标键 / 鼠标跟踪 / bracketed paste / alt 屏等）。
	// screen-model 渲染只含屏内容、不含这些模式序列（裸 ring 旧法靠回放原始字节自带）→ 须由 modeRestore 补回，
	// 否则重连后方向键编码 / 点击上报 / 粘贴括号化与 claude 预期不一致（[模式保留]）。空串=无需恢复。
	if modeRestore != "" {
		b.WriteString(modeRestore)
	}
	b.WriteString("\x1b[?6l\x1b[r\x1b[H")

	// scrollback 历史（仅主屏；alt 屏无 scrollback 概念，跳过）：逐行 styled render + reset + CRLF，
	// 顺着自然滚动落进 xterm 的 scrollback（可向上滚回看历史）。Lines() index0 = 最旧。
	if !emu.IsAltScreen() {
		for _, line := range emu.Scrollback().Lines() {
			b.WriteString(line.Render())
			b.WriteString("\x1b[0m\r\n")
		}
	}

	// 当前屏幕：逐行 styled render，行间 CRLF；**最后一行不补 CRLF**——否则多滚一行、把屏顶推进 scrollback、
	// 且光标定位会错位一行。Line.Render() 会丢掉行尾空白单元格（fresh xterm 该处本就空白，等价、更短）。
	for y := 0; y < h; y++ {
		line := make(uv.Line, w)
		for x := 0; x < w; x++ {
			if c := emu.CellAt(x, y); c != nil {
				line[x] = *c
			}
		}
		b.WriteString(line.Render())
		if y < h-1 {
			b.WriteString("\x1b[0m\r\n")
		}
	}

	// 把光标摆到模拟器记录的真实位置（屏内行列，转 1-based 的 CSI H）。viewport 高 == 模拟器 h，
	// 故屏行 y 即 viewport 行 y+1。钳到 ≥1 防越界。
	cur := emu.CursorPosition()
	cy, cx := cur.Y+1, cur.X+1
	if cy < 1 {
		cy = 1
	}
	if cx < 1 {
		cx = 1
	}
	// Restore geometry before positioning; CUP is relative to the top margin in DECOM.
	origin, top := false, 1
	for _, seq := range snapshotGeometryMode.FindAllString(geometry, -1) {
		if seq == "\x1b[?6h" {
			origin = true
		} else if seq == "\x1b[?6l" {
			origin = false
		} else {
			parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b["), "r"), ";")
			top, _ = strconv.Atoi(parts[0])
			if top < 1 {
				top = 1
			}
		}
	}
	b.WriteString(geometry)
	if origin {
		cy = max(1, cy-top+1)
	}
	b.WriteString("\x1b[" + strconv.Itoa(cy) + ";" + strconv.Itoa(cx) + "H")
	b.WriteString("\x1b[0m")
	if cursorVisible {
		b.WriteString("\x1b[?25h")
	} else {
		b.WriteString("\x1b[?25l")
	}
	return []byte(b.String())
}

// ScrollbackLines is the number of terminal history lines retained.
const ScrollbackLines = 2000
