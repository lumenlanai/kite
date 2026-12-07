package relay

import (
	"unicode"

	"github.com/lumenlanai/kite/ext"
)

// text_guards.go —— 与任何生态产品无关的字符串守卫。
//
// 这些 helper 曾经寄居在文档应用专用契约面里（早期版本）。专用面退役时它们本身没有问题，
// 有问题的是它们的住所：通用校验借住在产品专用文件里，删产品就得连带删通用能力。搬到这里之后，
// 校验归校验、产品归产品，下一次退役某条接入面不会再牵动 profile / 派发策略 / 行动运行时。

// containsControlExceptWhitespace 报告文本里是否含有换行 / 回车 / 制表符**以外**的控制字符。
// 用户可见的多行文本允许换行，但不该夹带终端转义或 NUL 这类不可见控制字节。
func containsControlExceptWhitespace(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return true
		}
	}
	return false
}

func orDefault(s, def string) string { return ext.OrDefault(s, def) }
