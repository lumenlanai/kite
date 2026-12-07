package relay

import (
	"regexp"
	"strconv"
	"unicode/utf8"
)

// 鼠标上报的判定，与网页 apps/kite-web/src/util/termReports.ts 同一套规则。
// 两边共用 internal/wire/testdata/term_report_samples.json 这一份样例表做表驱动测试。
//
//	SGR   ESC [ < b;x;y M|m
//	X10   ESC [ M 加三个字符（按键、列、行各 +32，故都不小于 0x20）
//	urxvt ESC [ b;x;y M
const mouseOne = `\x1b\[<\d+;\d+;\d+[Mm]|\x1b\[M[\x{20}-\x{ffff}]{3}|\x1b\[\d+;\d+;\d+M`

var (
	mouseReportRe = regexp.MustCompile(`^(?:` + mouseOne + `)+$`)
	mouseTailRe   = regexp.MustCompile(`(?:` + mouseOne + `)$`)
	mousePartsRe  = regexp.MustCompile(`\x1b\[<(\d+);\d+;\d+([Mm])|\x1b\[M([\x{20}-\x{ffff}])[\x{20}-\x{ffff}]{2}|\x1b\[(\d+);\d+;\d+M`)
)

type mouseKind int

const (
	mouseNone mouseKind = iota
	mouseMove
	mousePress
	mouseRelease
	mouseWheel
)

// mouseScanMax 是判定一段输入是否「整段都是鼠标上报」时愿意看的最大长度。键盘与粘贴远小于或远大于它，
// 超出就当作普通输入原样处理，不为它们跑正则。
const mouseScanMax = 1024

// mouseTailWindow 是在槽内已有字节末尾找最后一条上报时回看的字节数（一条上报远小于它）。
const mouseTailWindow = 64

func mouseKindOf(code int, sgrRelease bool) mouseKind {
	switch {
	case code&64 != 0:
		return mouseWheel
	case code&32 != 0:
		return mouseMove
	case sgrRelease || code&3 == 3:
		return mouseRelease
	default:
		return mousePress
	}
}

// classifyMouseReport 在 data 整段都是鼠标上报时给出它的种类：全是移动才算 mouseMove（可以合并），
// 混着按下 / 松开 / 滚轮的按「最不能丢」的那一种归类。不是鼠标上报返回 mouseNone。
func classifyMouseReport(data string) mouseKind {
	if len(data) == 0 || len(data) > mouseScanMax || !mouseReportRe.MatchString(data) {
		return mouseNone
	}
	var press, release, wheel bool
	for _, m := range mousePartsRe.FindAllStringSubmatch(data, -1) {
		var k mouseKind
		switch {
		case m[1] != "":
			code, _ := strconv.Atoi(m[1])
			k = mouseKindOf(code, m[2] == "m")
		case m[3] != "":
			r, _ := utf8.DecodeRuneInString(m[3])
			k = mouseKindOf(int(r)-32, false)
		default:
			code, _ := strconv.Atoi(m[4])
			k = mouseKindOf(code-32, false)
		}
		switch k {
		case mousePress:
			press = true
		case mouseRelease:
			release = true
		case mouseWheel:
			wheel = true
		}
	}
	switch {
	case press:
		return mousePress
	case release:
		return mouseRelease
	case wheel:
		return mouseWheel
	}
	return mouseMove
}

// trailingMouseReport 返回 b 末尾那一条完整的鼠标上报的起点；末尾不是上报返回 -1。
func trailingMouseReport(b []byte) int {
	start := 0
	if len(b) > mouseTailWindow {
		start = len(b) - mouseTailWindow
		for start < len(b) && !utf8.RuneStart(b[start]) {
			start++
		}
	}
	loc := mouseTailRe.FindIndex(b[start:])
	if loc == nil {
		return -1
	}
	return start + loc[0]
}
