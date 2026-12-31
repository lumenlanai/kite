package sessiontools

// 发布推进相关的 MCP 工具。
//
// 智能体可以：查各产品的发布状态与门槛、触发演练、报价、请用户确认、暂停、请用户确认退回。
// **确认发布、继续、退回、取消不在工具面上**——这四件只有用户本人在云鸢网页或手机 App 里才能做；
// 服务端引擎与 REST 另有两层拒绝，这里是第三层：工具根本不存在，没有任何 scope 能调到。
//
// 生态 MCP 工具统一命名 kite_<工具>。
const (
	ReleaseList            = "kite_list_releases"
	ReleaseGates           = "kite_get_release_gates"
	ReleaseRehearse        = "kite_rehearse_release"
	ReleaseQuote           = "kite_quote_release"
	ReleaseRequest         = "kite_request_release"
	ReleaseStatus          = "kite_get_release_status"
	ReleasePause           = "kite_pause_release"
	ReleaseRollbackRequest = "kite_request_release_rollback"
)

// 会话内转发沿用正名，避免把已到期的旧发布方法名送到 relay。
const (
	MethodReleaseList            = ReleaseList
	MethodReleaseGates           = ReleaseGates
	MethodReleaseRehearse        = ReleaseRehearse
	MethodReleaseQuote           = ReleaseQuote
	MethodReleaseRequest         = ReleaseRequest
	MethodReleaseStatus          = ReleaseStatus
	MethodReleasePause           = ReleasePause
	MethodReleaseRollbackRequest = ReleaseRollbackRequest
)

var releaseToolMethods = map[string]string{
	ReleaseList: MethodReleaseList, ReleaseGates: MethodReleaseGates, ReleaseRehearse: MethodReleaseRehearse,
	ReleaseQuote: MethodReleaseQuote, ReleaseRequest: MethodReleaseRequest, ReleaseStatus: MethodReleaseStatus,
	ReleasePause: MethodReleasePause, ReleaseRollbackRequest: MethodReleaseRollbackRequest,
}

// ReleaseMethod 把工具名映射成转发方法名；不是发布工具返回空。
func ReleaseMethod(tool string) string { return releaseToolMethods[tool] }

// ReleaseToolForMethod 是 ReleaseMethod 的反向映射。
func ReleaseToolForMethod(method string) string {
	for tool, m := range releaseToolMethods {
		if m == method {
			return tool
		}
	}
	return ""
}

// IsRelease 判断是不是发布工具；IsReleaseRead 判断是不是其中只读的三件（list / gates / status）。
func IsRelease(name string) bool { return ReleaseMethod(name) != "" }
func IsReleaseRead(name string) bool {
	return name == ReleaseList || name == ReleaseGates || name == ReleaseStatus
}

// ReleaseTools 返回发布推进的八件工具（远程与会话内同一份）。
func ReleaseTools() []Tool {
	str := func(max int) map[string]any {
		return map[string]any{"type": "string", "minLength": 1, "maxLength": max}
	}
	obj := func(props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	product := str(64)
	product["description"] = "产品标识，取自 list_releases 的 product。"
	runID := str(160)
	runID["description"] = coreText("runtime.release.run_id")
	return []Tool{
		{
			Name:        ReleaseList,
			Annotations: ReadOnly(),
			Description: "看各产品的发布情况：线上版本、候选版本、门槛是否都满足、还差什么，以及正在进行的发布和最近的发布记录。" +
				"group：active 在发布中、ready 可以发布、blocked 还没达到门槛、current 已是最新。只读，免费。" +
				"用户问「能不能发布」「现在发到哪了」时先用这个。",
			InputSchema: obj(map[string]any{"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "description": "最近发布记录条数，默认 30。"}}),
		},
		{
			Name:        ReleaseGates,
			Annotations: ReadOnly(),
			Description: "某个产品候选版本的发布门槛明细：每一项满足与否、原因，以及用一句话说清「还差什么」（missing）。" +
				"state=unknown 表示这一项暂时取不到，按没满足处理，如实告诉用户「暂时取不到」，不要当成 0 或当成通过。只读，免费。",
			InputSchema: obj(map[string]any{"product": product}, "product"),
		},
		{
			Name:        ReleaseRehearse,
			Annotations: Mutating(),
			Description: "为某个产品的候选版本触发「迁移与退回演练」（不碰线上）。演练结果会进门槛清单；已经有同一候选的有效演练时不会重复触发（started=false）。免费。",
			InputSchema: obj(map[string]any{"product": product}, "product"),
		},
		{
			Name:        ReleaseQuote,
			Annotations: Mutating(),
			Description: "报价（预览）：门槛都满足时给出这次发布的步骤、回退点和门槛快照，报价号 quoteId 15 分钟有效。免费，不会开始发布，也不会通知用户。" +
				"门槛没满足会得到 gates_unmet 并带回还差什么——把它如实告诉用户，不要硬凑。",
			InputSchema: obj(map[string]any{"product": product}, "product"),
		},
		{
			Name:        ReleaseRequest,
			Annotations: Mutating(),
			Description: "凭 quoteId 请用户确认这次发布：用户会收到通知，云鸢「等你决定」里出现一张确认卡，他在手机 App 的卡上确认，或从卡上去网页「发布」页点发布、过了近期登录验证才算确认（卡上也可以选不发了）。**只是请求，不是确认**——" +
				"确认只能由用户本人在云鸢网页或手机 App 里点，你没有办法代他确认，也不要说他已经同意。同一报价重复请求返回同一条。" +
				"返回的 run.state 为 awaiting_confirm 时，告诉用户去云鸢手机 App 的确认卡上或网页「发布」页看门槛并确认；之后用 get_release_status 跟进。" +
				"报价过期得到 quote_expired、门槛在报价之后变了得到 gates_changed：重新报价，不要沿用旧报价号。",
			InputSchema: obj(map[string]any{"quoteId": str(160)}, "quoteId"),
		},
		{
			Name:        ReleaseStatus,
			Annotations: ReadOnly(),
			Description: "某次发布的阶段、时间线与结果。state：awaiting_confirm 等用户确认、queued 排队中（另一个产品正在发布）、running 进行中、" +
				"paused 已暂停（pauseKind=cooldown 是连接被限流后冷却中；attention 是需要用户处理）、released 已完成、rolled_back 已退回、" +
				"rollback_required 需要用户处理（退回没成功）、failed / cancelled 没有发出去。只读，免费。",
			InputSchema: obj(map[string]any{"runId": runID}, "runId"),
		},
		{
			Name:        ReleasePause,
			Annotations: Mutating(),
			Description: "暂停一次发布：当前这一步做完后停住（排队中的直接停在队列外）。免费，可逆——但**继续**只有用户本人能点，你不能继续；" +
				"暂停前想清楚，并把「要去云鸢发布页点继续」告诉用户。",
			InputSchema: obj(map[string]any{"runId": runID}, "runId"),
		},
		{
			Name:        ReleaseRollbackRequest,
			Annotations: Mutating(),
			Description: "请用户确认把某次发布退回上一版：用户会收到通知，云鸢「等你决定」里出现一张退回确认卡（他也可以选不用退回）。**只是请求，不会退回**，退回只能由用户本人在云鸢网页或手机 App 里确认。" +
				"只用于刚发布后发现问题的情形。已有一条等用户处理的退回请求时，再请求返回同一条、不再通知；只有这个产品当前线上的那次发布能请求退回，" +
				"已被新版本取代的会得到 bad_state；没有回退点会得到 no_rollback_point。",
			InputSchema: obj(map[string]any{"runId": runID}, "runId"),
		},
	}
}
