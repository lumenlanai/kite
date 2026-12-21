package daemon

import "github.com/lumenlanai/kite/wire"

// codexModelRef：Codex 的模型 slug 原样是 model 部分（允许 foo/bar），厂商固定 openai。
func codexModelRef(native string) (wire.ModelRef, bool) {
	return wire.ModelRef{Provider: "openai", Model: native}, true
}
