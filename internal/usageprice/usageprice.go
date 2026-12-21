// Package usageprice 按官方价目估算用量金额。
//
// 价目表 prices.json 每一行都照官方价目页核实，写明来源与核实日期；核实不了的模型不列，读取时标「无价目」，
// 不当 0。价目只在读取时算、不落库：改了价目表，旧记录按新表重算，输出带价目版本。
// 估算不是账单：订阅制的家（Claude、codex、agy）实付是月费，这里给的是等价 API 价。
package usageprice

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"sort"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

//go:embed prices.json
var pricesJSON []byte

// Row 是一个模型的单价（美元 / 百万 token）。CacheWrite 为空表示这家没有缓存写价：这一桶有量时整个模型按无价目处理。
type Row struct {
	Vendor     string   `json:"vendor"`
	Model      string   `json:"model"`
	Input      float64  `json:"input"`
	CacheRead  float64  `json:"cacheRead"`
	CacheWrite *float64 `json:"cacheWrite,omitempty"`
	Output     float64  `json:"output"`
	Source     string   `json:"source"`
	CheckedAt  string   `json:"checkedAt"`
	Note       string   `json:"note,omitempty"`
}

// Table 是一版价目表。
type Table struct {
	Version  string `json:"version"`
	Currency string `json:"currency"`
	Rows     []Row  `json:"rows"`
	byModel  map[string]Row
}

var current = mustLoad(pricesJSON)

func mustLoad(raw []byte) *Table {
	t, err := Load(raw)
	if err != nil {
		panic("usageprice: " + err.Error())
	}
	return t
}

// Load 解析一版价目表。
func Load(raw []byte) (*Table, error) {
	var t Table
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, err
	}
	t.byModel = make(map[string]Row, len(t.Rows))
	for _, r := range t.Rows {
		t.byModel[r.Model] = r
	}
	return &t, nil
}

// Current 是随版本发布的价目表。
func Current() *Table { return current }

var dateSuffix = regexp.MustCompile(`-\d{8}$`)

// Normalize 把各家上报的模型名规整成价目表的键：去掉「供应方/」前缀与「[…]」后缀、转小写；
// 「@long」「@offpeak」这类计价分档后缀保留。DeepSeek 成员上报的是 `["供应方","模型"]` 数组写法，取最后一个元素当模型名。
func Normalize(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	tier := ""
	if at := strings.IndexByte(m, '@'); at >= 0 {
		m, tier = m[:at], m[at:]
	}
	if last, ok := lastArrayElement(m); ok {
		m = last
	}
	if i := strings.IndexByte(m, '['); i >= 0 {
		m = m[:i]
	}
	if i := strings.LastIndexByte(m, '/'); i >= 0 {
		m = m[i+1:]
	}
	return strings.TrimSpace(m) + tier
}

// lastArrayElement 识别 `["a","b"]` 这种数组写法并取最后一个非空元素；不是数组写法（如 `claude-opus[1m]`）返回 false。
func lastArrayElement(m string) (string, bool) {
	if !strings.HasPrefix(m, "[") || !strings.HasSuffix(m, "]") {
		return "", false
	}
	parts := strings.Split(m[1:len(m)-1], ",")
	for i := len(parts) - 1; i >= 0; i-- {
		if name := strings.Trim(strings.TrimSpace(parts[i]), `"' `); name != "" {
			return name, true
		}
	}
	return "", false
}

// Lookup 找一个模型的单价；带日期后缀的模型名（如 -20261101）退回不带日期的那一行。
func (t *Table) Lookup(model string) (Row, bool) {
	key := Normalize(model)
	if key == "" {
		return Row{}, false
	}
	if r, ok := t.byModel[key]; ok {
		return r, true
	}
	base, tier := key, ""
	if at := strings.IndexByte(key, '@'); at >= 0 {
		base, tier = key[:at], key[at:]
	}
	if trimmed := dateSuffix.ReplaceAllString(base, ""); trimmed != base {
		r, ok := t.byModel[trimmed+tier]
		return r, ok
	}
	return Row{}, false
}

// UnknownModel 是没有模型名的用量在无价目清单里的写法。
const UnknownModel = "unknown"

// Estimate 是一组用量的价目估算。USD 只合计有价目的模型；Unpriced 列出没有价目、或有量的桶没有单价的模型名
// （它们的金额不知道，不当 0）。Priced 为假表示一个有价目的模型都没有。
type Estimate struct {
	USD      float64  `json:"usd"`
	Priced   bool     `json:"priced"`
	Unpriced []string `json:"unpriced,omitempty"`
	Version  string   `json:"priceVersion"`
}

// Cost 估算一个模型名下的金额。
func (t *Table) Cost(m wire.UsageModelTotal) (float64, bool) {
	r, ok := t.Lookup(m.Model)
	if !ok {
		return 0, false
	}
	if m.Tokens.CacheWrite > 0 && r.CacheWrite == nil {
		return 0, false
	}
	usd := float64(m.Tokens.Input)*r.Input + float64(m.Tokens.CacheRead)*r.CacheRead + float64(m.Tokens.Output)*r.Output
	if r.CacheWrite != nil {
		usd += float64(m.Tokens.CacheWrite) * *r.CacheWrite
	}
	return usd / 1e6, true
}

// EstimateModels 估算多个模型名下用量的合计。
func (t *Table) EstimateModels(models []wire.UsageModelTotal) Estimate {
	e := Estimate{Version: t.Version}
	unpriced := map[string]bool{}
	for _, m := range models {
		if m.Tokens == (wire.UsageTokens{}) {
			continue
		}
		usd, ok := t.Cost(m)
		if !ok {
			name := m.Model
			if name == "" {
				name = UnknownModel
			}
			unpriced[name] = true
			continue
		}
		e.USD += usd
		e.Priced = true
	}
	for name := range unpriced {
		e.Unpriced = append(e.Unpriced, name)
	}
	sort.Strings(e.Unpriced)
	return e
}
