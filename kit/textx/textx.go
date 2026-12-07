package textx

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/redact"
)

func TruncRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max]) + "…"
}

// TruncForAudit 审计摘要截断（审计是给人看的概要；命令原文在权限请求里全量留存）。
func TruncForAudit(s string) string {
	const max = 200
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// Bounded 报告 s 是否长度 ≤ max 且不含裸控制符（0x00-0x1f，除 \t）。
// 控制符注入（CR/LF 注审计 / 日志、NUL 截断）是沙箱外输入的典型攻击面，统一在此挡掉。
func Bounded(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for _, r := range s {
		if r < 0x20 && r != '\t' {
			return false
		}
	}
	return true
}

// SanitizeForNotify 把 daemon 透出的 agent 文本（完成摘要 / 等待内容）收成可进通知中心与锁屏
// 推送的单行文案：压缩空白、去控制字符、redact 已知密钥形态（与归档链路同规则集）、按 rune 截断。
// daemon 入口侧已截断过一次，这里是出机前的第二道（与 archive 双层脱敏同模型）。
func SanitizeForNotify(raw string, maxRunes int) string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.Join(fields, " "))
	clean = redact.String(clean)
	runes := []rune(clean)
	if maxRunes > 0 && len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return clean
}
