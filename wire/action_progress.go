package wire

// 行动进展推送。
//
// 🔴 此前行动中心只有两条得知进展的路：等满 30 秒的整页刷新，或者人自己去点刷新。
// 于是一个节点五秒钟就跑完了，界面上还要再躺半分钟——用户看到的是「卡住了」，
// 实际是没人告诉它。
//
// 这一帧只说「这个行动动了，去把它拉一遍」，**不带业务正文**：正文以 relay 的读接口为准，
// 推送只负责把「该看了」这件事送到。这样推送丢了也只是慢一点（低频兜底刷新仍在），
// 不会出现界面据一条过期推送渲染出错误状态。
const TypeActionProgress Type = "action.progress"

// ActionProgress 是 action.progress 帧载荷。
type ActionProgress struct {
	ProjectID string `json:"projectId"`
	// Revision 是推送发出时行动的修订号。前端可用它跳过已经比推送更新的刷新。
	Revision uint64 `json:"revision,omitempty"`
	// State 是行动当前状态，供列表页就地更新一行而不必整页重拉。
	State string `json:"state,omitempty"`
	// Done / Total 是计划完成度；没有计划的行动两者都是 0。
	Done  int `json:"done,omitempty"`
	Total int `json:"total,omitempty"`
}

// TypeActionAttention 是「有几场行动在等你拍板」的权威值（relay → web）。
//
// 🔴 红点此前只在「有人在等你」到来时乐观 +1、随后回源；答复发生在**别的客户端**时，
// 这边一个字都收不到，红点就一直亮着、点开又什么都没有（2026-09-05 生产实拍）。
// 现在提问、答复、作废三处都由服务端把权威值推给这个账号的每一个网页。
const TypeActionAttention Type = "action.attention"

// ActionAttention 与 GET /action/attention 的应答同形：数字与行动列表都是服务端算好的。
type ActionAttention struct {
	Waiting    int      `json:"waiting"`
	ProjectIDs []string `json:"projectIds"`
}
