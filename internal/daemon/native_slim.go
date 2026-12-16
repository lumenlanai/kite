package daemon

import (
	"bytes"
	"encoding/json"
	"slices"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/convproj"
)

// ── 超长原生记录行的流式瘦身 ────────────────────────────────────────────────────────────
//
// 超过 nativeDirectLine 的行不再整行丢弃，而是边读边按 JSON 词法扫描：超过 nativeSlimKeep 的字符串值，
// 是图片 / 二进制编码就换成空串，是文字就只留开头；其余结构原样写出。输出只减不增、仍是合法 JSON，
// 内存与行长无关（输出 ≤ nativeSlimOut，嵌套 ≤ nativeSlimDepth）。只被 nativeTail 使用。

const (
	nativeSlimReasonTooLarge = "too_large"
	nativeSlimReasonInvalid  = "invalid"
)

// 词法位置。
const (
	slimPosStart         = iota // 等顶层 '{'
	slimPosObjKeyOrEnd          // 刚过 '{'：键或 '}'
	slimPosObjKey               // 刚过对象里的 ','：键
	slimPosColon                // 键之后：':'
	slimPosValue                // ':' 之后：值
	slimPosArrValueOrEnd        // 刚过 '['：值或 ']'
	slimPosAfterValue           // 值之后：',' 或收尾括号
	slimPosDone                 // 顶层对象已闭合，只许空白
)

type nativeSlim struct {
	out   []byte
	stack []byte // '{' / '['
	pos   int

	// 正在读的字符串。
	inString bool
	isKey    bool
	esc      bool
	strLen   int64  // 编码后的字节数（不含引号）
	strBuf   []byte // 前 nativeSlimKeep+1 字节
	skipping bool   // 已决定去留，只等收尾引号
	binary   bool

	// 正在读的数字 / 字面量。
	inToken  bool
	tokenLen int

	lastKey   string
	typeNext  bool // 顶层 "type" 键之后的值
	recordTyp string

	orig   int64
	failed string
	stats  convproj.Slim
}

func (s *nativeSlim) reset() {
	out := s.out[:0]
	if cap(out) > nativeDirectLine {
		out = nil // 大输出用完即还，不让每个读取句柄常驻数 MiB
	}
	strBuf := s.strBuf[:0]
	*s = nativeSlim{out: out, stack: s.stack[:0], strBuf: strBuf}
}

func (s *nativeSlim) clone() *nativeSlim {
	c := *s
	c.out = bytes.Clone(s.out)
	c.stack = bytes.Clone(s.stack)
	c.strBuf = bytes.Clone(s.strBuf)
	c.stats.TextKeys = append([]string(nil), s.stats.TextKeys...)
	return &c
}

func (s *nativeSlim) fail(reason string) bool {
	if s.failed == "" {
		s.failed = reason
	}
	s.out, s.strBuf = nil, nil
	return false
}

func (s *nativeSlim) emit(b ...byte) bool {
	if len(s.out)+len(b) > nativeSlimOut {
		return s.fail(nativeSlimReasonTooLarge)
	}
	s.out = append(s.out, b...)
	return true
}

// write 喂一段行内字节（不含换行）。失败后返回 false，此后只计长度、等行尾。
func (s *nativeSlim) write(p []byte) bool {
	s.orig += int64(len(p))
	if s.failed != "" {
		return false
	}
	for i := 0; i < len(p); {
		if s.inString {
			n, ok := s.stringBytes(p[i:])
			if !ok {
				return false
			}
			i += n
			continue
		}
		c := p[i]
		if s.inToken {
			if isSlimTokenByte(c) {
				s.tokenLen++
				if s.tokenLen > nativeSlimToken {
					return s.fail(nativeSlimReasonInvalid)
				}
				if !s.emit(c) {
					return false
				}
				i++
				continue
			}
			s.inToken = false
			s.afterValue()
		}
		if !s.structural(c) {
			return false
		}
		i++
	}
	return true
}

func isSlimTokenByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '+' || c == '-' || c == '.'
}

func (s *nativeSlim) afterValue() {
	s.typeNext = false
	if len(s.stack) == 0 {
		s.pos = slimPosDone
	} else {
		s.pos = slimPosAfterValue
	}
}

// structural 处理字符串与字面量以外的一个字节。
func (s *nativeSlim) structural(c byte) bool {
	switch c {
	case ' ', '\t', '\r':
		return s.emit(c)
	}
	switch s.pos {
	case slimPosStart:
		if c != '{' {
			return s.fail(nativeSlimReasonInvalid)
		}
		return s.open(c)
	case slimPosObjKeyOrEnd, slimPosObjKey:
		if c == '"' {
			return s.beginString(true)
		}
		if c == '}' && s.pos == slimPosObjKeyOrEnd {
			return s.close(c)
		}
	case slimPosColon:
		if c == ':' {
			s.pos = slimPosValue
			return s.emit(c)
		}
	case slimPosValue, slimPosArrValueOrEnd:
		if c == ']' && s.pos == slimPosArrValueOrEnd {
			return s.close(c)
		}
		switch {
		case c == '{' || c == '[':
			s.typeNext = false
			return s.open(c)
		case c == '"':
			return s.beginString(false)
		case isSlimTokenByte(c):
			s.typeNext = false
			s.inToken, s.tokenLen = true, 1
			return s.emit(c)
		}
	case slimPosAfterValue:
		top := s.stack[len(s.stack)-1]
		switch {
		case c == ',':
			if top == '{' {
				s.pos = slimPosObjKey
			} else {
				s.pos = slimPosValue
			}
			return s.emit(c)
		case c == '}' && top == '{', c == ']' && top == '[':
			return s.close(c)
		}
	}
	return s.fail(nativeSlimReasonInvalid)
}

func (s *nativeSlim) open(c byte) bool {
	if len(s.stack) >= nativeSlimDepth {
		return s.fail(nativeSlimReasonInvalid)
	}
	s.stack = append(s.stack, c)
	if c == '{' {
		s.pos = slimPosObjKeyOrEnd
	} else {
		s.pos = slimPosArrValueOrEnd
	}
	return s.emit(c)
}

func (s *nativeSlim) close(c byte) bool {
	s.stack = s.stack[:len(s.stack)-1]
	if !s.emit(c) {
		return false
	}
	s.afterValue()
	return true
}

func (s *nativeSlim) beginString(key bool) bool {
	s.inString, s.isKey, s.esc = true, key, false
	s.strLen, s.strBuf, s.skipping, s.binary = 0, s.strBuf[:0], false, false
	return true
}

// stringBytes 吃掉字符串内容直到收尾引号（含），返回用掉的字节数。
func (s *nativeSlim) stringBytes(p []byte) (int, bool) {
	for i := 0; i < len(p); {
		if s.esc { // 上一字节是反斜杠：这一字节属于转义序列
			s.esc = false
			if !s.take(p[i : i+1]) {
				return 0, false
			}
			i++
			continue
		}
		j := bytes.IndexAny(p[i:], "\"\\")
		if j < 0 {
			return len(p), s.take(p[i:])
		}
		if p[i+j] == '"' {
			if !s.take(p[i : i+j]) {
				return 0, false
			}
			return i + j + 1, s.endString()
		}
		if !s.take(p[i : i+j+1]) {
			return 0, false
		}
		s.esc = true
		i += j + 1
	}
	return len(p), true
}

// take 收下字符串内容的一段（原始编码字节）。
func (s *nativeSlim) take(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	s.strLen += int64(len(b))
	if s.isKey {
		if s.strLen > nativeSlimToken {
			return s.fail(nativeSlimReasonInvalid)
		}
		s.strBuf = append(s.strBuf, b...)
		return true
	}
	if s.skipping {
		return true
	}
	room := nativeSlimKeep + 1 - len(s.strBuf)
	s.strBuf = append(s.strBuf, b[:min(room, len(b))]...)
	if len(s.strBuf) <= nativeSlimKeep {
		return true
	}
	// 超过保留长度：按前 nativeSlimKeep 字节定去留，立即写出，余下只计数。
	head := s.strBuf[:nativeSlimKeep]
	s.skipping = true
	if slimBinaryGlyphs(head) {
		s.binary = true
		s.strBuf = s.strBuf[:0]
		return s.emit('"', '"')
	}
	keep := slimTextBoundary(head)
	if !s.emit('"') || !s.emit(head[:keep]...) || !s.emit('"') {
		return false
	}
	s.strBuf = s.strBuf[:0]
	s.stats.TextBytes -= int64(keep) // 收尾时加回原长，净值 = 去掉的字节
	return true
}

func (s *nativeSlim) endString() bool {
	s.inString = false
	if s.isKey {
		s.lastKey = string(s.strBuf)
		s.typeNext = len(s.stack) == 1 && s.lastKey == "type"
		if !s.emit('"') || !s.emit(s.strBuf...) || !s.emit('"') {
			return false
		}
		s.strBuf = s.strBuf[:0]
		s.pos = slimPosColon
		return true
	}
	switch {
	case !s.skipping:
		if s.typeNext && len(s.strBuf) <= 32 {
			s.recordTyp = string(s.strBuf)
		}
		if !s.emit('"') || !s.emit(s.strBuf...) || !s.emit('"') {
			return false
		}
	case s.binary:
		s.stats.Binary++
		s.stats.BinaryBytes += s.strLen
	default:
		s.stats.Text++
		s.stats.TextBytes += s.strLen
		if len(s.stats.TextKeys) < 4 && !slices.Contains(s.stats.TextKeys, s.lastKey) {
			s.stats.TextKeys = append(s.stats.TextKeys, s.lastKey)
		}
	}
	s.strBuf = s.strBuf[:0]
	s.afterValue()
	return true
}

// slimBinaryGlyphs：可选 data:<≤128 字节、不含逗号>, 前缀，其后只有 base64 / base64url 字形与转义 \/。
func slimBinaryGlyphs(b []byte) bool {
	if bytes.HasPrefix(b, []byte("data:")) {
		comma := bytes.IndexByte(b[:min(len(b), 5+128+1)], ',')
		if comma < 0 {
			return false
		}
		b = b[comma+1:]
	}
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/', c == '=', c == '_', c == '-':
		case c == '\\':
			if i+1 < len(b) && b[i+1] != '/' {
				return false
			}
			i++
		default:
			return false
		}
	}
	return true
}

// slimTextBoundary 把截断点退到完整转义序列与完整 UTF-8 字符的边界。
func slimTextBoundary(b []byte) int {
	last := 0
	for i := 0; i < len(b); {
		n := 1
		switch c := b[i]; {
		case c == '\\':
			n = 2
			if i+1 < len(b) && b[i+1] == 'u' {
				n = 6
			}
		case c >= utf8.RuneSelf:
			_, n = utf8.DecodeRune(b[i:])
			if !utf8.FullRune(b[i:]) {
				return last
			}
		}
		if i+n > len(b) {
			return last
		}
		i += n
		last = i
	}
	return last
}

// finish 在行尾收束：成功回瘦身后的行与统计，失败回丢弃原因。out 在下次 reset 前有效。
func (s *nativeSlim) finish() ([]byte, convproj.Slim, *convproj.Drop) {
	recordType := s.recordTyp
	if recordType == "" {
		recordType = "unknown"
	}
	if s.failed == "" && s.inToken {
		s.inToken = false
		s.afterValue()
	}
	if s.failed == "" && (s.inString || s.pos != slimPosDone || !json.Valid(s.out)) {
		s.fail(nativeSlimReasonInvalid)
	}
	if s.failed != "" {
		return nil, convproj.Slim{}, &convproj.Drop{Orig: s.orig, RecordType: recordType, Reason: s.failed}
	}
	stats := s.stats
	stats.Orig, stats.RecordType = s.orig, recordType
	return s.out, stats, nil
}
