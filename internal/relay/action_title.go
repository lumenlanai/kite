package relay

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// 标题位的唯一收敛口。
//
// 🔴 会话名此前是**任务正文原样搬过来**：`actionSessionTaskTitle` 直接返回工单 objective，
// 一个字符都不截。而 objective 是正文位——调用方为了把上下文说全，往里塞了整份结构化载荷。
// 结果是机群树里每条会话都顶着几百字的一行，前几十字还都一样，用户根本分不出哪条是哪条。
//
// 这里是硬防线：**不管调用方给多长，落到标题位的一律收敛**。软约束（工具说明、任务书里
// 要求「标题简短、清晰、表意」）负责让来源本身就短；但软约束是请求，不是保证——真正保证
// 界面可读的只能是这一层。两者都要有：只有软约束会漏，只有硬截断会把本可读的标题切在半句上。

// maxActionTitleRunes 是标题位的硬上限。
//
// 取 48 是按显示宽度定的：机群树与任务列表的一行放得下大约这么多中文字，再长就要么截断
// 要么撑破布局。它不是「够写清楚一件事」的长度——够写清楚的是 objective，那在正文位。
const maxActionTitleRunes = 48

// actionDisplayTitle 把任意一段文字收敛成一个能放进标题位的名字。
//
// 三步：取首行（正文的第一行通常就是那句话，后面是展开）、剥掉不该出现在标题里的装饰、
// 按显示上限截断。空输入返回空串，由调用方决定兜底名——这里不替它编一个。
func actionDisplayTitle(text string) string {
	title := strings.TrimSpace(text)
	if title == "" {
		return ""
	}
	if line, _, found := strings.Cut(title, "\n"); found {
		title = strings.TrimSpace(line)
	}
	title = strings.TrimSpace(strings.Map(func(r rune) rune {
		// 控制字符进标题会把终端和网页两边的布局都搞坏，且它们从不携带语义。
		if r != '\t' && unicode.IsControl(r) {
			return -1
		}
		if r == '\t' {
			return ' '
		}
		return r
	}, title))
	// Markdown 强调标记在标题位只是噪声：这里不渲染它们，留着就是几个多余的星号。
	title = strings.TrimSpace(strings.Trim(title, "#*`_ "))
	if title == "" {
		return ""
	}
	if utf8.RuneCountInString(title) <= maxActionTitleRunes {
		return title
	}
	return strings.TrimSpace(string([]rune(title)[:maxActionTitleRunes])) + "…"
}

// maxActionBriefRunes 是「给人读的那一段」的上限。
//
// 200 字是一屏能一口气读完、又足够说清「要做什么、做完什么样」的长度。它不是第二个正文位：
// 结构化载荷、验收判据、限额仍归 objective，越全越好。
const maxActionBriefRunes = 200

// actionDisplayBrief 把委托方给的那段人话收敛成可落库的形态。
//
// 🔴 它与标题位共用同一条纪律的两半，但**超限的处理相反**：
//   - 标题超 200 字直接拒（那说明调用方把正文塞进了标题位，默默截断会让它以为写的都在）；
//   - brief 超限只截不拒——「话说多了」不该让整条委托失败。人话本来就没有硬边界，
//     渲染层还有一道折叠兜底，为一个可读性字段把活整条判死是不成比例的。
//
// 换行保留（它是一段话，不是一行标题），其余控制字符剥掉：那些从不携带语义，
// 却会把网页与终端两边的布局都搞坏。
func actionDisplayBrief(text string) string {
	brief := strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t' || r == '\r':
			return ' '
		case unicode.IsControl(r):
			return -1
		default:
			return r
		}
	}, text))
	if brief == "" {
		return ""
	}
	if utf8.RuneCountInString(brief) <= maxActionBriefRunes {
		return brief
	}
	return strings.TrimSpace(string([]rune(brief)[:maxActionBriefRunes])) + "…"
}
