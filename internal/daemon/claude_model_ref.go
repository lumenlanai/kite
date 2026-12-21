package daemon

import "github.com/lumenlanai/kite/wire"

// claudeModelRef：Claude 的模型取值（别名 opus[1m]、具体型号、日期型号）原样是 model 部分，厂商固定 anthropic。
func claudeModelRef(native string) (wire.ModelRef, bool) {
	return wire.ModelRef{Provider: "anthropic", Model: native}, true
}
