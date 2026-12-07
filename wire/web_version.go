package wire

// TypeWebVersion —— relay → web：当前线上网页版本与最低兼容网页版本。
//
// 每条网页连接建立（含 relay 重建后的重连）时下发一次。网页拿自己的构建版本去比：
// 低于 MinCompatible → 必须刷新；低于 Current 但不低于 MinCompatible → 可更新；否则什么都不提示。
// 两个值都由发布流程写进 relay 配置（KITE_RELAY_WEB_VERSION / KITE_RELAY_WEB_MIN_VERSION），代码里不硬编码；
// 两者都没配时 relay 不发这一帧（网页视同「没有新版本信息」）。
const TypeWebVersion Type = "web.version"

// WebVersion 是 web.version 帧载荷。版本含主、次、修订字段，省略候选版后缀。
type WebVersion struct {
	// Current 是当前线上网页版本。
	Current string `json:"current"`
	// MinCompatible 是仍能与本 relay 正常配合的最低网页版本；缺省 = 没有「必须刷新」的下限。
	MinCompatible string `json:"minCompatible,omitempty"`
}
