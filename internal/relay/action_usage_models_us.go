package relay

import (
	"encoding/base64"
	"math"
	"sort"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// 按模型分桶在 Redis 实时账里的写法：每个模型一组字段 "m.<模型名 base64>.<桶>"，值是绝对量
// （delta 帧里也按绝对量 Set，见 usageReportDeltaUS：不在 Add 名单里的字段一律 Set）。
// 金额以微美元存；"ku" 为 1 表示有 CLI 自报金额。
const usageModelFieldPrefixUS = "m."

func usageModelFieldUS(model, bucket string) string {
	return usageModelFieldPrefixUS + base64.RawURLEncoding.EncodeToString([]byte(model)) + "." + bucket
}

func putUsageModelFieldsUS(fields map[string]int64, models []wire.UsageModelTotal) {
	for i, m := range models {
		if i >= wire.UsageModelsMax {
			break
		}
		fields[usageModelFieldUS(m.Model, "i")] = m.Tokens.Input
		fields[usageModelFieldUS(m.Model, "o")] = m.Tokens.Output
		fields[usageModelFieldUS(m.Model, "r")] = m.Tokens.CacheRead
		fields[usageModelFieldUS(m.Model, "w")] = m.Tokens.CacheWrite
		fields[usageModelFieldUS(m.Model, "x")] = m.Reasoning
		fields[usageModelFieldUS(m.Model, "c")] = m.Calls
		fields[usageModelFieldUS(m.Model, "t")] = m.Turns
		fields[usageModelFieldUS(m.Model, "ku")] = 0
		fields[usageModelFieldUS(m.Model, "u")] = 0
		if m.CLIUSD != nil {
			fields[usageModelFieldUS(m.Model, "ku")] = 1
			fields[usageModelFieldUS(m.Model, "u")] = int64(math.Round(*m.CLIUSD * 1e6))
		}
	}
}

func usageModelsFromFieldsUS(fields map[string]int64) []wire.UsageModelTotal {
	byModel := map[string]*wire.UsageModelTotal{}
	known := map[string]bool{}
	for name, value := range fields {
		if !strings.HasPrefix(name, usageModelFieldPrefixUS) {
			continue
		}
		rest := strings.TrimPrefix(name, usageModelFieldPrefixUS)
		dot := strings.LastIndexByte(rest, '.')
		if dot < 0 {
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(rest[:dot])
		if err != nil || len(raw) > 80 {
			continue
		}
		// 已存的 DSH 历史桶仍是数组写法：读出准备计价时换成 `供应方/模型`，让价目匹配直接命中；
		// 新旧写法并存时换算成同一个名字，下面各桶逐字段相加（计价分档后缀不同的名字不同，不会并到一起）。
		model := wire.LegacyPairToSlash(string(raw))
		m := byModel[model]
		if m == nil {
			m = &wire.UsageModelTotal{Model: model}
			byModel[model] = m
		}
		switch rest[dot+1:] {
		case "i":
			m.Tokens.Input += value
		case "o":
			m.Tokens.Output += value
		case "r":
			m.Tokens.CacheRead += value
		case "w":
			m.Tokens.CacheWrite += value
		case "x":
			m.Reasoning += value
		case "c":
			m.Calls += value
		case "t":
			m.Turns += value
		case "u":
			v := float64(value) / 1e6
			if m.CLIUSD != nil {
				v += *m.CLIUSD
			}
			m.CLIUSD = &v
		case "ku":
			known[model] = known[model] || value == 1
		}
	}
	if len(byModel) == 0 {
		return nil
	}
	out := make([]wire.UsageModelTotal, 0, len(byModel))
	for model, m := range byModel {
		if !known[model] {
			m.CLIUSD = nil
		}
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out, true
}

// validUsageModelBucketUS：一个模型桶的各项计数与 CLI 金额都不为负、金额是有限数。
func validUsageModelBucketUS(m wire.UsageModelTotal) bool {
	return m.Tokens.Input >= 0 && m.Tokens.Output >= 0 && m.Tokens.CacheRead >= 0 && m.Tokens.CacheWrite >= 0 &&
		m.Reasoning >= 0 && m.Calls >= 0 && m.Turns >= 0 &&
		(m.CLIUSD == nil || !math.IsNaN(*m.CLIUSD) && !math.IsInf(*m.CLIUSD, 0) && *m.CLIUSD >= 0 && *m.CLIUSD <= 1e9)
}

// validUsageModelsUS：模型数有上限、名字有界、各桶非负。
func validUsageModelsUS(models []wire.UsageModelTotal) bool {
	if len(models) > wire.UsageModelsMax {
		return false
	}
	for _, m := range models {
		if len(m.Model) > 80 || !validUsageModelBucketUS(m) {
			return false
		}
	}
	return true
}

// mergeLegacyUsageModelsUS 把一组用量桶的模型名换成「供应方/模型」，换算后同名的桶逐字段相加。
// 计价分档后缀（@offpeak / @long）是名字的一部分，后缀不同的桶不会并到一起；不是数组写法的名字原样不动。
// 先逐个检查原始桶（负数不能被同名的正数抵消），查完才换算、合并；有一个桶不合法就整组不要，ok 为 false。
func mergeLegacyUsageModelsUS(models []wire.UsageModelTotal) ([]wire.UsageModelTotal, bool) {
	for _, m := range models {
		if !validUsageModelBucketUS(m) {
			return nil, false
		}
	}
	if len(models) == 0 {
		return models, true
	}
	out := make([]wire.UsageModelTotal, 0, len(models))
	at := make(map[string]int, len(models))
	for _, m := range models {
		m.Model = wire.LegacyPairToSlash(m.Model)
		i, ok := at[m.Model]
		if !ok {
			at[m.Model] = len(out)
			out = append(out, m)
			continue
		}
		sum := &out[i]
		sum.Tokens.Input += m.Tokens.Input
		sum.Tokens.Output += m.Tokens.Output
		sum.Tokens.CacheRead += m.Tokens.CacheRead
		sum.Tokens.CacheWrite += m.Tokens.CacheWrite
		sum.Reasoning += m.Reasoning
		sum.Calls += m.Calls
		sum.Turns += m.Turns
		if m.CLIUSD != nil {
			usd := *m.CLIUSD
			if sum.CLIUSD != nil {
				usd += *sum.CLIUSD
			}
			sum.CLIUSD = &usd
		}
	}
	return out, true
}
