package wire

import (
	"bytes"
	"encoding/json"
)

// LegacyPairToSlash 把旧 DSH 成员上报的 `["供应方","模型"]` 数组写法换成 `供应方/模型`，
// 其后紧跟的 `@…` 计价分档后缀原样保留；其它写法（含 `claude-opus[1m]`、`供应方/模型@long`）原样返回。
//
// 这是仓库里唯一允许把模型串当 JSON 数组读的地方：别处不准拆 `[`、`@`、`/`。
// relay 在用量入口、以及读出已存用量桶准备计价时各调用一次，让旧数组写法按价计费。
func LegacyPairToSlash(s string) string {
	if len(s) < 2 || s[0] != '[' {
		return s
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(s)))
	var pair []string
	if err := dec.Decode(&pair); err != nil || len(pair) != 2 || pair[0] == "" || pair[1] == "" {
		return s
	}
	rest := s[dec.InputOffset():]
	if rest != "" && rest[0] != '@' {
		return s
	}
	return pair[0] + "/" + pair[1] + rest
}
