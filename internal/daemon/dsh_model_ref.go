package daemon

import "github.com/lumenlanai/kite/wire"

// dshModelRef：DSH 的原生值是 `["供应方","模型"]` 的不透明选项串；拆不开的不进目录。
func dshModelRef(native string) (wire.ModelRef, bool) {
	provider, model, ok := dshModelPair(native)
	return wire.ModelRef{Provider: provider, Model: model}, ok
}
