package daemon

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

// 终端把长题干按列宽硬折成几行，并在每行前画一道 `│`。卡上要给人读的是题干本来的样子：去掉竖线，
// 把「被终端折断的行」接回去，把作者自己写的换行、列表、标题、引用、代码块原样留着。
//
// 判据只有一条：上一行已经排满，再放下一行开头那个词就会超出列宽——这是终端折的，不是作者换的。
// 在此之上再加几道不拼的守卫（下一行是列表 / 标题 / 引用 / 代码围栏，上一行以冒号结尾，代码块里面），
// 因为作者恰好把行写满列宽时，那一行后面的换行是他写的。

var (
	questionListRE    = regexp.MustCompile(`^\s*([-*+•]|\d{1,3}[.)])\s`)
	questionHeadingRE = regexp.MustCompile(`^\s*#{1,6}\s`)
	questionQuoteRE   = regexp.MustCompile(`^\s*>`)
)

type questionLine struct {
	text  string // 去掉竖线与其后一个空格
	width int    // 屏上原样的显示宽度（含竖线）
	blank bool
}

func questionFence(s string) bool { return strings.HasPrefix(strings.TrimSpace(s), "```") }

// questionStartsBlock 说明这一行开头是作者自己的结构，前面一定是换行。
func questionStartsBlock(s string) bool {
	return questionListRE.MatchString(s) || questionHeadingRE.MatchString(s) || questionQuoteRE.MatchString(s) || questionFence(s)
}

func questionWide(r rune) bool { return ansi.StringWidth(string(r)) > 1 }

// questionFirstToken 是下一行开头「不可再拆」的那一段：宽字符是单个字，窄字符是到空格或下一个宽字符为止的一个词。
func questionFirstToken(s string) string {
	rs := []rune(s)
	if len(rs) == 0 {
		return ""
	}
	if questionWide(rs[0]) {
		return string(rs[0])
	}
	n := 0
	for n < len(rs) && !unicode.IsSpace(rs[n]) && !questionWide(rs[n]) {
		n++
	}
	return string(rs[:n])
}

// cleanQuestionText 把屏上抓到的题干行整理成给人读的文本。cols 是终端列宽（取自题干上方那条横线）；
// cols<=0 时不拼行，只去竖线。
func cleanQuestionText(raw []string, cols int) string {
	lines := make([]questionLine, 0, len(raw))
	for _, r := range raw {
		t := strings.TrimRight(r, " ")
		body := t
		if strings.HasPrefix(body, "  ") {
			body = strings.TrimPrefix(body, "  ")
		}
		if strings.HasPrefix(body, "│") {
			body = strings.TrimPrefix(strings.TrimPrefix(body, "│"), " ")
		}
		lines = append(lines, questionLine{text: body, width: ansi.StringWidth(t), blank: strings.TrimSpace(body) == ""})
	}
	var out []string
	inFence := false
	var prev *questionLine
	for i := range lines {
		l := lines[i]
		if l.blank {
			out = append(out, "")
			prev = nil
			continue
		}
		fence := questionFence(l.text)
		if prev != nil && cols > 0 && !inFence && !fence && !questionFence(prev.text) && !questionStartsBlock(l.text) &&
			!strings.HasSuffix(prev.text, ":") && !strings.HasSuffix(prev.text, "：") {
			next := strings.TrimLeft(l.text, " ")
			last, _ := utf8.DecodeLastRuneInString(prev.text)
			first, _ := utf8.DecodeRuneInString(next)
			sep := " "
			if questionWide(last) || questionWide(first) {
				sep = ""
			}
			if prev.width+len(sep)+ansi.StringWidth(questionFirstToken(next)) > cols {
				out[len(out)-1] += sep + next
				prev = &questionLine{text: out[len(out)-1], width: l.width}
				continue
			}
		}
		if fence {
			inFence = !inFence
		}
		out = append(out, l.text)
		prev = &questionLine{text: l.text, width: l.width}
	}
	for len(out) > 0 && out[0] == "" {
		out = out[1:]
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}
