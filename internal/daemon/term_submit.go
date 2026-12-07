package daemon

import (
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"

	"github.com/lumenlanai/kite/wire"
)

// term.deliver and legacy term.submit share native input-box and paste helpers.
//
// 事故（10-13 实撞 6 次）：给忙碌的 Claude Code 会话发单行长文本，回执写 submitted:true，文字却留在输入框里。
// 根因是回车停顿在 relay 侧计时，经公网和 daemon 转发后高负载下停顿消失，TUI 一次读到「正文 + \r」，把 \r 当成换行。
// 所以这里：停顿在 daemon 本地计（正文写进 PTY 之后才开始等）、等回显（停顿随回显速度拉长，设上限）、
// 单行正文也套粘贴标记、提交后读屏确认输入框清空，回车没生效且输入框里不是别人的草稿时只补一次。

// 这些节奏在测试里替换。
var (
	termSubmitSleep = time.Sleep
)

// OpenCode's input area is the vertical-bar block immediately above its
// bottom border and command hint. The last bar row is the model/status line.
func openCodeInputBox(raw []byte) (string, bool) {
	lines := splitVisibleLines(raw)
	bottom, footer := -1, false
	for i := len(lines) - 1; i >= 0; i-- {
		text := strings.TrimSpace(lines[i].text)
		if strings.Contains(strings.ToLower(nativeKeyHintText(text)), "ctrl+p") && strings.Contains(text, "commands") {
			footer = true
		}
		if footer && strings.HasPrefix(text, "╹") {
			bottom = i
			break
		}
	}
	if bottom < 0 {
		return "", false
	}
	start := bottom - 1
	for start >= 0 && strings.HasPrefix(strings.TrimSpace(lines[start].text), "┃") {
		start--
	}
	start++
	if bottom-start < 2 {
		return "", false
	}
	// The border ends at the input column boundary. A sidebar may share
	// these rows; its text is not a draft, even on otherwise empty bar rows.
	width := ansi.StringWidth(lines[bottom].text)
	var b strings.Builder
	for i := start; i < bottom-1; i++ {
		row := ansi.Truncate(lines[i].text, width, "")
		text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(row), "┃"))
		if strings.HasPrefix(text, "Ask anything") {
			continue
		}
		b.WriteString(text)
	}
	return squeezeSpaces(b.String()), true
}

// ruleBelow：第 i 行下面是否还有一条横线（输入框的下边框）。
func ruleBelow(lines []visLine, i int) bool {
	for j := i + 1; j < len(lines); j++ {
		if isHorizontalRule(lines[j].text) {
			return true
		}
	}
	return false
}

func squeezeSpaces(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

// writeSubmitBody 把正文写进 PTY：归一换行，多行或本 vendor 要求单行也粘贴时，在终端开着 ?2004 的前提下套粘贴标记。
func (s *ptySession) writeSubmitBody(text string) (int, error) {
	body := strings.ReplaceAll(text, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	bracketed := s.bracketedPasteOn()
	if strings.ContainsAny(body, "\n\t") && !bracketed {
		return 0, errors.New("paste_unavailable")
	}
	if (strings.ContainsAny(body, "\n\t") || s.tty.promptSingleLinePaste) && bracketed {
		body = bracketedPasteStart + body + bracketedPasteEnd
	}
	s.noteInput()
	return s.backend().Write([]byte(body))
}

func (s *ptySession) screenRaw() []byte {
	raw, _, _, _ := s.Snapshot()
	return raw
}

// submitTermText 是 term.submit 的入口：找到会话、取互斥、做完提交，回一份结果。
func (p *ProcSupervisor) submitTermText(cmd wire.TermSubmit, admitted ...func()) wire.TermSubmitResult {
	out := p.deliverOnce(wire.TermDeliver{SessionID: cmd.SessionID, DeliveryID: cmd.RequestID, Text: cmd.Text, Source: "legacy_submit", Generation: cmd.Generation}, admitted...)
	res := wire.TermSubmitResult{SessionID: cmd.SessionID, RequestID: cmd.RequestID, Reason: out.Reason}
	switch out.Outcome {
	case wire.DeliverWritten, wire.DeliverDelivered:
		res.Submit = wire.TermSubmitConfirmed
		res.Generation = cmd.Generation
	case wire.DeliverWaiting, wire.DeliverReady, wire.DeliverNotConfirmed:
		res.Submit = wire.TermSubmitUnconfirmed
		res.Reason = out.Outcome
	default:
		res.Submit = wire.TermSubmitFailed
	}
	return res
}

// replyTermSubmitFailed：帧没能进队列时直接回一个失败结果，relay 不必干等到超时。
func (l *RelayLink) replyTermSubmitFailed(cmd wire.TermSubmit, reason string) {
	if f, err := wire.NewFrame(wire.TypeTermSubmitResult, wire.TermSubmitResult{SessionID: cmd.SessionID, RequestID: cmd.RequestID, Submit: wire.TermSubmitFailed, Reason: reason}); err == nil {
		l.emit(f)
	}
}

// 前提（评审第 3 轮）：relay 的回执超时（12 秒）大于 daemon 正常最坏耗时（约 6 秒）；输入互斥只在写入时短暂持有、
// relay 读循环不被压住，两者才对得上。若 daemon 在取输入互斥上被拖住很久，relay 会先判 no_reply 并取消这一轮，
// 而下面仍按已取消的这一轮登记——所以互斥一定不能跨过等回显。
// deliverTermSubmit binds the signed turn before the transaction starts writing.
// A stored receipt replay must not replace a newer native-input generation.
func (l *RelayLink) deliverTermSubmit(cmd wire.TermSubmit) {
	res := l.sup.submitTermText(cmd, func() { l.noteTurnStarted(wire.TurnStarted{SessionID: cmd.SessionID, Generation: cmd.Generation}) })
	if f, err := wire.NewFrame(wire.TypeTermSubmitResult, res); err == nil {
		l.emit(f)
	}
}
