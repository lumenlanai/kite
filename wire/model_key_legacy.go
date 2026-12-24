package wire

import (
	"bytes"
	"encoding/json"
	"strings"
)

// 旧写法换算：整个仓库只有这一个文件允许把旧模型串当 JSON 数组读；别处不准拆 `[`、`@`、`/`。
// compat: T-32 (scripts/guards/transitions.md)，0.54.0 删除，未到条件则续期。

// LegacyModelRef 把旧写法（0.50 及以前写入的存量，或没有声明 model.key.v1 的旧 daemon 上报）换成规范引用。
//
//	① 先在目录里按 native == raw 精确匹配（目录里的键也认：已经是新写法的值原样通过）；
//	② 没命中再按家规则：claude 归 anthropic，codex 归 openai，DSH 拆 `["供应方","模型"]` 数组；
//	③ OpenCode、Kimi 与不报分组的混合清单只认目录，没有目录就不换算；
//	④ 仍然没有结果返回 false，调用方按「不在清单里」处理。
//
// 带 `@offpeak` / `@long` 计价分档的旧用量桶，调用方先用 usageagg.BucketParts 切下分档再传入。
// 换算后的键超过 ModelKeyMaxLen 字节时返回 false，不截断。
func LegacyModelRef(vendor, raw string, catalog []ModelOption) (ModelRef, bool) {
	if raw == "" {
		return ModelRef{}, false
	}
	for _, o := range catalog {
		if o.Native == raw || o.Key == raw {
			ref := o.Ref()
			if o.Model == "" {
				ref = ModelRef{Model: o.Key}
			}
			return ref, ref.Valid()
		}
	}
	var ref ModelRef
	switch VendorOf(vendor) {
	case "claude-code":
		ref = fixedProviderRef("anthropic", raw)
	case "codex":
		ref = fixedProviderRef("openai", raw)
	case "deepseek-harness":
		pair, ok := legacyDSHPair(raw)
		if !ok {
			return ModelRef{}, false
		}
		ref = pair
	case "antigravity":
		ref = antigravityModelRef(raw)
	default:
		return ModelRef{}, false
	}
	return ref, ref.Valid()
}

// fixedProviderRef 给固定厂商的家（claude、codex）建引用：旧写法的原生值不含斜杠；带斜杠的已经是新写法的键，
// 原样认下，不叠第二层（本家前缀拆成供应方与模型，别家前缀整串当键，由目录或随帧字段补供应方）。
func fixedProviderRef(provider, raw string) ModelRef {
	if rest, ok := strings.CutPrefix(raw, provider+"/"); ok && rest != "" {
		return ModelRef{Provider: provider, Model: rest}
	}
	if strings.Contains(raw, "/") {
		return ModelRef{Model: raw}
	}
	return ModelRef{Provider: provider, Model: raw}
}

// ModelProviderPrefix 是接入层规则表里「取值前缀 -> 厂商」的一行（纯数据）。
type ModelProviderPrefix struct{ Prefix, Provider string }

// AntigravityProviderPrefixes 是 agy 混合清单的族表：只用来给 agy 这一份清单分厂商，查不到的厂商为空。
// daemon 的接入层规则表与旧写法换算共用这一份数据。
var AntigravityProviderPrefixes = []ModelProviderPrefix{
	{Prefix: "claude-", Provider: "anthropic"},
	{Prefix: "gemini-", Provider: "google"},
}

// antigravityModelRef 给 agy 的旧写法建引用：裸值按族表补厂商；查不到厂商的、已经带斜杠的（新写法的键）原样当键，不叠第二层。
func antigravityModelRef(raw string) ModelRef {
	if strings.Contains(raw, "/") {
		return ModelRef{Model: raw}
	}
	for _, rule := range AntigravityProviderPrefixes {
		if strings.HasPrefix(raw, rule.Prefix) {
			return ModelRef{Provider: rule.Provider, Model: raw}
		}
	}
	return ModelRef{Model: raw}
}

// antigravityNativeOfKey 是 antigravityModelRef 的逆：键是「族表厂商/带该族前缀的取值」时去掉厂商前缀。
func antigravityNativeOfKey(key string) (string, bool) {
	for _, rule := range AntigravityProviderPrefixes {
		if rest, ok := strings.CutPrefix(key, rule.Provider+"/"); ok && strings.HasPrefix(rest, rule.Prefix) {
			return rest, true
		}
	}
	return key, false
}

// legacyDSHPair 读 DSH 旧写法 `["供应方","模型"]`。
func legacyDSHPair(raw string) (ModelRef, bool) {
	if len(raw) < 2 || raw[0] != '[' {
		return ModelRef{}, false
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	var pair []string
	if err := dec.Decode(&pair); err != nil || len(pair) != 2 || pair[0] == "" || pair[1] == "" || dec.InputOffset() != int64(len(raw)) {
		return ModelRef{}, false
	}
	return ModelRef{Provider: pair[0], Model: pair[1]}, true
}

// LegacyNativeStatus 是 LegacyNativeOfKey 的结局。
type LegacyNativeStatus int

const (
	LegacyNativeSame          LegacyNativeStatus = iota // 键本来就是原生值（或这一家没有换算规则），无需换
	LegacyNativeConverted                               // 换回了旧写法
	LegacyNativeUnconvertible                           // 这个值在这一家的旧写法里没有对应
)

// LegacyNativeOfKey 是 LegacyModelRef 的逆：按家规则把规范键换回 0.50 及以前的旧写法，供降级子命令使用。
// vendor 为空（计划节点之类行里没有智能体）时，带斜杠的值换不了（不盲剥前缀），由调用方列入清单。
func LegacyNativeOfKey(vendor, key string) (string, LegacyNativeStatus) {
	strip := func(provider string) (string, LegacyNativeStatus) {
		if native := ModelPartOf(key, provider); native != key {
			return native, LegacyNativeConverted
		}
		return key, LegacyNativeSame
	}
	switch VendorOf(vendor) {
	case "claude-code":
		return strip("anthropic")
	case "codex":
		return strip("openai")
	case "deepseek-harness":
		if _, ok := legacyDSHPair(key); ok {
			return key, LegacyNativeSame // 数组写法本来就是原值
		}
		return key, LegacyNativeUnconvertible
	case "antigravity":
		if native, ok := antigravityNativeOfKey(key); ok {
			return native, LegacyNativeConverted
		}
		return key, LegacyNativeSame
	case "":
		// 行里没有智能体（计划节点之类）：不知道是哪一家的规则，带斜杠的值不盲剥前缀，交给目录；没有斜杠的本来就是原生值。
		if strings.Contains(key, "/") {
			return key, LegacyNativeUnconvertible
		}
		return key, LegacyNativeSame
	}
	return key, LegacyNativeSame
}
