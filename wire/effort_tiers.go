package wire

// EffortTier 是一个思考深度档位。ID 是规范名，Aliases 是各家 CLI 自己报出的同义名。
//
// 这里是深度档位次序的**唯一来源**：网页 `web/src/wire/effortTiers.ts` 与之逐项对齐
// （TestEffortTiersMatchWeb 比对），`modelLabel.ts` 不再自己写一份 TIERS。各家报出的名字不在表里就按「认不出」处理，
// 排在已知档位之后，不猜它的高低——这正是 DeepSeek 的 `off` 掉到滑块最右端的成因。
type EffortTier struct {
	ID      string
	Aliases []string
}

// EffortTiers 从最低到最高。`off` 与 `none` 同为最低一档（DeepSeek 报 off，Claude / Codex 报 none）。
var EffortTiers = []EffortTier{
	{ID: "none", Aliases: []string{"off"}},
	{ID: "minimal"},
	{ID: "low"},
	{ID: "medium"},
	{ID: "high"},
	{ID: "xhigh"},
	{ID: "max"},
}
