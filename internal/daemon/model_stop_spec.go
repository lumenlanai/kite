package daemon

import (
	"strings"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

type modelStopRaw struct{ Native, Message, TurnRef, At string }
type modelStopRule struct {
	Match       func(modelStopRaw) bool
	Class, Code string
}

func nativeIs(s string) func(modelStopRaw) bool {
	return func(r modelStopRaw) bool { return r.Native == s }
}
func codexOtherPrefix(s string) func(modelStopRaw) bool {
	return func(r modelStopRaw) bool { return r.Native == "other" && strings.HasPrefix(r.Message, s) }
}

// codexModelNotAvailablePrefix 是 codex 的原话前缀（实测）：
//
//	The 'gpt-6.1-sol' model is not supported when using Codex with a ChatGPT account.
//
// 只认这条明确语义，不把别的 4xx 猜成「账号用不了这个模型」。
const codexModelNotAvailablePrefix = " model is not supported when using Codex with"

// codexModelNotAvailable 从原生那一行里取出模型名；认不出时 ok=false，交给兜底。
func codexModelNotAvailable(message string) (string, bool) {
	message = strings.TrimSpace(message)
	rest, ok := strings.CutPrefix(message, "The '")
	if !ok {
		return "", false
	}
	model, after, ok := strings.Cut(rest, "'")
	if !ok || model == "" || len([]rune(model)) > 80 || !strings.HasPrefix(after, codexModelNotAvailablePrefix) {
		return "", false
	}
	if strings.ContainsAny(model, "\r\n\t") {
		return "", false
	}
	return model, true
}

// applyModelUnavailableCode 把「这个账号用不了这个模型」换成可查文案的结束码，并带出模型名与原生那一行。
// 只在 codex 的模型错误上调用；认不出的报错原样保留（仍走兜底文案 + 详情折叠）。
func applyModelUnavailableCode(record *tuiCompletionRecord) {
	if record == nil || record.ModelStop == nil {
		return
	}
	unavailable := agentRows[record.ModelStop.Vendor].stops.unavailable
	if unavailable == nil {
		return
	}
	model, ok := unavailable(record.ModelStop.Excerpt)
	if !ok {
		return
	}
	record.Code = wire.DSRErrorModelNotAvailableForAccount
	record.Model = model
	// 原文只留这一行（截断交给网页），不拼任何文案。
	record.Detail = strings.TrimSpace(record.ModelStop.Excerpt)
}

func classifyModelStop(vendor string, raw modelStopRaw) wire.ModelStop {
	stop := wire.ModelStop{Vendor: vendor, Class: wire.ModelStopClassUnknown, Code: wire.ModelStopCodeUnknown, Native: tuiSummaryText(string(redact.Terminal([]byte(raw.Native))), 80), TurnRef: raw.TurnRef, Excerpt: tuiSummaryText(string(redact.Terminal([]byte(raw.Message))), 199), At: raw.At}
	for _, rule := range agentRows[vendor].stops.rules {
		if rule.Match(raw) {
			stop.Class, stop.Code = rule.Class, rule.Code
			break
		}
	}
	return stop
}
