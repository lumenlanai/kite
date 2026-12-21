// 模型标识契约的网页侧类型，与 Go 的 wire/model_key.go 逐字段对应（relay 发往网页前已去掉内部字段 native）。

/** 模型分组：稳定键 + 中英显示名，可选一句说明。由智能体或它的接入层给出，界面不认识任何具体智能体。对应 Go wire.ModelGroup。 */
export interface ModelGroup {
  key: string
  label: { zh: string; en: string }
  note?: { zh: string; en: string }
}
/**
 * 模型目录项（规范写法）：key = 厂商 + "/" + 模型，只用于判等与回填；provider、model 始终是显式字段，不从 key 里拆。
 * 对应 Go wire.ModelOption（Native 是内部字段，relay 发往网页前已去掉，这里没有）。
 * 同组按上报顺序，组间按首次出现顺序；没有 group 的项进不带标题的默认组。
 */
export interface ModelCatalogOption {
  key: string
  provider?: string
  model: string
  label?: string
  providerLabel?: string
  group?: ModelGroup
  /** 「协作模式」这类项里智能体上报的规划模型显示名。 */
  planner?: string
}
