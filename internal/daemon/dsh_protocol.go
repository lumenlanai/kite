package daemon

// DSH（deepseek-harness-acp）配置选项的协议名：全仓唯一来源，别处不得再写这些裸字符串。
//
// 真机核实（dsh-acp 0.2.1-rc.2-r2，2026-11-04）：session/new 与 session/set_config_option 回的
// configOptions 形如
//
//	{"id":"model","category":"model",...}
//	{"id":"reasoning_effort","category":"thought_level",...}
//
// 选项的「是什么」看 ACP 标准的 category，「怎么回传」用它自己回的 id。曾把 category 的值
// thought_level 当成 id 去匹配，模型目录整批被判「没有思考深度」，DeepSeek 一直查不到模型。
const (
	// ACP 标准 category。
	dshCategoryModel  = "model"
	dshCategoryEffort = "thought_level"

	// 云鸢内部统一名：会话配置、切换、就绪目录只认这两个。
	dshOptModel  = "model"
	dshOptEffort = "reasoning_effort"
)

// dshInternalOptionID 把一条原生选项归到云鸢内部名；不认识的返回空串。
// 优先看 category；旧版不带 category 时按已知 id 认（两种 id 写法都核实过出现在 DSH 里）。
func dshInternalOptionID(o dshConfigOption) string {
	switch o.Category {
	case dshCategoryModel:
		return dshOptModel
	case dshCategoryEffort:
		return dshOptEffort
	}
	switch o.ID {
	case dshOptModel:
		return dshOptModel
	case dshOptEffort, dshCategoryEffort:
		return dshOptEffort
	}
	return ""
}

// normalizeDSHOptions 把原生选项换成内部名，原生 id 留在 WireID 里供回传。认不出的原样保留。
func normalizeDSHOptions(options []dshConfigOption) []dshConfigOption {
	result := append([]dshConfigOption(nil), options...)
	for i := range result {
		if result[i].WireID == "" {
			result[i].WireID = result[i].ID
		}
		if id := dshInternalOptionID(result[i]); id != "" {
			result[i].ID = id
		}
	}
	return result
}

// dshWireOptionKnown：只允许回传 DSH 自己报过的、已核实的选项 id。
func dshWireOptionKnown(id string) bool {
	return id == dshOptModel || id == dshOptEffort || id == dshCategoryEffort
}
