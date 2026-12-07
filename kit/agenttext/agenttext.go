// Package agenttext 集中维护智能体读取的文本。
//
// 语言跟账号走：一个对话在开始时记下当时的账号语言，之后送进那个对话的文字就按那个语言出；
// 一次性无人值守调用在发出时取账号当前值。中文是兜底：值不是 "en" 的一律按中文读，
// 所以改动前的老会话、老数据、测试夹具都还是原来的中文，一个字都不变。
//
// 这个包只放目录与取值，不放条件分支：哪一句该出由调用方按代码挑键，目录里不写 if。
package agenttext

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Locale 是目标语言。零值按中文读（兜底，见 Normalize）。
type Locale string

const (
	ZH Locale = "zh"
	EN Locale = "en"
)

//go:embed catalog/zh.json
var zhBody []byte

//go:embed catalog/en.json
var enBody []byte

// Catalog holds the Chinese and English strings owned by one component.
type Catalog map[Locale]map[string]string

var catalogs = NewCatalog(zhBody, enBody)

func NewCatalog(zh, en []byte) Catalog {
	catalog := Catalog{}
	for loc, body := range map[Locale][]byte{ZH: zh, EN: en} {
		m := map[string]string{}
		// 目录是随二进制编译进去的常量：解析失败说明仓库坏了，直接 panic 比运行时静默出键名好。
		if err := json.Unmarshal(body, &m); err != nil {
			panic(fmt.Sprintf("agenttext: 解析 catalog/%s.json 失败: %v", loc, err))
		}
		catalog[loc] = m
	}
	return catalog
}

// Normalize 把外部存下来的语言收成目录认得的值：只有 "en" 归英文，其余（含空串、未知值）一律中文。
// 大小写与首尾空白不影响判断（账号里存的就是 "zh" / "en"，这里只防手写偏差）。
func Normalize(s string) Locale {
	if strings.EqualFold(strings.TrimSpace(s), string(EN)) {
		return EN
	}
	return ZH
}

// P 是一条文案的占位符取值。模板里写 {name}，这里给 name 的值。
type P map[string]any

// T 取一条文案并填占位符。缺键回落中文；中文也缺就回键名——让缺口在界面上看得见，而不是静默变空。
// 占位符在 P 里缺失时原样保留 {name}，由自检（DI-9）在测试里拦住，而不是悄悄吞掉。
func T(loc Locale, key string, p P) string {
	return catalogs.Text(loc, key, p)
}

// Text uses the same language fallback and placeholder substitution for every catalog.
func (c Catalog) Text(loc Locale, key string, p P) string {
	text, ok := c[Normalize(string(loc))][key]
	if !ok {
		text, ok = c[ZH][key]
		if !ok {
			return key
		}
	}
	if len(p) == 0 {
		return text
	}
	for name, value := range p {
		text = strings.ReplaceAll(text, "{"+name+"}", fmt.Sprint(value))
	}
	return text
}

// KeysWithPrefix lists the Chinese catalog keys that start with prefix, sorted.
// It returns a fresh slice; the catalog itself stays private.
func KeysWithPrefix(prefix string) []string {
	var keys []string
	for key := range catalogs[ZH] {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}
