package textx

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	mdFence     = regexp.MustCompile("^\\s*(?:>\\s?)*(?:(?:[-*+]|\\d+[.)])\\s+)?(`{3,}|~{3,})([^`]*)$")
	mdHeading   = regexp.MustCompile(`^\s{0,3}#{1,6}(?:\s+|$)`)
	mdHeadEnd   = regexp.MustCompile(`\s+#+\s*$`)
	mdQuote     = regexp.MustCompile(`^\s*(?:>\s?)+`)
	mdBullet    = regexp.MustCompile(`^(\s*)[-*+]\s+`)
	mdTask      = regexp.MustCompile(`^(\s*(?:-|\d+[.)])\s+)\[([ xX])\]\s+`)
	mdRule      = regexp.MustCompile(`^\s*(?:(?:-\s*){3,}|(?:\*\s*){3,}|(?:_\s*){3,})\s*$`)
	mdLayout    = regexp.MustCompile(`^\s*={2,}\s*$|^\s*\|?\s*:?-+:?\s*(?:\|\s*:?-+:?\s*)+\|?\s*$|^\s*\|\s*:?-+:?\s*\|\s*$`)
	mdMarksOnly = regexp.MustCompile(`^[\s>#*+|~_=-]*$`)
	mdLink      = regexp.MustCompile(`!?\[([^\[\]]*)\]\(\s*<?([^\s()<>]*(?:\([^\s()]*\)[^\s()<>]*)*)>?(?:\s+"[^"]*")?\s*\)`)
	mdAutolink  = regexp.MustCompile(`<((?:https?://|mailto:)[^\s<>]+)>`)
	mdBareURL   = regexp.MustCompile(`https?://[^\s<>*\x00]+`)
	mdSpans     = []*regexp.Regexp{
		regexp.MustCompile(`\*\*([^\s*](?:.*?[^\s])?)\*\*`),
		regexp.MustCompile(`~~(\S(?:.*?\S)?)~~`),
		regexp.MustCompile(`\*([^\s*](?:[^*]*[^\s*])?)\*`),
	}
	mdUnderline = regexp.MustCompile(`(^|[^\pL\pN_])(?:__([^\s_](?:.*?\S)?)__|_([^\s_](?:[^_]*[^\s_])?)_)($|[^\pL\pN_])`)
)

// PlainMarkdown turns Markdown into text for places that cannot render it, such
// as notifications. It keeps the words, line breaks, lists and code, and writes
// a link as its text followed by its address.
func PlainMarkdown(text string) string {
	var out []string
	fence := ""
	for _, line := range strings.Split(strings.ReplaceAll(text, "\x00", ""), "\n") {
		if next, marker := mdFenceAfter(fence, line); marker {
			fence = next
			continue
		}
		if fence == "" && mdLayout.MatchString(line) { // under a table head or a title
			continue
		}
		if fence == "" {
			line = plainMarkdownLine(line)
		}
		if strings.TrimSpace(line) == "" && (len(out) == 0 || out[len(out)-1] == "") {
			continue
		}
		out = append(out, strings.TrimRight(line, " \t\r"))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// mdFenceAfter reports whether line opens or closes a code block, and the fence
// that is open after it.
func mdFenceAfter(open, line string) (string, bool) {
	m := mdFence.FindStringSubmatch(strings.TrimRight(line, "\r"))
	switch {
	case m == nil:
		return open, false
	case open == "":
		return m[1], true
	case strings.HasPrefix(m[1], open) && strings.TrimSpace(m[2]) == "":
		return "", true
	}
	return open, false
}

func plainMarkdownLine(line string) string {
	line = mdQuote.ReplaceAllString(line, "")
	if mdRule.MatchString(line) {
		return ""
	}
	if mdHeading.MatchString(line) {
		line = mdHeadEnd.ReplaceAllString(mdHeading.ReplaceAllString(line, ""), "")
	}
	line = mdBullet.ReplaceAllString(line, "$1- ")
	if m := mdTask.FindStringSubmatch(line); m != nil {
		box := "☑ "
		if m[2] == " " {
			box = "☐ "
		}
		line = m[1] + box + line[len(m[0]):]
	}

	kept := mdKeeper{}
	line = kept.addresses(kept.literals(line))
	if row := strings.TrimSpace(line); len(row) > 1 && row[0] == '|' {
		cells := strings.Split(strings.TrimSuffix(row[1:], "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		line = strings.Join(cells, " | ")
	}
	for _, span := range mdSpans {
		line = span.ReplaceAllString(line, "$1")
	}
	for range 2 { // neighbours share the character between them
		line = mdUnderline.ReplaceAllString(line, "$1$2$3$4")
	}
	return kept.restore(line)
}

// mdKeeper sets code, escaped characters and addresses aside so that the marks
// inside them stay as written.
type mdKeeper []string

func (k *mdKeeper) keep(s string) string {
	*k = append(*k, s)
	return "\x00" + strconv.Itoa(len(*k)-1) + "\x00"
}

func (k *mdKeeper) literals(line string) string {
	var b strings.Builder
	for i := 0; i < len(line); {
		if line[i] == '\\' && i+1 < len(line) && mdEscapable(line[i+1]) {
			b.WriteString(k.keep(line[i+1 : i+2]))
			i += 2
			continue
		}
		if line[i] != '`' {
			b.WriteByte(line[i])
			i++
			continue
		}
		run := mdRun(line[i:])
		end := mdCodeEnd(line[i+run:], run)
		if end < 0 {
			b.WriteString(line[i : i+run])
			i += run
			continue
		}
		b.WriteString(k.keep(strings.TrimSpace(line[i+run : i+run+end])))
		i += run + end + run
	}
	return b.String()
}

func (k *mdKeeper) addresses(line string) string {
	for range 2 { // an image can be the text of a link
		line = mdLink.ReplaceAllStringFunc(line, func(s string) string {
			m := mdLink.FindStringSubmatch(s)
			switch {
			case m[2] == "":
				return m[1]
			case m[1] == "" || m[1] == m[2]:
				return k.keep(m[2])
			}
			return m[1] + " (" + k.keep(m[2]) + ")"
		})
	}
	line = mdAutolink.ReplaceAllStringFunc(line, func(s string) string { return k.keep(s[1 : len(s)-1]) })
	return mdBareURL.ReplaceAllStringFunc(line, k.keep)
}

// restore puts back what was set aside; an address can itself hold an escaped
// character, which was always set aside earlier.
func (k *mdKeeper) restore(line string) string {
	for i := len(*k) - 1; i >= 0; i-- {
		line = strings.Replace(line, "\x00"+strconv.Itoa(i)+"\x00", (*k)[i], 1)
	}
	return line
}

func mdEscapable(c byte) bool {
	return c < 0x80 && (unicode.IsPunct(rune(c)) || unicode.IsSymbol(rune(c)))
}

// mdRun is the length of the run of the first character of s.
func mdRun(s string) int {
	return len(s) - len(strings.TrimLeft(s, s[:1]))
}

// mdCodeEnd finds the run of exactly n backticks that closes a code span.
func mdCodeEnd(s string, n int) int {
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		run := mdRun(s[i:])
		if run == n {
			return i
		}
		i += run
	}
	return -1
}

// ClipMarkdown shortens Markdown to at most limit characters without leaving
// half a mark at the end: emphasis and code cut in the middle are closed, and a
// link cut in the middle is dropped.
func ClipMarkdown(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	text = string(runes) // invalid bytes become one character each, so offsets agree
	for n := limit - 1; n > 0; n-- {
		if clipped := clipMarkdownAt(text, len(string(runes[:n]))); utf8.RuneCountInString(clipped) <= limit {
			return clipped
		}
	}
	return "…"
}

func clipMarkdownAt(text string, at int) string {
	start := strings.LastIndexByte(text[:at], '\n') + 1
	fence := ""
	for _, line := range strings.Split(text[:start], "\n") {
		if next, marker := mdFenceAfter(fence, line); marker {
			fence = next
		}
	}
	line, _, _ := strings.Cut(text[start:], "\n")
	_, marker := mdFenceAfter(fence, line)
	if fence != "" && !marker {
		return text[:at] + "…"
	}
	cut, open := mdCut(line, at-start)
	body := strings.TrimRight(line[:cut], " \t")
	if marker || mdMarksOnly.MatchString(body) {
		return strings.TrimSpace(strings.TrimRight(text[:start], "\n") + "\n…")
	}
	body += "…"
	for i := len(open) - 1; i >= 0; i-- {
		body += open[i]
	}
	return text[:start] + body
}

// mdCut moves a cut out of the middle of a mark or a link, and returns the
// marks that are still open there.
func mdCut(line string, cut int) (int, []string) {
	var open []string
	for i := 0; i < cut; {
		run := mdRun(line[i:])
		switch line[i] {
		case '\\':
			if i+2 > cut {
				return i, open
			}
			i += 2
		case '`':
			end := mdCodeEnd(line[i+run:], run)
			after := i + run + end + run
			switch {
			case end < 0:
				i += run
			case after <= cut:
				i = after
			case i+run >= cut:
				return i, open
			default:
				return min(cut, i+run+end), append(open, line[i:i+run])
			}
		case '[', '!':
			if at := mdLink.FindStringIndex(line[i:]); at != nil && at[0] == 0 && i+at[1] > cut {
				return i, open
			}
			i++
		case '*', '_', '~':
			mark := line[i : i+run]
			rest := mdClose(open, mark)
			closes := len(rest) < len(open)
			opens := !closes && mdOpens(line, i, mark)
			if closes && i+run > cut || opens && i+run >= cut {
				return i, open
			}
			if open = rest; opens {
				open = append(open, mark)
			}
			i += run
		default:
			i++
		}
	}
	return cut, open
}

// mdClose drops the open marks that mark closes, innermost first.
func mdClose(open []string, mark string) []string {
	for len(open) > 0 && strings.HasPrefix(mark, open[len(open)-1]) {
		mark = mark[len(open[len(open)-1]):]
		open = open[:len(open)-1]
	}
	return open
}

// mdOpens reports whether the mark at i starts emphasis that ends later in line.
func mdOpens(line string, i int, mark string) bool {
	after := line[i+len(mark):]
	next, _ := utf8.DecodeRuneInString(after)
	if after == "" || unicode.IsSpace(next) || mark == "~" {
		return false
	}
	if prev, _ := utf8.DecodeLastRuneInString(line[:i]); mark[0] == '_' && (unicode.IsLetter(prev) || unicode.IsDigit(prev)) {
		return false
	}
	return strings.Contains(after, mark)
}
