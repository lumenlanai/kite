package wire

import (
	"bytes"
	"encoding/json"
	"strings"
)

// 旧写法换算：整个仓库只有这一个文件允许把旧模型串当 JSON 数组读；别处不准拆 `[`、`@`、`/`。
// 0.53.0 删除（退役条件见兼容退役表）。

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
	default:
		return ModelRef{}, false
	}
	return ref, ref.Valid()
}

// fixedProviderRef 给固定厂商的家（claude、codex）建引用：已经带「厂商/」前缀的是新写法的键，原样认下，不叠第二层。
func fixedProviderRef(provider, raw string) ModelRef {
	if rest, ok := strings.CutPrefix(raw, provider+"/"); ok && rest != "" {
		return ModelRef{Provider: provider, Model: rest}
	}
	return ModelRef{Provider: provider, Model: raw}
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
