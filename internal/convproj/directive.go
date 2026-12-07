package convproj

import (
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

// ── Codex 正文里的指令 → 占位 + embeds─────────────────────────────
//
// 形态 :name[label]{k="v" k2=v2}：一个冒号行内、两个冒号块级、三个及以上不是指令。代码围栏、缩进代码、
// 行内代码里的不算。只认 Codex 命名空间里的名字，其余 :xxx{} 原样留在正文。识别出的整段换成
// \uE200N\uE201，N 是它在 Embeds 里的下标。语法只在这里实现一份：网页与 MCP 都只读投影产物。

const maxEmbedValue = 200 // other 的每个属性值最多留多少字

// embedPlaceholder 是第 n 个 embed 在正文里的占位。
func embedPlaceholder(n int) string {
	return string(wire.ConvEmbedOpen) + strconv.Itoa(n) + string(wire.ConvEmbedClose)
}

// stripEmbedMarks 删掉原文里本来就有的占位字符，杜绝冒充（它们本就不可见）。
func stripEmbedMarks(s string) string {
	if !strings.ContainsRune(s, wire.ConvEmbedOpen) && !strings.ContainsRune(s, wire.ConvEmbedClose) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if r == wire.ConvEmbedOpen || r == wire.ConvEmbedClose {
			return -1
		}
		return r
	}, s)
}

// directiveMatch 是一行里认出来的一段指令（字节区间在行内）。
type directiveMatch struct {
	start, end int
	colons     int
	embed      wire.ConvEmbed
}

// parseCodexDirectives 把 Codex 正文里的指令换成占位，返回新正文与 embeds。cwd 用于补全相对路径。
func parseCodexDirectives(text, cwd string) (string, []wire.ConvEmbed) {
	text = stripEmbedMarks(text)
	if !strings.Contains(text, ":") || !strings.Contains(text, "{") {
		return text, nil
	}
	lines := strings.SplitAfter(text, "\n")
	var embeds []wire.ConvEmbed
	var out strings.Builder
	out.Grow(len(text))
	var fenceChar byte
	fenceLen := 0
	prevBlank, prevIndented := true, false
	for _, raw := range lines {
		body := strings.TrimSuffix(raw, "\n")
		eol := raw[len(body):]
		body, cr := strings.CutSuffix(body, "\r")
		if cr {
			eol = "\r" + eol
		}
		blank := strings.TrimSpace(body) == ""
		// 代码围栏：进 / 出围栏的那一行和围栏内的行整行跳过。
		if ch, n, rest := fenceOpener(body); n > 0 {
			if fenceLen == 0 {
				fenceChar, fenceLen = ch, n
				out.WriteString(raw)
				prevBlank, prevIndented = false, false
				continue
			}
			if ch == fenceChar && n >= fenceLen && strings.TrimSpace(rest) == "" {
				fenceLen = 0
				out.WriteString(raw)
				prevBlank, prevIndented = false, false
				continue
			}
		}
		if fenceLen > 0 {
			out.WriteString(raw)
			continue
		}
		// 缩进代码：4 个空格或 Tab 开头，且上一行是空行或也是缩进代码。
		if !blank && (strings.HasPrefix(body, "    ") || strings.HasPrefix(body, "\t")) && (prevBlank || prevIndented) {
			out.WriteString(raw)
			prevBlank, prevIndented = false, true
			continue
		}
		if !blank {
			prevIndented = false
		}
		prevBlank = blank
		ms := scanDirectiveLine(body, cwd)
		if len(ms) == 0 {
			out.WriteString(raw)
			continue
		}
		out.WriteString(replaceDirectiveLine(body, ms, &embeds))
		out.WriteString(eol)
	}
	if len(embeds) == 0 {
		return text, nil
	}
	return out.String(), embeds
}

// fenceOpener 认一行是否以围栏开头（去掉最多 3 个前导空格后是 ``` 或 ~~~），回围栏字符、长度与其后的文字。
func fenceOpener(line string) (byte, int, string) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) || (line[i] != '`' && line[i] != '~') {
		return 0, 0, ""
	}
	ch := line[i]
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	if j-i < 3 {
		return 0, 0, ""
	}
	return ch, j - i, line[j:]
}

// codeSpans 按 CommonMark 的规则在一行里配对反引号串（同长度闭合），回被代码占住的字节区间。
func codeSpans(line string) [][2]int {
	var spans [][2]int
	for i := 0; i < len(line); {
		if line[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(line) && line[j] == '`' {
			j++
		}
		n := j - i
		closed := -1
		for k := j; k < len(line); {
			if line[k] != '`' {
				k++
				continue
			}
			m := k
			for m < len(line) && line[m] == '`' {
				m++
			}
			if m-k == n {
				closed = m
				break
			}
			k = m
		}
		if closed < 0 {
			i = j // 没有闭合：这串反引号是普通文字
			continue
		}
		spans = append(spans, [2]int{i, closed})
		i = closed
	}
	return spans
}

func isASCIIAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// scanDirectiveLine 从左到右找一行里的指令。
func scanDirectiveLine(line, cwd string) []directiveMatch {
	if !strings.Contains(line, ":") {
		return nil
	}
	spans := codeSpans(line)
	inCode := func(i int) (int, bool) {
		for _, sp := range spans {
			if i >= sp[0] && i < sp[1] {
				return sp[1], true
			}
		}
		return 0, false
	}
	var ms []directiveMatch
	for i := 0; i < len(line); {
		if end, ok := inCode(i); ok {
			i = end
			continue
		}
		if line[i] != ':' {
			i++
			continue
		}
		// 前一个字符不能是冒号、字母、数字、_、/、\（避开 http://、a:b、C:\）。
		if i > 0 {
			if c := line[i-1]; c == ':' || c == '_' || c == '/' || c == '\\' || isASCIIAlnum(c) {
				i++
				continue
			}
		}
		n := 0
		for i+n < len(line) && line[i+n] == ':' {
			n++
		}
		if n >= 3 {
			i += n
			continue
		}
		m, ok := parseDirectiveAt(line, i, n, cwd)
		if !ok {
			i += n
			continue
		}
		if _, overlaps := inCode(m.end - 1); overlaps {
			i += n
			continue
		}
		ms = append(ms, m)
		i = m.end
	}
	return ms
}

// parseDirectiveAt 在 line[i:] 处按 :name[label]{attrs} 解析；任一步不合就回 false（整段原样留下）。
func parseDirectiveAt(line string, i, colons int, cwd string) (directiveMatch, bool) {
	j := i + colons
	k := j
	if k >= len(line) || line[k] < 'a' || line[k] > 'z' {
		return directiveMatch{}, false
	}
	for k < len(line) && (line[k] >= 'a' && line[k] <= 'z' || line[k] >= '0' && line[k] <= '9' || line[k] == '-') {
		k++
	}
	name := line[j:k]
	if !codexDirectiveName(name) {
		return directiveMatch{}, false
	}
	label, hasLabel := "", false
	if k < len(line) && line[k] == '[' {
		var b strings.Builder
		closed := false
		for k++; k < len(line); k++ {
			c := line[k]
			if c == '\\' && k+1 < len(line) && line[k+1] == ']' {
				b.WriteByte(']')
				k++
				continue
			}
			if c == ']' {
				closed = true
				k++
				break
			}
			b.WriteByte(c)
		}
		if !closed {
			return directiveMatch{}, false
		}
		label, hasLabel = b.String(), true
	}
	if k >= len(line) || line[k] != '{' {
		return directiveMatch{}, false
	}
	// 到同一行内第一个不在引号里的 }。
	end := -1
	inQuote := false
	for q := k + 1; q < len(line); q++ {
		c := line[q]
		if inQuote {
			if c == '\\' && q+1 < len(line) {
				q++
				continue
			}
			if c == '"' {
				inQuote = false
			}
			continue
		}
		if c == '"' {
			inQuote = true
			continue
		}
		if c == '}' {
			end = q
			break
		}
	}
	if end < 0 {
		return directiveMatch{}, false
	}
	keys, vals, ok := parseDirectiveAttrs(line[k+1 : end])
	if !ok {
		return directiveMatch{}, false
	}
	_ = hasLabel
	e := buildEmbed(name, label, keys, vals, cwd)
	if colons == 2 || name == "codex-inline-vis" {
		e.Layout = wire.ConvEmbedLayoutBlock
	}
	return directiveMatch{start: i, end: end + 1, colons: colons, embed: e}, true
}

// codexDirectiveName：只认 Codex 命名空间里的名字。
func codexDirectiveName(name string) bool {
	return strings.HasPrefix(name, "codex-") || strings.HasPrefix(name, "git-") || name == "code-comment"
}

// parseDirectiveAttrs 按空白切 key=value；同名属性取最后一个，keys 按第一次出现的顺序。
func parseDirectiveAttrs(s string) ([]string, map[string]string, bool) {
	vals := map[string]string{}
	var keys []string
	i := 0
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			return keys, vals, true
		}
		ks := i
		if c := s[i]; !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_') {
			return nil, nil, false
		}
		for i < len(s) && (isASCIIAlnum(s[i]) || s[i] == '_' || s[i] == '-') {
			i++
		}
		key := s[ks:i]
		if i >= len(s) || s[i] != '=' {
			return nil, nil, false
		}
		i++
		var val string
		if i < len(s) && s[i] == '"' {
			var b strings.Builder
			closed := false
			for i++; i < len(s); i++ {
				c := s[i]
				if c == '\\' && i+1 < len(s) {
					switch s[i+1] {
					case '"':
						b.WriteByte('"')
					case '\\':
						b.WriteByte('\\')
					default:
						b.WriteByte('\\')
						b.WriteByte(s[i+1])
					}
					i++
					continue
				}
				if c == '"' {
					closed = true
					i++
					break
				}
				b.WriteByte(c)
			}
			if !closed {
				return nil, nil, false
			}
			val = b.String()
		} else {
			vs := i
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '}' && s[i] != '"' {
				i++
			}
			if i == vs {
				return nil, nil, false
			}
			val = s[vs:i]
		}
		if i < len(s) && s[i] != ' ' && s[i] != '\t' {
			return nil, nil, false
		}
		if _, seen := vals[key]; !seen {
			keys = append(keys, key)
		}
		vals[key] = val
	}
}

// buildEmbed 把一处指令转换为结构化嵌入内容。
func buildEmbed(name, label string, keys []string, vals map[string]string, cwd string) wire.ConvEmbed {
	e := wire.ConvEmbed{Directive: name, Layout: wire.ConvEmbedLayoutInline}
	switch name {
	case "codex-file-citation":
		p, ok := vals["path"]
		if !ok || p == "" {
			return otherEmbed(e, label, keys, vals)
		}
		switch vals["purpose"] {
		case wire.ConvEmbedPurposeOutput, wire.ConvEmbedPurposeSource:
			e.Purpose = vals["purpose"]
		}
		e.Locator = embedLocator(vals)
		fileTarget(&e, p, label, vals["mode"] == "live", vals["artifact_kind"], cwd)
		return e
	case "codex-inline-vis":
		p, ok := vals["file"]
		if !ok || p == "" {
			return otherEmbed(e, label, keys, vals)
		}
		e.Purpose = wire.ConvEmbedPurposeVisualization
		fileTarget(&e, p, label, false, "", cwd)
		return e
	case "codex-followup":
		prompt, ok := vals["prompt"]
		if !ok || strings.TrimSpace(prompt) == "" {
			return otherEmbed(e, label, keys, vals)
		}
		e.Kind = wire.ConvEmbedKindFollowup
		e.Prompt = prompt
		e.Label = label
		if e.Label == "" {
			e.Label = clipRunes(prompt, 40)
		}
		return e
	}
	return otherEmbed(e, label, keys, vals)
}

func otherEmbed(e wire.ConvEmbed, label string, keys []string, vals map[string]string) wire.ConvEmbed {
	e.Kind = wire.ConvEmbedKindOther
	e.Label = label
	e.Path, e.Name, e.Format, e.Purpose, e.Locator, e.Prompt = "", "", "", "", nil, ""
	for _, k := range keys {
		if v := vals[k]; v != "" {
			e.Values = append(e.Values, clipRunes(v, maxEmbedValue))
		}
	}
	return e
}

// fileTarget 判定引用指向哪里：本机绝对路径（file）、网址（link）、在线文稿或认不出的写法（live）。
func fileTarget(e *wire.ConvEmbed, p, label string, live bool, artifactKind, cwd string) {
	e.Label = label
	switch {
	case live:
	case strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://"):
		e.Kind = wire.ConvEmbedKindLink
		e.Path = p
		if u, err := url.Parse(p); err == nil {
			e.Name = u.Hostname()
		}
		e.Format = formatOfArtifactKind(artifactKind)
		if e.Format == "" {
			e.Format = wire.FileFormatWeb
		}
		return
	case strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~/") || isWindowsAbs(p):
		setFile(e, p, artifactKind)
		return
	case path.IsAbs(cwd) && !strings.Contains(p, "://"):
		setFile(e, path.Join(cwd, p), artifactKind)
		return
	}
	e.Kind = wire.ConvEmbedKindLive
	e.Path = ""
	e.Name = label
	e.Format = formatOfArtifactKind(artifactKind)
	if e.Format == "" {
		e.Format = wire.FileFormatFile
	}
}

func setFile(e *wire.ConvEmbed, p, artifactKind string) {
	e.Kind = wire.ConvEmbedKindFile
	e.Path = p
	e.Name = embedName(p)
	e.Format = wire.FileFormatOfExt(e.Name)
	if e.Format == "" {
		e.Format = formatOfArtifactKind(artifactKind)
	}
	if e.Format == "" {
		e.Format = wire.FileFormatFile
	}
}

// isWindowsAbs：X:\ 开头。
func isWindowsAbs(p string) bool {
	return len(p) >= 3 && (p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z') && p[1] == ':' && p[2] == '\\'
}

// embedName 是路径的最后一段（同时认 / 与 \）。
func embedName(p string) string {
	p = strings.TrimRight(p, `/\`)
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func formatOfArtifactKind(k string) string {
	switch k {
	case "workbook":
		return wire.FileFormatSheet
	case "presentation":
		return wire.FileFormatSlides
	case "document":
		return wire.FileFormatWord
	}
	return ""
}

func embedLocator(vals map[string]string) *wire.ConvEmbedLocator {
	var l wire.ConvEmbedLocator
	l.Sheet = vals["sheet"]
	l.Range = vals["range"]
	if n, err := strconv.Atoi(vals["page_number"]); err == nil && n > 0 {
		l.Page = n
	}
	if l == (wire.ConvEmbedLocator{}) {
		return nil
	}
	return &l
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

// replaceDirectiveLine 把一行里的指令换成占位。只剩空白的行上全是块级；块级夹在文字里时前后补换行让它独占一行。
func replaceDirectiveLine(line string, ms []directiveMatch, embeds *[]wire.ConvEmbed) string {
	var rest strings.Builder
	prev := 0
	for _, m := range ms {
		rest.WriteString(line[prev:m.start])
		prev = m.end
	}
	rest.WriteString(line[prev:])
	if strings.TrimSpace(rest.String()) == "" {
		lead := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		trail := line[len(strings.TrimRight(line, " \t")):]
		parts := make([]string, len(ms))
		for i, m := range ms {
			m.embed.Layout = wire.ConvEmbedLayoutBlock
			parts[i] = embedPlaceholder(len(*embeds))
			*embeds = append(*embeds, m.embed)
		}
		return lead + strings.Join(parts, " ") + trail
	}
	var b strings.Builder
	prev = 0
	for idx, m := range ms {
		b.WriteString(line[prev:m.start])
		ph := embedPlaceholder(len(*embeds))
		*embeds = append(*embeds, m.embed)
		if m.embed.Layout == wire.ConvEmbedLayoutBlock {
			if strings.TrimSpace(lastLine(b.String())) != "" {
				b.WriteString("\n")
			}
			b.WriteString(ph)
			after := line[m.end:]
			if idx+1 < len(ms) {
				after = line[m.end:ms[idx+1].start]
			}
			if strings.TrimSpace(after) != "" || (idx+1 < len(ms) && ms[idx+1].embed.Layout != wire.ConvEmbedLayoutBlock) {
				b.WriteString("\n")
			}
		} else {
			b.WriteString(ph)
		}
		prev = m.end
	}
	b.WriteString(line[prev:])
	return b.String()
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// pruneEmbeds 用在截断之后：删掉不完整的占位，只留正文里还有占位的 embeds，并按出现顺序重新编号。
func pruneEmbeds(text string, embeds []wire.ConvEmbed) (string, []wire.ConvEmbed) {
	if len(embeds) == 0 {
		return stripEmbedMarks(text), nil
	}
	var b strings.Builder
	b.Grow(len(text))
	var kept []wire.ConvEmbed
	open := string(wire.ConvEmbedOpen)
	closeMark := string(wire.ConvEmbedClose)
	for {
		i := strings.Index(text, open)
		if i < 0 {
			b.WriteString(strings.ReplaceAll(text, closeMark, ""))
			break
		}
		b.WriteString(strings.ReplaceAll(text[:i], closeMark, ""))
		rest := text[i+len(open):]
		d := 0
		for d < len(rest) && rest[d] >= '0' && rest[d] <= '9' {
			d++
		}
		if strings.HasPrefix(rest[d:], closeMark) {
			if n, err := strconv.Atoi(rest[:d]); err == nil && n >= 0 && n < len(embeds) {
				b.WriteString(embedPlaceholder(len(kept)))
				kept = append(kept, embeds[n])
			}
			text = rest[d+len(closeMark):]
			continue
		}
		// 半截占位（截断落在中间）：连同序号一起删掉。
		text = rest[d:]
	}
	return b.String(), kept
}

// PlainText 是条目正文给人读 / 给检索用的纯文字：占位换成显示名（file / link / live 用 Name，没有就用格式；
// followup 用 Label；other 用 Label 或 Values 连起来）。
func PlainText(it wire.ConvItem) string {
	if !strings.ContainsRune(it.Text, wire.ConvEmbedOpen) {
		return it.Text
	}
	return ReplaceEmbeds(it.Text, func(n int) string {
		if n < 0 || n >= len(it.Embeds) {
			return ""
		}
		return EmbedDisplayName(it.Embeds[n])
	})
}

// EmbedDisplayName 是一个 embed 给人读的名字。
func EmbedDisplayName(e wire.ConvEmbed) string {
	switch e.Kind {
	case wire.ConvEmbedKindFile, wire.ConvEmbedKindLink, wire.ConvEmbedKindLive:
		if e.Name != "" {
			return e.Name
		}
		if e.Label != "" {
			return e.Label
		}
		return e.Format
	case wire.ConvEmbedKindFollowup:
		return e.Label
	}
	if e.Label != "" {
		return e.Label
	}
	return strings.Join(e.Values, " ")
}

// ReplaceEmbeds 把正文里每个完整占位换成 repl(序号) 的结果；不完整的占位字符删掉。
func ReplaceEmbeds(text string, repl func(n int) string) string {
	var b strings.Builder
	open := string(wire.ConvEmbedOpen)
	closeMark := string(wire.ConvEmbedClose)
	for {
		i := strings.Index(text, open)
		if i < 0 {
			b.WriteString(strings.ReplaceAll(text, closeMark, ""))
			return b.String()
		}
		b.WriteString(strings.ReplaceAll(text[:i], closeMark, ""))
		rest := text[i+len(open):]
		d := 0
		for d < len(rest) && rest[d] >= '0' && rest[d] <= '9' {
			d++
		}
		if d > 0 && strings.HasPrefix(rest[d:], closeMark) {
			n, _ := strconv.Atoi(rest[:d])
			b.WriteString(repl(n))
			text = rest[d+len(closeMark):]
			continue
		}
		text = rest[d:]
	}
}
