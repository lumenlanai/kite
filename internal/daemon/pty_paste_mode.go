package daemon

import (
	"bytes"
	"sync"
)

// ── 粘贴要服从终端**此刻**的模式─────────────────────────────────
//
// 交互式模型登录在网页终端读取隐藏输入时，若把粘贴包装字节传入，合法的
// key，被本地前缀校验判 invalid；同一机器、同一用户改用普通远程终端后同一个 key 登录成功。
//
// 根因不在校验，在**首字节**：网页那条粘贴路径无条件给文本套上 `ESC[200~` / `ESC[201~`
// （见 apps/kite-web/src/util/termClipboard.ts）。TUI 开着 `?2004` 时这是对的——那正是
// bracketed paste 的用途；可隐藏输入不是 TUI：`golang.org/x/term.ReadPassword` 只关回显、
// 逐字节读行，**不解析这两个标记**。于是它读到的第一个字节是 ESC，key 的开头凭空多了六个
// 字符，前缀校验当然不过。
//
// 🔴 判据只有终端此刻的 `?2004`，而**只有 daemon 知道它**（`termModeTracker`，它一直在扫
// CSI ? Pn h/l）。网页那边没有这个事实，也不该有——多一条状态同步就多一处会漂的地方。
// daemon 早就为自己的注入路径写下过同一条合同：「TUI 没开 ?2004 就裸写，绝不盲发包裹序列」
// （见 ptySession.Prompt 的三条真机血泪之二）。网页这条路当时没接上，本文件是补上那一半。
//
// 做法是**剥离而不是重发**：字节流里带着标记进来，模式关着就把标记摘掉、正文一个字节不动。
// 这样不必新增帧型、不必让网页知道模式、不必做版本协商，存量网页客户端也一并受益。

// pasteMarkerStripper 在 `?2004` 关闭时摘掉网页附加的 bracketed-paste 标记。
//
// 🔴 它是**有状态**的：一次粘贴可能被拆进多个 term.input 帧（大段文本、二进制通道分片），
// 那时首尾标记落在不同帧里。只看单帧「以标记开头且以标记结尾」会在分片时整个失效——
// 而失效的方式是静默的：正文照常写进 PTY，只是开头多了六个字符，跟修之前一模一样。
//
// 状态机很小：见到开始标记就摘掉并进入「剥离中」，此后遇到结束标记摘掉并退出。
// 中间的每一个字节原样透传，一个都不吞。
type pasteMarkerStripper struct {
	// 🔴 这把锁不是多余的：**shell 会话那条路不串行**。
	//
	// 真 TUI 会话的输入走 withTUIInputEpoch 的 per-session latch，一条一条来；
	// 而 `meta.kind == SessionKindShell` 那一支直接 `return input()`，不持任何 per-session 锁
	// （见 tui_completion.go）。多端同时往同一个 shell 会话敲字时，两个 goroutine 会同时
	// 读写下面这个 bool——竞态的后果恰好是本文件要消灭的那个 bug 的偶发复现：
	// 某一次粘贴的标记没被摘掉，ESC 又落进了隐藏输入。
	//
	// 单测抓不到它（用例是单线程的），`-race` 也只在真有并发时才报。
	mu sync.Mutex
	// inPaste 表示上一帧里见过开始标记、还没见到结束标记。
	inPaste bool
}

var (
	pasteMarkerStart = []byte("\x1b[200~")
	pasteMarkerEnd   = []byte("\x1b[201~")
)

// strip 按当前模式处理一帧输入字节。
//
// bracketedOn 为真时**一个字节都不动**：那时标记正是 TUI 要的东西，摘掉反而会把一次粘贴
// 拆成许多行输入——恰好是 bracketed paste 当初被发明出来解决的那个问题。
//
// 返回的切片可能与入参共享底层数组，调用方只读。
func (p *pasteMarkerStripper) strip(data []byte, bracketedOn bool) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if bracketedOn {
		// 模式开着：原样透传，并把状态清掉——中途开启 ?2004 时不能再拿着「剥离中」
		// 去摘下一帧的结束标记，那会把 TUI 真正需要的那个标记吃掉。
		p.inPaste = false
		return data
	}
	if len(data) == 0 {
		return data
	}
	if !p.inPaste && !bytes.Contains(data, pasteMarkerStart) && !bytes.Contains(data, pasteMarkerEnd) {
		// 绝大多数帧是逐键输入：一次 Contains 之后原样返回，不分配。
		return data
	}
	out := make([]byte, 0, len(data))
	rest := data
	for len(rest) > 0 {
		if !p.inPaste {
			idx := bytes.Index(rest, pasteMarkerStart)
			if idx < 0 {
				// 没有开始标记了。孤立的结束标记也要摘：它可能是上一帧的尾巴，
				// 而那一帧当时模式还开着（用户在 TUI 里粘完、TUI 随即退出 ?2004）。
				out = append(out, bytes.ReplaceAll(rest, pasteMarkerEnd, nil)...)
				break
			}
			out = append(out, rest[:idx]...)
			rest = rest[idx+len(pasteMarkerStart):]
			p.inPaste = true
			continue
		}
		idx := bytes.Index(rest, pasteMarkerEnd)
		if idx < 0 {
			// 结束标记还没到（分片）：正文先写出去，状态留着等下一帧。
			out = append(out, rest...)
			break
		}
		out = append(out, rest[:idx]...)
		rest = rest[idx+len(pasteMarkerEnd):]
		p.inPaste = false
	}
	return out
}
