package termsnap

import (
	"sort"
	"strconv"
	"strings"
)

// ModeTracker 追踪 claude 在会话期间设过的 DEC 私有模式（CSI ? Pn h/l），供 VT 屏幕模型快照重放时恢复。
//
// 为什么需要：screen-model 快照只渲染屏幕内容（字符 + SGR + 光标），**不含**模式设置序列；而裸 ring 旧法靠
// 回放原始字节天然带着这些序列。若不补回，重连后这些与终端「输入语义」相关的模式会丢：
//   - ?1（DECCKM 应用光标键）：丢了方向键编码变 normal、claude 收到的箭头序列不对；
//   - ?1000/?1002/?1003 + ?1006（鼠标跟踪 + SGR 编码）：丢了网页点击不再上报给 claude、点不动它的 UI；
//   - ?2004（bracketed paste）：claude 据此把整段粘贴当一次插入；
//   - ?1049/?47/?1047（alt 屏）：决定是否进备用屏（且 alt 屏无 scrollback）。
//
// Scan 是 split-safe 的小状态机：PTY 输出按 ~16ms 合批、转义序列可能跨多次 Write 被切断，状态机把解析状态
// 留在结构体里跨调用累积，故截断也能正确识别（与 VT 模拟器同理）。只认私有标记 '?' + 终结符 h/l，其余 CSI 略过。
type ModeTracker struct {
	rows        int
	margins     [2]string
	state       int // 0=普通 1=见到ESC 2=CSI参数区
	plainCSI    bool
	private     bool         // 当前 CSI 是否带 '?' 私有标记
	params      []int        // 已累积的模式号
	cur         int          // 正在拼的模式号
	curHasDigit bool         // cur 是否已读到数字（区分 "空参数" 与 "0"）
	seen        map[int]bool // 模式号 → 最近状态（true=set/h，false=reset/l）
}

func NewModeTracker(rows ...int) *ModeTracker {
	t := &ModeTracker{seen: make(map[int]bool)}
	if len(rows) > 0 {
		t.rows = rows[0]
	}
	return t
}

func (t *ModeTracker) CursorVisible() bool {
	if t == nil {
		return true
	}
	visible, seen := t.seen[25]
	return !seen || visible
}

func (t *ModeTracker) Resize(rows int) {
	t.rows = rows
	t.margins = [2]string{}
}

// Clone 深拷贝流式解析状态，供输出批次在不改动权威 tracker 的前提下预判 alt-screen 退出点。
// params / seen 都必须复制：转义序列可能跨 PTY read 被切开，浅拷贝会污染下一批解析。
func (t *ModeTracker) Clone() *ModeTracker {
	if t == nil {
		return nil
	}
	out := *t
	out.params = append([]int(nil), t.params...)
	out.seen = make(map[int]bool, len(t.seen))
	for mode, set := range t.seen {
		out.seen[mode] = set
	}
	return &out
}

func (t *ModeTracker) Scan(data []byte) {
	for _, b := range data {
		switch t.state {
		case 0:
			if b == 0x1b {
				t.state = 1
			}
		case 1:
			switch b {
			case '[':
				t.state = 2
				t.private = false
				t.plainCSI = true
				t.params = t.params[:0]
				t.cur = 0
				t.curHasDigit = false
			case 'c':
				t.seen = make(map[int]bool)
				t.margins = [2]string{}
				t.state = 0
			case 0x1b:
				// ESC ESC：留在 esc 态等下一个字节
			default:
				t.state = 0
			}
		case 2:
			switch {
			case b >= '0' && b <= '9':
				t.cur = t.cur*10 + int(b-'0')
				t.curHasDigit = true
			case b == ';':
				t.params = append(t.params, t.cur)
				t.cur = 0
				t.curHasDigit = false
			case b == '?':
				t.private = true
				t.plainCSI = false
			case b == '<' || b == '=' || b == '>':
				t.plainCSI = false
				t.private = false // 其它私有标记（我们只追 '?'）
			case b >= 0x40 && b <= 0x7e: // 终结符
				if t.curHasDigit {
					t.params = append(t.params, t.cur)
				}
				if t.private && (b == 'h' || b == 'l') {
					set := b == 'h'
					for _, m := range t.params {
						t.seen[m] = set
					}
				}

				if t.plainCSI && b == 'r' && len(t.params) <= 2 {
					top, bottom := 1, t.rows
					if len(t.params) > 0 && t.params[0] > 0 {
						top = t.params[0]
					}
					if len(t.params) > 1 && t.params[1] > 0 {
						bottom = t.params[1]
					}
					if top < bottom && (t.rows == 0 || bottom <= t.rows) {
						screen := 0
						if t.InAltScreen() {
							screen = 1
						}
						t.margins[screen] = "\x1b[" + strconv.Itoa(top) + ";" + strconv.Itoa(bottom) + "r"
					} else if len(t.params) == 0 {
						t.margins = [2]string{}
					}
				}
				t.state = 0
			case b == 0x1b:
				t.state = 1
			case b >= 0x20 && b <= 0x2f:
				t.plainCSI = false
				// 带中间字节的 CSI 不是 DECSTBM。
			default:
				t.state = 0 // 控制字符中断 CSI
			}
		}
	}
}

// BracketedPasteOn 返回 TUI 当前是否开着 ?2004（bracketed paste）。真 TUI 起来后普遍会置位；
// daemon 据此决定注入多行正文时要不要用 \e[200~…\e[201~ 包裹——包裹后 TUI 把整段当**一次粘贴**
// 插入输入行，内嵌 \n 不会被逐行当回车提交。未置位（未开 / 尚未解析到）则裸写，绝不盲发包裹序列
// （关着 bracketed paste 的 TUI 会把 \e[200~ 当垃圾字符打进输入行）。
func (t *ModeTracker) BracketedPasteOn() bool {
	return t != nil && t.seen[2004]
}

// InAltScreen 返回会话当前是否处于备用屏（alt-screen）。?1049/?47/?1047 任一置位即算——
// 全屏 TUI（codex/opencode/trae 等）进 alt-screen 每 tick 整屏重绘，供 Run 循环对其分档加大合批窗口
// （降帧率削 web 主线程帧风暴；claude 内联渲染不进 alt-screen 故不受影响）。
func (t *ModeTracker) InAltScreen() bool {
	return t.seen[1049] || t.seen[47] || t.seen[1047]
}

// RestoreSeq 拼出把所有追踪到的私有模式恢复到最近状态的序列（确定性排序）。
// 排除 ?25（光标可见性）——renderScreenSnapshot 自管「绘制期隐藏、绘制后显示」，不与之打架（见该函数注释）。
func (t *ModeTracker) RestoreSeq() string {
	return t.RestoreSeqExcept(nil)
}

// RestoreSeqLive 同 RestoreSeq，但**额外排除 alt 屏切换模式**（?1049/?47/?1047）——用于 alt-screen 实时塌帧
// 重绘：web 终端已由原始「进 alt 屏」帧置于 alt 屏，塌帧若每帧重发 ?1049h 会把当前(alt)
// 光标存进 DECSC 存槽、覆盖原主屏光标，导致 codex 退出 alt 屏时主屏光标错位。故实时重绘只重断言光标键 /
// 鼠标 / 粘贴等模式（防丢原始字节致这些模式失同步），不再切 alt 屏。
func (t *ModeTracker) RestoreSeqLive() string {
	return t.RestoreSeqExcept(map[int]bool{1049: true, 47: true, 1047: true})
}

// RestoreSeqExcept 拼恢复序列，跳过 ?25（光标可见性，恒跳）+ skip 集内模式。确定性排序。
func (t *ModeTracker) RestoreSeqExcept(skip map[int]bool) string {

	modes := make([]int, 0, len(t.seen))
	for m := range t.seen {
		if m == 25 || skip[m] {
			continue
		}
		modes = append(modes, m)
	}

	sort.Ints(modes)
	var b strings.Builder
	for _, m := range modes {
		b.WriteString("\x1b[?")
		b.WriteString(strconv.Itoa(m))
		if t.seen[m] {
			b.WriteByte('h')
		} else {
			b.WriteByte('l')
		}
	}
	screen := 0
	if t.InAltScreen() {
		screen = 1
	}
	b.WriteString(t.margins[screen])
	return b.String()
}

// ModeEnabled reports the latest state of a private terminal mode.
func (t *ModeTracker) ModeEnabled(mode int) bool { return t != nil && t.seen[mode] }

// Seen exposes the current mode map to the daemon compatibility wrapper.
// The caller must use the same lock that protects Scan.
func (t *ModeTracker) Seen() map[int]bool {
	if t == nil {
		return nil
	}
	return t.seen
}
