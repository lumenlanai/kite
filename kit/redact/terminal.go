package redact

import (
	"bytes"
	"math/bits"
	"sort"
)

// escapeEnd 返回 data[i]（必为 ESC）起的转义序列的结束位置；不是转义序列返回 0。
// 识别 CSI、OSC（BEL 或 ST 结尾）、DCS / SOS / PM / APC（ST 结尾），以及其余 ESC + 中间字节 + 终止字节；
// 结构不完整的 CSI / OSC / DCS（比如被截断）只吃掉 ESC 和引导字符两个字节，后面的内容当可见文本。
// 手写扫描而不用正则：快照动辄几百 KB，正则每个转义序列都要分配一次。
func escapeEnd(data []byte, i int, wc *workCounter) int {
	if i+1 >= len(data) {
		return 0
	}
	switch data[i+1] {
	case '[':
		j := i + 2
		for j < len(data) && data[j] >= 0x30 && data[j] <= 0x3f {
			j++
		}
		for j < len(data) && data[j] >= 0x20 && data[j] <= 0x2f {
			j++
		}
		wc.add(j - i + 1)
		if j < len(data) && data[j] >= 0x40 && data[j] <= 0x7e {
			return j + 1
		}
		return i + 2
	case ']':
		for j := i + 2; j < len(data); j++ {
			switch data[j] {
			case 0x07:
				wc.add(j - i + 1)
				return j + 1
			case 0x1b:
				wc.add(j - i + 1)
				if j+1 < len(data) && data[j+1] == '\\' {
					return j + 2
				}
				return i + 2
			}
		}
		wc.add(len(data) - i)
		return i + 2
	case 'P', 'X', '^', '_':
		if j := wc.indexByte(data[i+2:], 0x1b); j >= 0 && i+2+j+1 < len(data) && data[i+2+j+1] == '\\' {
			return i + 2 + j + 2
		}
		return i + 2
	}
	j := i + 1
	for j < len(data) && data[j] >= 0x20 && data[j] <= 0x2f {
		j++
	}
	wc.add(j - i + 1)
	if j < len(data) && data[j] >= 0x30 && data[j] <= 0x7e {
		return j + 1
	}
	return 0
}

// escSeq 是一段转义序列，pos 是它在「可见文本」里的位置：它出现在 plain[pos] 之前。
type escSeq struct {
	pos int
	seq []byte
}

// mask 是可见文本里要遮住的一段 [a,b)。
type mask struct {
	a, b  int
	label string
}

// Terminal 对带转义序列的终端字节（屏幕快照）脱敏，规则与 Bytes 是同一份。返回脱敏后的字节。
func Terminal(data []byte) []byte {
	out, _ := TerminalDirty(data)
	return out
}

// TerminalDirty 同 Terminal，并报告是否有改动；没有改动时返回的就是 data 本身（不复制、不分配大块内存）。
//
// 直接对原始字节跑 Bytes 会出三种问题：密钥中间夹着颜色序列时匹配不上；赋值类规则的值体会把紧随其后的
// ESC 吞掉，只留下裸露的 `[0m`，屏幕就花了；占位串和原文宽度不同，固定列数下重放会折行错位。
// 所以这里的做法是：
//   - 摘出转义序列，只在可见文本上匹配；命中范围里的转义序列保序挪到占位之前，不丢、不改；
//   - OSC / DCS / APC / PM 的载荷（窗口标题、OSC 8 超链接的 URL）单独跑一遍 Bytes，引导符与终止符不动；
//   - 占位保持原文的显示宽度（原文够长就是「占位 + * 补齐」，不够长就整段换成等宽的 *）；
//   - 先按行预筛：行里出现某条规则的字面线索才跑它的正则，绝大多数屏幕行不必跑任何正则。
//
// 幂等：占位里没有任何规则会再命中的形态。
func TerminalDirty(data []byte) ([]byte, bool) { return terminalDirty(data, nil) }

// terminalDirty 是 TerminalDirty 的本体；wc 只在测试里非 nil，用来数工作量（见 workCounter）。
func terminalDirty(data []byte, wc *workCounter) ([]byte, bool) {
	if len(data) == 0 {
		return data, false
	}
	plain := data
	var escs []escSeq
	dirty := false
	copied, pos := 0, 0 // plain 里已拷贝到 data 的哪里；扫描位置
	for {
		j := wc.indexByte(data[pos:], 0x1b)
		if j < 0 {
			break
		}
		start := pos + j
		end := escapeEnd(data, start, wc)
		if end == 0 {
			pos = start + 1
			continue
		}
		if escs == nil {
			plain = make([]byte, 0, len(data))
			// 转义序列个数不超过 ESC 字节数：一次分配到位，不靠 append 反复扩容（4 MB 屏幕上扩容的垃圾比结果本身还多）。
			escs = make([]escSeq, 0, wc.count(data[start:], []byte{0x1b}))
		}
		plain = append(plain, data[copied:start]...)
		wc.add(start - copied)
		seq := data[start:end]
		if red := redactEscapePayload(seq, wc); red != nil {
			seq, dirty = red, true
		}
		escs = append(escs, escSeq{pos: len(plain), seq: seq})
		copied, pos = end, end
	}
	if escs != nil {
		plain = append(plain, data[copied:]...)
		wc.add(len(data) - copied)
	}

	masks := findMasks(plain, wc)
	if len(masks) == 0 && !dirty {
		return data, false
	}
	return render(plain, escs, masks, wc), true
}

// redactEscapePayload 对 OSC / DCS / SOS / PM / APC 序列的载荷跑 Bytes，引导符和终止符原样保留；
// 载荷没有变化（或不是这几类）时返回 nil。不能对整段序列跑：赋值类规则的值体不排除 BEL，会把终止符吞掉。
func redactEscapePayload(seq []byte, wc *workCounter) []byte {
	if len(seq) < 4 {
		return nil
	}
	var term int
	switch seq[1] {
	case ']':
		switch {
		case seq[len(seq)-1] == 0x07:
			term = 1
		case bytes.HasSuffix(seq, []byte("\x1b\\")):
			term = 2
		}
	case 'P', 'X', '^', '_':
		if bytes.HasSuffix(seq, []byte("\x1b\\")) {
			term = 2
		}
	}
	if term == 0 {
		return nil
	}
	payload := seq[2 : len(seq)-term]
	if len(payload) == 0 || !anyHint(foldLower(payload, wc), wc) {
		return nil
	}
	red := Bytes(payload)
	if wc != nil {
		wc.add(len(payload) * len(rules)) // Bytes 对每条规则整段跑一遍正则
	}
	if wc.equal(red, payload) {
		return nil
	}
	out := make([]byte, 0, len(seq)+len(red)-len(payload))
	out = append(out, seq[:2]...)
	out = append(out, red...)
	return append(out, seq[len(seq)-term:]...)
}

// anyHint：小写文本里有没有任何一条规则的字面线索。
func anyHint(lower []byte, wc *workCounter) bool {
	for _, r := range rules {
		for _, h := range r.hints {
			if wc.contains(lower, []byte(h)) {
				return true
			}
		}
	}
	return false
}

// asciiLower 只折叠 ASCII 大写，长度不变、非 ASCII 字节原样保留。
// 绝不能用 bytes.ToLower：它按 Unicode 转换，非法 UTF-8 的每个字节变 3 字节（U+FFFD），K（开尔文）、Ⱥ、İ 等长度也会变，
// 小写副本和原文的偏移就错位了——越界 panic，或者线索门把真命中拦掉。所有线索都是 ASCII，不需要 Unicode 折叠。
func asciiLower(b []byte, wc *workCounter) []byte {
	if wc != nil {
		wc.add(len(b))
	}
	out := make([]byte, len(b))
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		out[i] = c
	}
	return out
}

// (?i) 的正则按 Unicode 简单折叠匹配：除了 ASCII 大小写，ſ（U+017F）算 s、K（U+212A）算 k，实测只有这两个非 ASCII 字符会折到
// ASCII 字母（枚举过全部码点）。asciiLower 看不到它们，预筛就会比正则更严——`ſecret=…`、`api_Key=…` Bytes 挡得住而预筛拦掉。
var (
	longSBytes  = []byte("\u017f")
	kelvinBytes = []byte("\u212a")
)

// foldMap 记录 foldNorm 把多字节折叠字符换成单个 ASCII 字母后，副本坐标与原文坐标的差：
// pos[k] 是第 k 处替换在副本里的位置，cum[k] 是它之前的替换一共缩短了多少字节。
type foldMap struct {
	pos []int
	cum []int // len(pos)+1
}

// toOriginal 把副本里的位置换算成原文位置。范围边界总是落在换行（或文首文末）上，不会落在被替换的字符中间。
func (m *foldMap) toOriginal(p int) int {
	if m == nil {
		return p
	}
	return p + m.cum[sort.SearchInts(m.pos, p)]
}

// foldNorm 给 (?i) 规则的预筛用：ASCII 转小写，并把 ſ、K 折成 s、k。lower 是调用方已有的 asciiLower(b)（可传 nil）。
// 原文里没有这两个字符（绝大多数屏幕）时与 asciiLower 一样等长、直接返回 nil 的 foldMap；
// 有的话副本会缩短，范围要用 foldMap 换算回原文坐标——正则始终在原文上跑，副本只决定「要不要跑、从哪到哪」。
func foldNorm(b, lower []byte, wc *workCounter) ([]byte, *foldMap) {
	if !wc.contains(b, longSBytes) && !wc.contains(b, kelvinBytes) {
		// 没有折叠字符：与 asciiLower 的结果相同；调用方已经有一份就复用，不再复制。
		if lower == nil {
			lower = asciiLower(b, wc)
		}
		return lower, nil
	}
	out := make([]byte, 0, len(b))
	m := &foldMap{cum: []int{0}}
	steps := 0 // 实际循环次数
	defer func() { wc.add(steps) }()
	for i := 0; i < len(b); {
		steps++
		c := b[i]
		switch {
		case c == 0xc5 && i+1 < len(b) && b[i+1] == 0xbf:
			m.pos = append(m.pos, len(out))
			m.cum = append(m.cum, m.cum[len(m.cum)-1]+1)
			out = append(out, 's')
			i += 2
		case c == 0xe2 && i+2 < len(b) && b[i+1] == 0x84 && b[i+2] == 0xaa:
			m.pos = append(m.pos, len(out))
			m.cum = append(m.cum, m.cum[len(m.cum)-1]+2)
			out = append(out, 'k')
			i += 3
		default:
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			out = append(out, c)
			i++
		}
	}
	return out, m
}

// foldLower 是只要副本、不要坐标的 foldNorm（转义序列载荷的线索预筛）。
func foldLower(b []byte, wc *workCounter) []byte {
	out, _ := foldNorm(b, nil, wc)
	return out
}

// maskFill 是工作副本里被遮住的字节的填充。Bytes 里被遮住的地方换成 `[REDACTED…]`，赋值类规则的值类排除 `[` 和 `]`，
// 所以值到那里就断开；填充必须有同样的性质（用 `*` 就会让值一路吞过去，连后面的键名一起吞掉）。
// 它也不是单词字符、空白、引号或分隔符，规则不会把它当成键名的一部分。
const maskFill = ']'

// fillMasked 把 b 里 [m.a, m.b) 填成 maskFill，换行保留（后面的规则按行预筛，行结构不能变）。
func fillMasked(b []byte, ms []mask, wc *workCounter) {
	for _, m := range ms {
		seg := b[m.a:m.b]
		wc.add(len(seg)) // 填充本身
		if wc.indexByte(seg, '\n') < 0 && wc.indexByte(seg, '\r') < 0 {
			for i := range seg { // 常见情形（一行内的命中）：整段填充，编译成 memset
				seg[i] = maskFill
			}
			continue
		}
		for i, c := range seg {
			if c != '\n' && c != '\r' {
				seg[i] = maskFill
			}
		}
	}
}

// maskFilled reports a value completely covered by prior rules.
func maskFilled(value []byte, wc *workCounter) bool {
	wc.add(len(value))
	for _, c := range value {
		if c != maskFill && c != '\r' && c != '\n' {
			return false
		}
	}
	return len(value) > 0
}

// findMasks 在可见文本里找出所有要遮的范围，按位置排序。
//
// 规则按 rules 的顺序逐条应用，与 Bytes 的「逐条替换」同一语义：前一条规则遮住的字节，后一条规则看到的是填充
// （工作副本与原文等长，所以坐标始终对得上）。不能让各规则都对原文并行匹配：前一条规则的命中可以吞掉后一条规则
// 的键名（`sk-…PASSWORD="api_key :值`），赋值规则在原文上会把 `PASSWORD="api_key` 当成一个完整匹配，api_key 的值
// 就再也没有键名可认——输出还是稳定的不动点，二次清洗救不回来。
// 原文预筛保留完整范围：填充只会移除键名/值，不会生成空白、引号、分隔符；reach 在原文上的范围覆盖顺序匹配。
// 不改 lower/norm；已改变的候选段额外匹配原文，未改变的段只跑一次正则。最后合并两套范围。
// 工作副本第一次有命中时才复制（没有命中的屏幕不多一份拷贝）；渲染占位用的宽度仍取自原文。
func findMasks(plain []byte, wc *workCounter) []mask {
	lower := asciiLower(plain, wc)
	work := plain
	owned := false
	var norm []byte // (?i) 规则（带 reach 的）用的折叠副本，用到才算
	var fm *foldMap
	var masks, protected []mask
	for _, r := range rules {
		var spans [][2]int
		switch {
		case r.multi:
			if hitAny(lower, r.hints, wc) {
				spans = [][2]int{{0, len(work)}}
			}
		case r.reach != nil:
			if norm == nil {
				norm, fm = foldNorm(plain, lower, wc)
			}
			spans = hintLines(norm, norm, r, wc)
			if fm != nil {
				if wc != nil {
					wc.add(len(spans) * (1 + bits.Len(uint(len(fm.pos))))) // 每个范围边界二分一次
				}
				for k := range spans {
					spans[k] = [2]int{fm.toOriginal(spans[k][0]), fm.toOriginal(spans[k][1])}
				}
			}
		default:
			// Filling can create a word boundary, so do not gate candidates
			// on the original preceding byte once the work copy differs.
			candidate := r
			if owned {
				candidate.gate = nil
			}
			spans = hintLines(plain, lower, candidate, wc)
		}
		first := len(masks)
		for _, sp := range spans {
			protectedStart, sequentialStart := len(protected), len(masks)
			seg := work[sp[0]:sp[1]]
			original := plain[sp[0]:sp[1]]
			if owned && !wc.equal(seg, original) {
				matches := wc.findAll(r.re, original)
				// Reuse only unchanged matches or fully filled values. Rules
				// whose non-value syntax accepts maskFill (URL userinfo) also
				// need unchanged gaps: all differences must lie inside original
				// values that were fully filled. With no original matches, any
				// difference then requires the sequential scan. Literal-key rules
				// rejecting maskFill outside values need only the per-match check.
				reuse := r.group > 0
				pos := 0
				for _, m := range matches {
					a, b := m[2*r.group], m[2*r.group+1]
					prefix := m[0]
					if r.maskFillOutsideValue {
						prefix = pos
					}
					if !wc.equal(seg[prefix:a], original[prefix:a]) ||
						!wc.equal(seg[b:m[1]], original[b:m[1]]) ||
						(!wc.equal(seg[a:b], original[a:b]) && !maskFilled(seg[a:b], wc)) {
						reuse = false
						break
					}
					pos = b
				}
				if reuse && r.maskFillOutsideValue && !wc.equal(seg[pos:], original[pos:]) {
					reuse = false
				}
				for _, m := range matches {
					if r.check != nil {
						wc.add(m[1] - m[0]) // check 回调遍历命中段
						if !r.check(original, m) {
							continue
						}
					}
					a, b := m[2*r.group], m[2*r.group+1]
					if a >= b || maskFilled(seg[a:b], wc) {
						continue // already protected by a previous rule
					}
					v := mask{a: sp[0] + a, b: sp[0] + b, label: r.label}
					if reuse {
						masks = append(masks, v)
					} else {
						// Never fill work with original-only matches: doing so
						// could hide the candidates the sequential scan must find.
						protected = append(protected, v)
					}
				}
				if reuse {
					continue
				}
			}
			for _, m := range wc.findAll(r.re, seg) {
				if r.check != nil {
					wc.add(m[1] - m[0])
					if !r.check(seg, m) {
						continue
					}
				}
				a, b := m[2*r.group], m[2*r.group+1]
				if a < b {
					masks = append(masks, mask{a: sp[0] + a, b: sp[0] + b, label: r.label})
				}
			}
			// Drop original ranges already covered by this sequential scan.
			// Both lists are ordered within the span; advance once, never
			// compare every original match with every sequential match.
			kept := protected[:protectedStart]
			j := sequentialStart
			wc.add(len(protected) - protectedStart + len(masks) - sequentialStart) // 双指针各走一遍
			for _, originalMask := range protected[protectedStart:] {
				for j < len(masks) && masks[j].b <= originalMask.a {
					j++
				}
				if j < len(masks) && masks[j].a <= originalMask.a && masks[j].b >= originalMask.b {
					continue
				}
				kept = append(kept, originalMask)
			}
			protected = kept
		}
		if found := masks[first:]; len(found) > 0 {
			if !owned {
				work = append([]byte(nil), plain...) // 不先清零再复制
				owned = true
			}
			fillMasked(work, found, wc)
		}
	}
	masks = append(masks, protected...)
	if len(masks) == 0 {
		return nil
	}
	wc.add(len(masks)) // 排序与合并
	sort.SliceStable(masks, func(i, j int) bool { return masks[i].a < masks[j].a })
	merged := masks[:1]
	for _, m := range masks[1:] {
		last := &merged[len(merged)-1]
		if m.a < last.b {
			if m.b > last.b {
				last.b = m.b
			}
			continue
		}
		merged = append(merged, m)
	}
	return merged
}

func hitAny(lower []byte, hints []string, wc *workCounter) bool {
	for _, h := range hints {
		if wc.contains(lower, []byte(h)) {
			return true
		}
	}
	return false
}

// hintLines 返回出现过任一线索的行（按 \n 切）的范围，已合并去重、按位置排序。
// 带 reach 的规则（赋值、Bearer、AWS secret）：每个线索都单独算一次范围，线索位置只前进一个线索长度——
// 同一行里前面的候选（值太短、根本不是秘密）不能让后面需要跨行的候选被跳过。重叠的范围随扫随并，不堆成长列表。
// 其余规则整行扫一次，直接跳到行尾。
func hintLines(plain, lower []byte, r rule, wc *workCounter) [][2]int {
	var lines [][2]int
	sc := newScanner(plain, wc)
	for _, h := range r.hints {
		needle := []byte(h)
		base := len(lines)            // 本线索词产生的范围从这里开始，按起点递增，随扫随并
		hlA, hlB, hlOK := 0, 0, false // 线索所在行的 [行首, 行尾]，同一行内的线索共用
		for from := 0; ; {
			i := wc.index(lower[from:], needle)
			if i < 0 {
				break
			}
			i += from
			if r.reach == nil && r.gate != nil && !r.gate(plain, i, len(needle)) {
				from = i + len(needle)
				continue
			}
			if !hlOK || i < hlA || i > hlB {
				hlA = wc.lastIndexByte(plain[:i], '\n') + 1
				hlB = lineEnd(plain, i, wc)
				hlOK = true
			}
			le := hlB
			if r.reach != nil {
				end, ok := r.reach(sc, i, len(needle))
				if !ok {
					from = i + len(needle)
					continue
				}
				if end > le {
					le = end
				}
				from = i + len(needle)
			} else {
				from = le
			}
			if n := len(lines); n > base && hlA <= lines[n-1][1] {
				if le > lines[n-1][1] {
					lines[n-1][1] = le
				}
			} else {
				lines = append(lines, [2]int{hlA, le})
			}
			if from >= len(plain) {
				break
			}
		}
	}
	if len(lines) < 2 {
		return lines
	}
	wc.add(len(lines)) // 排序与合并
	sort.Slice(lines, func(i, j int) bool { return lines[i][0] < lines[j][0] })
	merged := lines[:1]
	for _, l := range lines[1:] {
		last := &merged[len(merged)-1]
		if l[0] <= last[1] {
			if l[1] > last[1] {
				last[1] = l[1]
			}
			continue
		}
		merged = append(merged, l)
	}
	return merged
}

// render 把可见文本、转义序列和要遮的范围拼回终端字节：转义序列 pos 在 [a,b) 内的挪到占位之前（保序），
// pos == b 的仍在 plain[b] 之前，文末的转义序列放在最后。
func render(plain []byte, escs []escSeq, masks []mask, wc *workCounter) []byte {
	out := make([]byte, 0, len(plain)+len(escs)*4)
	ei, cur := 0, 0
	copied := 0 // 写进 out 的字节数（含占位），结束时记一笔
	// 把 [cur, to) 的可见文本连同其间的转义序列写出（位置 < to 的转义序列写在对应字节之前）。
	emit := func(to int) {
		for ei < len(escs) && escs[ei].pos < to {
			out = append(out, plain[cur:escs[ei].pos]...)
			copied += escs[ei].pos - cur + len(escs[ei].seq) + 1
			cur = escs[ei].pos
			out = append(out, escs[ei].seq...)
			ei++
		}
		out = append(out, plain[cur:to]...)
		copied += to - cur
		cur = to
	}
	for _, m := range masks {
		emit(m.a)
		for ei < len(escs) && escs[ei].pos < m.b {
			out = append(out, escs[ei].seq...)
			copied += len(escs[ei].seq) + 1
			ei++
		}
		placeholder := fit(plain[m.a:m.b], m.label, wc)
		out = append(out, placeholder...)
		copied += len(placeholder) + 1
		cur = m.b
	}
	emit(len(plain))
	for ; ei < len(escs); ei++ {
		out = append(out, escs[ei].seq...)
		copied += len(escs[ei].seq) + 1
	}
	wc.add(copied)
	return out
}

// displayWidth 是 ansi.StringWidth 的快路：纯可打印 ASCII 每个字节宽 1，不必走字素迭代；其余原样交给 ansi。
func displayWidth(line []byte, wc *workCounter) int {
	for i, c := range line {
		if c < 0x20 || c >= 0x7f {
			wc.add(i + 1)
			return wc.stringWidth(line)
		}
	}
	wc.add(len(line))
	return len(line)
}

// fit 生成与 secret 同样显示宽度的占位：够长就是「占位 + * 补齐」，不够长就是 [***]；
// 跨行的（PEM 私钥）逐行保持宽度，换行原样保留。
func fit(secret []byte, label string, wc *workCounter) []byte {
	var out []byte
	first := true
	for len(secret) > 0 {
		n := wc.indexAny(secret, "\r\n")
		line := secret
		if n >= 0 {
			line = secret[:n]
		}
		w := displayWidth(line, wc)
		if w == 0 && len(line) > 0 {
			if wc.validUTF8(line) && !wc.hasControl(line) {
				// A reserved zero-column value keeps following text out of the
				// assignment without adding cells or preserving secret bytes.
				out = append(out, zeroWidthMask...)
			} else {
				// Invalid UTF-8 and cursor-affecting controls are not inert
				// zero-width text; keep their visible replacement policy.
				w = wc.runeCount(line)
			}
		}
		if w > 0 {
			switch {
			case first && w >= len(label):
				out = append(out, label...)
				out = append(out, wc.repeat("*", w-len(label))...)
			case w >= 3:
				// 放不下标签：用带括号的 [***]。纯 * 会被赋值类规则的值类当成值字符，
				// 再洗一遍时紧挨着它的短残片（本来不够长、不算秘密）就变成「值」了——括号让值在这里断开，与 Bytes 的占位一致。
				out = append(out, '[')
				out = append(out, wc.repeat("*", w-2)...)
				out = append(out, ']')
			default:
				out = append(out, wc.repeat("*", w)...)
			}
			first = false
		}
		if n < 0 {
			break
		}
		k := n
		for k < len(secret) && (secret[k] == '\r' || secret[k] == '\n') {
			k++
		}
		wc.add(k - n)
		out = append(out, secret[n:k]...)
		secret = secret[k:]
	}
	return out
}
