package daemon

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/convproj"
)

// tui_event_tool.go —— `tui-event --signal tool`：Claude 执行钩子（PreToolUse / PostToolUse / PostToolUseFailure，
// 以及 PermissionRequest 的工具名与入参）的流式解析。
//
// 载荷里 tool_use_id 排在 tool_input（Post 还有 tool_response）之后，所以不能假设字段顺序；而 tool_response /
// Write 的 content 可以大到数 MiB，所以不能整份读进内存：只有白名单键的值会被留下，其余逐字节跳过，
// 常驻内存与载荷大小无关。无论解析成败，都把 stdin 读到 EOF（Claude 不会因管道提前关闭而报错）。

const (
	toolSigFieldCap = 256     // 白名单里 id / 名字类字段的上限
	toolSigInputCap = 4 << 10 // tool_input 里每个摘要字段最多留这么多字节
	toolSigMaxDepth = 64
)

var errToolSig = errors.New("tool signal: 载荷形态不符")

type toolSigScanner struct{ r *bufio.Reader }

// parseToolSignal 读完整个 r，取出钩子信号。ok=false 表示不是我们要的信号（调用方静默丢弃）。
func parseToolSignal(r io.Reader) (sig convproj.ToolSignal, sessionID string, ok bool) {
	s := &toolSigScanner{r: bufio.NewReaderSize(r, 32<<10)}
	err := s.scanTop(&sig, &sessionID)
	// 成败都排空：出错时 Claude 仍在往管道里写。
	_, _ = io.Copy(io.Discard, s.r)
	if err != nil {
		return sig, sessionID, false
	}
	switch sig.Event {
	case convproj.ToolPre, convproj.ToolPost, convproj.ToolPostFail:
		return sig, sessionID, sig.ToolUseID != ""
	case convproj.ToolPermission:
		return sig, sessionID, sig.ToolName != ""
	}
	return sig, sessionID, false
}

func (s *toolSigScanner) scanTop(sig *convproj.ToolSignal, sessionID *string) error {
	c, err := s.skipWS()
	if err != nil || c != '{' {
		return errToolSig
	}
	var agentID, agentType string
	first := true
	for {
		c, err = s.skipWS()
		if err != nil {
			return err
		}
		if c == '}' {
			break
		}
		if !first {
			if c != ',' {
				return errToolSig
			}
			if c, err = s.skipWS(); err != nil {
				return err
			}
		}
		first = false
		if c != '"' {
			return errToolSig
		}
		key, err := s.readString(64)
		if err != nil {
			return err
		}
		if c, err = s.skipWS(); err != nil || c != ':' {
			return errToolSig
		}
		switch key {
		case "hook_event_name":
			sig.Event, err = s.stringValue(toolSigFieldCap)
		case "tool_name":
			sig.ToolName, err = s.stringValue(toolSigFieldCap)
		case "tool_use_id":
			sig.ToolUseID, err = s.stringValue(toolSigFieldCap)
		case "prompt_id":
			sig.PromptID, err = s.stringValue(toolSigFieldCap)
		case "session_id":
			*sessionID, err = s.stringValue(toolSigFieldCap)
		case "agent_id":
			agentID, err = s.stringValue(toolSigFieldCap)
		case "agent_type":
			agentType, err = s.stringValue(toolSigFieldCap)
		case "duration_ms":
			sig.DurationMs, err = s.intValue()
		case "tool_input":
			err = s.scanToolInput(&sig.Input, &sig.StopLoop)
		default:
			err = s.skipValue(0)
		}
		if err != nil {
			return err
		}
	}
	if agentID != "" || agentType != "" {
		return errToolSig // 子智能体里的工具不进主对话（I5）
	}
	return nil
}

func (s *toolSigScanner) scanToolInput(in *convproj.ToolInput, stopLoop *bool) error {
	c, err := s.peekNonWS()
	if err != nil {
		return err
	}
	if c != '{' {
		return s.skipValue(0) // 不是对象：当没有
	}
	_, _ = s.r.ReadByte()
	first := true
	for {
		c, err = s.skipWS()
		if err != nil {
			return err
		}
		if c == '}' {
			return nil
		}
		if !first {
			if c != ',' {
				return errToolSig
			}
			if c, err = s.skipWS(); err != nil {
				return err
			}
		}
		first = false
		if c != '"' {
			return errToolSig
		}
		key, err := s.readString(32)
		if err != nil {
			return err
		}
		if c, err = s.skipWS(); err != nil || c != ':' {
			return errToolSig
		}
		if key == "stop" {
			if *stopLoop, err = s.boolTrue(); err != nil {
				return err
			}
			continue
		}
		var dst *string
		switch key {
		case "command":
			dst = &in.Command
		case "description":
			dst = &in.Description
		case "file_path":
			dst = &in.FilePath
		case "notebook_path":
			dst = &in.NotebookPath
		case "pattern":
			dst = &in.Pattern
		case "path":
			dst = &in.Path
		case "url":
			dst = &in.URL
		case "query":
			dst = &in.Query
		}
		if dst == nil {
			if err = s.skipValue(1); err != nil {
				return err
			}
			continue
		}
		next, err := s.peekNonWS()
		if err != nil {
			return err
		}
		if next != '"' {
			if err = s.skipValue(1); err != nil {
				return err
			}
			continue
		}
		_, _ = s.r.ReadByte()
		if *dst, err = s.readString(toolSigInputCap); err != nil {
			return err
		}
	}
}

// ── 字节级扫描 ────────────────────────────────────────────────────────────────

func (s *toolSigScanner) skipWS() (byte, error) {
	for {
		c, err := s.r.ReadByte()
		if err != nil {
			return 0, err
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			return c, nil
		}
	}
}

func (s *toolSigScanner) peekNonWS() (byte, error) {
	for {
		b, err := s.r.Peek(1)
		if err != nil {
			return 0, err
		}
		if b[0] != ' ' && b[0] != '\t' && b[0] != '\n' && b[0] != '\r' {
			return b[0], nil
		}
		_, _ = s.r.ReadByte()
	}
}

// boolTrue 读一个值：是字面量 true 才返回 true，其余形态（false、字符串、数字…）都当没有并跳过。
func (s *toolSigScanner) boolTrue() (bool, error) {
	c, err := s.peekNonWS()
	if err != nil {
		return false, err
	}
	if c == 't' {
		if b, perr := s.r.Peek(4); perr == nil && string(b) == "true" {
			_, _ = s.r.Discard(4)
			return true, nil
		}
	}
	return false, s.skipValue(1)
}

// stringValue 读一个值：是字符串就取（超过 limit 的部分跳过），不是字符串当作没有并跳过。
func (s *toolSigScanner) stringValue(limit int) (string, error) {
	c, err := s.peekNonWS()
	if err != nil {
		return "", err
	}
	if c != '"' {
		return "", s.skipValue(1)
	}
	_, _ = s.r.ReadByte()
	return s.readString(limit)
}

func (s *toolSigScanner) intValue() (int64, error) {
	c, err := s.peekNonWS()
	if err != nil {
		return 0, err
	}
	if c != '-' && (c < '0' || c > '9') {
		return 0, s.skipValue(1)
	}
	var n int64
	neg, rest := false, false
	for {
		b, err := s.r.Peek(1)
		if err != nil {
			return 0, err
		}
		ch := b[0]
		switch {
		case ch == '-' && n == 0 && !rest && !neg:
			neg = true
		case ch >= '0' && ch <= '9':
			if !rest && n < 1<<53 {
				n = n*10 + int64(ch-'0')
			}
		case ch == '.' || ch == 'e' || ch == 'E' || ch == '+' || ch == '-':
			rest = true // 小数 / 指数：整数部分已取，其余字符吃掉
		default:
			if neg {
				n = -n
			}
			return n, nil
		}
		_, _ = s.r.ReadByte()
	}
}

// readString 在开引号已被读走之后读一个字符串到闭引号；解出的内容最多留 limit 字节（按 UTF-8 边界），其余只消费不保存。
func (s *toolSigScanner) readString(limit int) (string, error) {
	var sb strings.Builder
	full := false
	put := func(r rune) {
		if full {
			return
		}
		if sb.Len()+utf8.RuneLen(r) > limit {
			full = true
			return
		}
		sb.WriteRune(r)
	}
	for {
		c, err := s.r.ReadByte()
		if err != nil {
			return "", err
		}
		switch {
		case c == '"':
			return sb.String(), nil
		case c == '\\':
			e, err := s.r.ReadByte()
			if err != nil {
				return "", err
			}
			switch e {
			case 'n':
				put('\n')
			case 't':
				put('\t')
			case 'r':
				put('\r')
			case 'b':
				put('\b')
			case 'f':
				put('\f')
			case 'u':
				r, err := s.readHex4()
				if err != nil {
					return "", err
				}
				if utf16.IsSurrogate(r) {
					// 代理对：后面紧跟 \uXXXX 才拼得起来，拼不起来给替换符。
					if b, _ := s.r.Peek(2); len(b) == 2 && b[0] == '\\' && b[1] == 'u' {
						_, _ = s.r.Discard(2)
						r2, err := s.readHex4()
						if err != nil {
							return "", err
						}
						put(utf16.DecodeRune(r, r2))
						break
					}
					r = utf8.RuneError
				}
				put(r)
			default: // " \ /
				put(rune(e))
			}
		case c < utf8.RuneSelf:
			put(rune(c))
		default:
			_ = s.r.UnreadByte()
			r, _, err := s.r.ReadRune()
			if err != nil {
				return "", err
			}
			put(r)
		}
	}
}

func (s *toolSigScanner) readHex4() (rune, error) {
	var r rune
	for i := 0; i < 4; i++ {
		c, err := s.r.ReadByte()
		if err != nil {
			return 0, err
		}
		var d byte
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, errToolSig
		}
		r = r<<4 | rune(d)
	}
	return r, nil
}

// skipValue 跳过下一个值（不缓存）。depth 是已有的嵌套层数，超过上限当作形态不符。
func (s *toolSigScanner) skipValue(depth int) error {
	c, err := s.skipWS()
	if err != nil {
		return err
	}
	switch c {
	case '"':
		return s.skipString()
	case '{', '[':
		return s.skipContainer(c, depth+1)
	default:
		// 数字 / true / false / null：读到分隔符为止，分隔符留给调用方。
		for {
			b, err := s.r.Peek(1)
			if err != nil {
				return err
			}
			if b[0] == ',' || b[0] == '}' || b[0] == ']' || b[0] == ' ' || b[0] == '\n' || b[0] == '\r' || b[0] == '\t' {
				return nil
			}
			_, _ = s.r.ReadByte()
		}
	}
}

func (s *toolSigScanner) skipString() error {
	for {
		c, err := s.r.ReadByte()
		if err != nil {
			return err
		}
		switch c {
		case '"':
			return nil
		case '\\':
			if _, err := s.r.ReadByte(); err != nil {
				return err
			}
		}
	}
}

func (s *toolSigScanner) skipContainer(open byte, depth int) error {
	if depth > toolSigMaxDepth {
		return errToolSig
	}
	closer := byte('}')
	if open == '[' {
		closer = ']'
	}
	for {
		c, err := s.r.ReadByte()
		if err != nil {
			return err
		}
		switch c {
		case '"':
			if err := s.skipString(); err != nil {
				return err
			}
		case '{', '[':
			if err := s.skipContainer(c, depth+1); err != nil {
				return err
			}
		case '}', ']':
			if c != closer {
				return errToolSig
			}
			return nil
		}
	}
}
