package wire

// DSH 与 OpenCode 的用量来源名（SessionUsage.Source）。relay 只对声明了 CapSessionUsageModels 的连接收这些来源。
const (
	// UsageSourceDSHProjCache：token 累计总量（kind=cumulative）。daemon 读 projcache 的 totals，
	// 同一个 EventID 下单调覆盖；与模型、分段无关，relay 只聚合不计价。
	UsageSourceDSHProjCache = "dsh.projcache"
	// UsageSourceDSHSegment：分段费用的依据（kind=message），每段一个 EventID `seg:<seq>`。
	// 价格只在 relay 端算，daemon 只报原始 token 与模型。
	UsageSourceDSHSegment = "dsh.segment"
	// UsageSourceOpenCodePlugin：OpenCode 插件转出的每条 assistant 回复的用量与自报金额（kind=message）。
	UsageSourceOpenCodePlugin = "opencode.plugin"
)

// UsageSegment.Reason 的取值：这一段为什么不确定。
const (
	UsageSegmentWatermarkTimeout = "watermark_timeout" // 换模型时等已确认水位超时
	UsageSegmentVersionGate      = "version_gate"      // 版本闸失败
	UsageSegmentRegress          = "regress"           // 累计值回退（缓存回退）
)

// UsageSegment 是 DSH 一段「同模型同深度」的用量增量。段只在已确认水位处切开；
// 不确定的段（Certain=false）只计 token、不计价，也不把它的量折进下一段。
type UsageSegment struct {
	Seq           int    `json:"seq"`              // 会话内从 1 递增；段的身份
	Model         string `json:"model"`            // 段内唯一；不确定段可为空
	Effort        string `json:"effort,omitempty"` // 思考深度
	StartAt       int64  `json:"startAt"`          // 起点水位的确认时刻（毫秒）
	EndAt         int64  `json:"endAt,omitempty"`  // 0 = 仍开着
	Input         int64  `json:"input"`            // 段内增量：缓存未命中输入
	CacheRead     int64  `json:"cacheRead"`
	CacheCreation int64  `json:"cacheCreation"`
	Output        int64  `json:"output"`
	Certain       bool   `json:"certain"`
	Reason        string `json:"reason,omitempty"` // 不确定的原因，取 UsageSegment* 常量
}
