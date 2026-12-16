package secretguard

import (
	"bytes"
	"encoding/json"
	"sync"
	"time"
	"unicode/utf8"
)

// IdleFlush 是流式过滤扣住的尾巴在没有新数据时放行的等待时间。
// 平时的回显不会被扣住（尾巴不是任何变形的前缀），所以这个等待只在「恰好写到一半」时才有延迟。
const IdleFlush = 30 * time.Millisecond

// MinCarryMask：一个值写到一半就停住、等不到后半截时，已经对上这么多个字符的前半截在放行时也换成 Mask；
// 后半截之后再来，接着遮（见 Stream 的续接）。比这短的前半截照原样放行——只对上一两个字符就遮，会误伤
// 恰好以那个字符结尾的普通输出。所以值有效期间，一个值不论多长、切在哪里、中间停多久，网页上拼起来最多露出
// 它开头的 MinCarryMask−1 个字符；这几个字符在会话留存里也会在后半截认出来时补遮（见 taint）。
const MinCarryMask = 4

// Stream 是一路字节流的过滤器：写进来的字节先过一遍匹配，命中的换成 Mask；
// 尾部若可能是某个变形的前缀（或存在只靠指纹匹配的条目），先扣住，等后续数据确认。
//
// 续接：放行过的原文末尾留一截（够一个最长变形减一个字符，CR/LF 不算；字节数有上限）在 carry 里，下一次写入
// 接在它后面一起匹配。一个值被切成几块、块与块之间停得比空闲窗口还久时，前面的块已经放行了，后面的块照样
// 认得出是它的后半截、在放行前遮住——逐块看都不完整，拼起来也还原不出原值。
//
// 前面的块若是照原样放行的（值有效期间最多 MinCarryMask−1 个字符；值作废之后只剩指纹、认不出写到一半，
// 停顿之后整段放行），它已经进了会话的留存。后半截认出来时登记一条续接遮罩记录（Guard.AddTaint），快照、
// 归档这些从留存派生的出口扫描时把「前半截 + Mask」整段遮掉。实时画面上已经发出去的前半截收不回来。
//
// 一路流（一个会话的终端输出、一条 secret run 的管道）一个 Stream，调用方负责串行调用。
type Stream struct {
	g      *Guard
	scope  string
	mu     sync.Mutex
	held   []byte // 扣住、还没放行的原文
	heldAt time.Time
	carry  []byte        // 最近放行的原文末尾（续接匹配用，不再输出）
	clean  int           // carry 末尾照原样放行（没换成 Mask）的字节数
	hits   int           // 自上次 TakeHits 以来遮住的次数
	idle   time.Duration // 扣住的尾巴空闲多久放行；0 = IdleFlush
}

// NewStream 建一路流过滤器，指纹按全部会话匹配。g 为 nil 时 Write 原样透传。
func NewStream(g *Guard) *Stream { return &Stream{g: g} }

// NewSessionStream 建一路属于某个会话的流过滤器：精确变形按本机全部有效值，指纹同样按本机匹配，续接记录按会话隔离。
func NewSessionStream(g *Guard, sessionID string) *Stream { return &Stream{g: g, scope: sessionID} }

// WithIdle 改这一路扣尾的放行等待（流式模型输出一类分块间隔明显长于终端回显的来源用）。
func (s *Stream) WithIdle(d time.Duration) *Stream {
	s.idle = d
	return s
}

// IdleWindow 返回这一路扣尾的放行等待。
func (s *Stream) IdleWindow() time.Duration {
	if s == nil || s.idle <= 0 {
		return IdleFlush
	}
	return s.idle
}

// Write 喂入新字节，返回现在可以放行的字节（可能为空）。
func (s *Stream) Write(p []byte) []byte {
	if s == nil || s.g == nil {
		return p
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.held) == 0 && !s.g.Active() {
		s.dropCarryLocked()
		return p
	}
	raw := append(s.held, p...)
	s.held = nil
	return s.processLocked(raw, false)
}

// Held 返回当前扣住的字节数。
func (s *Stream) Held() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.held)
}

// Idle 在扣住的尾巴已经空闲超过放行等待时放行它（遮好之后）。调用方在定时器里周期性调用。
func (s *Stream) Idle(now time.Time) []byte {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.held) == 0 || now.Sub(s.heldAt) < s.IdleWindow() {
		return nil
	}
	return s.releaseLocked()
}

// Flush 无条件放行扣住的尾巴（流结束、一轮结束时）。
func (s *Stream) Flush() []byte {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.releaseLocked()
}

// Close 放行扣住的尾巴并清掉续接用的原文（流彻底结束）。
func (s *Stream) Close() []byte {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.releaseLocked()
	s.dropCarryLocked()
	return out
}

func (s *Stream) releaseLocked() []byte {
	if len(s.held) == 0 || s.g == nil {
		return nil
	}
	raw := s.held
	s.held = nil
	return s.processLocked(raw, true)
}

func (s *Stream) dropCarryLocked() {
	clear(s.carry)
	s.carry = nil
	s.clean = 0
}

// TakeHits 返回自上次调用以来遮住的次数并清零（供调用方上报命中，不含内容与位置）。
func (s *Stream) TakeHits() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.hits
	s.hits = 0
	return n
}

// processLocked 处理一段新原文 raw（接在 carry 后面）：遮住命中的部分，扣住可能写到一半的尾巴（final 时
// 不扣），返回可以放行的部分。调用方持 s.mu。
func (s *Stream) processLocked(raw []byte, final bool) []byte {
	g := s.g
	if !g.enter() {
		s.dropCarryLocked()
		return raw
	}
	base := len(s.carry)
	full := make([]byte, 0, base+len(raw))
	full = append(append(full, s.carry...), raw...)
	defer clear(full)
	clear(raw)

	slot, sample := g.beginScan(len(full), s.scope)
	var found scanResult
	defer func() { g.endScan(slot, sample, found.idx, found.passes) }()
	found = g.findMatches(full, s.scope, true, true)
	hits, over, partial := found.hits, found.over, found.partial
	fpHold := max(0, g.fpHoldLenLocked(found.idx)-1)
	ctx := found.maxLen - 1

	if over.e > over.s {
		// 折行前缀后面跟着大量换行：不再扣着等，前缀当场遮掉（见 wrappedSpanMax）。
		hits = append(hits, over)
	}
	end := len(full)
	if !final {
		hold := fpHold
		if partial >= 0 && len(full)-partial > hold {
			hold = len(full) - partial
		}
		if hold > len(full)-base {
			hold = len(full) - base // 已经放行的不可能再扣
		}
		end = len(full) - hold
		// Fingerprint holdback is measured in bytes. Keep a rune that crosses the cut intact.
		if end < len(full) && !utf8.RuneStart(full[end]) {
			for start := end - 1; start >= base && end-start < utf8.UTFMax; start-- {
				if utf8.RuneStart(full[start]) {
					if _, size := utf8.DecodeRune(full[start:]); start+size > end {
						end = start
					}
					break
				}
			}
		}
	}
	if partial >= 0 && len(full)-partial >= MinCarryMask && (final || partial < base) {
		// 写到一半的值：要么等不到后半截、现在就得放行（final），要么它的前半截已经放行过、这里是接着来的
		// 后半截（partial 落在 carry 里）。已经对上足够多个字符，放行的这一段换成 Mask。
		hits = append(hits, interval{partial, len(full)})
		end = len(full)
	}
	iv := mergeIntervals(hits)
	// 扣住的尾巴不能把一个完整命中切成两半：命中跨过了扣住的起点，就连它一起放行（遮好之后）。
	for _, h := range iv {
		if h.s < end && h.e > end {
			end = h.e
		}
	}
	var taints [][]byte
	out := make([]byte, 0, end-base)
	prev, lastMask := base, -1
	for _, h := range iv {
		if h.e <= base || h.s >= end {
			continue
		}
		if h.s < base {
			// 命中从已经放行的原文里开始：其中照原样放行的那一段已经进了留存，登记续接遮罩记录。
			if from := max(h.s, base-s.clean); from < base {
				taints = append(taints, append([]byte(nil), full[from:base]...))
			}
		}
		st := max(h.s, base)
		out = append(out, full[prev:st]...)
		out = append(out, Mask...)
		prev = min(h.e, end)
		lastMask = prev
		s.hits++
	}
	out = append(out, full[prev:end]...)

	if end < len(full) {
		s.held = append([]byte(nil), full[end:]...)
		s.heldAt = time.Now()
	}
	clean := s.clean + (end - base)
	if lastMask >= 0 {
		clean = end - lastMask
	}
	clear(s.carry)
	s.carry, s.clean = nil, 0
	if ctx > 0 {
		from := carryStart(full[:end], ctx)
		s.carry = append([]byte(nil), full[from:end]...)
		s.clean = min(clean, end-from)
	}
	for _, t := range taints {
		g.AddTaint(s.scope, t)
		clear(t)
	}
	return out
}

// carryStart 返回续接要留的原文起点：从 b 的末尾往前，留够 chars 个非 CR/LF 字符（折行的换行不算数，
// 一行一个字符时也接得上），字节数不超过 wrappedSpanMax(chars)。
func carryStart(b []byte, chars int) int {
	limit := max(0, len(b)-wrappedSpanMax(chars))
	n := 0
	for i := len(b) - 1; i >= limit; i-- {
		if b[i] != '\r' && b[i] != '\n' {
			n++
			if n == chars {
				return i
			}
		}
	}
	return limit
}

// JSON 改写一段 JSON：解出所有字符串值，命中的换成 Mask，再编码回去。
// 返回新的 JSON 和命中次数；没有命中时原样返回（不重新编码，避免无谓改变字节）。
// payload 不是合法 JSON 时按原始字节扫一遍。
//
// 顶层 sessionId 用于选择续接记录，指纹对全部会话生效。
// 对象的键也一并检查：键里出现了值就整条换成 Mask 键（键名不是展示字段，宁可错杀）。
func (g *Guard) JSON(payload []byte) ([]byte, int) {
	if g == nil || len(payload) == 0 || !g.Active() {
		return payload, 0
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return g.Text(payload)
	}
	scope := AllSessions
	if m, ok := v.(map[string]any); ok {
		if sid, ok := m["sessionId"].(string); ok {
			scope = sid
		}
	}
	hits := 0
	v = g.walkJSON(scope, v, &hits)
	if hits == 0 {
		return payload, 0
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte(`null`), hits
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), hits
}

func (g *Guard) walkJSON(scope string, v any, hits *int) any {
	switch x := v.(type) {
	case string:
		out, n := g.TextIn(scope, []byte(x))
		if n > 0 {
			*hits += n
			return string(out)
		}
		return x
	case []any:
		for i := range x {
			x[i] = g.walkJSON(scope, x[i], hits)
		}
		return x
	case map[string]any:
		for k, e := range x {
			nv := g.walkJSON(scope, e, hits)
			if mk, n := g.TextIn(scope, []byte(k)); n > 0 {
				*hits += n
				delete(x, k)
				x[string(mk)] = nv
				continue
			}
			x[k] = nv
		}
		return x
	default:
		return v
	}
}
