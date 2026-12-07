package sessiontools

// actions.go —— 新建行动的工具面（AI Native 硬门：界面能新建陪同行动、能选思考深度，
// 智能体也必须能，且走同一份服务端状态、同一套权限与额度）。
//
// 远程 MCP（智能体凭据）与会话内本地 MCP（daemon 注入、原样转给 relay）看到的是同一组定义。
// 起行动占并发名额、按用户订阅计费，所以写工具一律「先预览、凭确认执行」，确认幂等。

import "github.com/lumenlanai/kite/kit/agenttext"

const (
	// ListActionOptions 读「新建行动」能选什么：各机器上各智能体可选的思考深度与模型。
	ListActionOptions = "kite_list_action_options"
	// StartCompanion 新建一条陪同行动：在选定机器与目录起主对话，可选思考深度。
	StartCompanion = "kite_start_companion"
	// RefreshModelOptions 让那台机器现在就重新读一次某个智能体的可选模型（等同于机器设置里的「重新读取可选项」）。
	// 此工具只注册正式名称。
	RefreshModelOptions = "kite_refresh_model_options"

	// GetDispatchPolicy / UpdateDispatchPolicy 是账号「派活分档」（任务类型 → 智能体 / 模型 / 思考深度）的读与改（牵线 H-2）。
	// 这两个工具只注册正式名称。
	GetDispatchPolicy    = "kite_get_dispatch_policy"
	UpdateDispatchPolicy = "kite_update_dispatch_policy"

	// GrantActionDispatch / RevokeActionGrant 是行动内「派任务对话只授权一次」的签票与收回（牵线 H-3）。
	GrantActionDispatch = "kite_grant_action_dispatch"
	RevokeActionGrant   = "kite_revoke_action_grant"
	// SetActionConcurrency 调整一条行动「最多同时几路」成员：调低立即生效，调高转成一条给用户的决定。
	SetActionConcurrency = "kite_set_action_concurrency"

	// ListAccountDeletionFailures / RedeliverAccountDeletion 是运维对「注销事件核验停摆」的读与重新投递（仅系统管理员）。
	ListAccountDeletionFailures = "kite_list_account_deletion_failures"
	RedeliverAccountDeletion    = "kite_redeliver_account_deletion"

	// GetActionDefaults / SetActionDefaults 是账号「新行动默认设置」（审批方式 + 同时路数）的读与改：
	// 收紧（调低路数、改回「逐个问」）直接写；放宽（改成「不逐个问」、调高路数）只能转成用户的一条决定，整份同意前不写。
	GetActionDefaults = "kite_get_action_defaults"
	SetActionDefaults = "kite_set_action_defaults"

	// GetUIPreferences / SetUIPreferences 是账号「使用方式」（极客模式 / 对话模式）的读与改（段二 S2-5）：
	// 普通的、随时能改回来的显示设置，不走确认票；智能体替用户切换后界面会提示「由智能体设置」。
	ListCreatorComputers = "kite_list_creator_computers"
	GetUIPreferences     = "kite_get_ui_preferences"
	SetUIPreferences     = "kite_set_ui_preferences"
)

// DispatchTierMaxCount 是账号自定义档位上限，key 由服务端生成。
const DispatchTierMaxCount = 20

// 会话内本地 MCP 转发用的方法名。
const (
	MethodListActionOptions = "kite_list_action_options"
	MethodStartCompanion    = "kite_start_companion"
	// 转发方法名不带产品前缀：{refresh_model_options}。
	MethodRefreshModelOptions = "kite_refresh_model_options"

	MethodGetDispatchPolicy    = "kite_get_dispatch_policy"
	MethodUpdateDispatchPolicy = "kite_update_dispatch_policy"

	MethodGrantActionDispatch = "kite_grant_action_dispatch"
	MethodRevokeActionGrant   = "kite_revoke_action_grant"

	MethodSetActionConcurrency = "kite_set_action_concurrency"

	MethodListAccountDeletionFailures = "kite_list_account_deletion_failures"
	MethodRedeliverAccountDeletion    = "kite_redeliver_account_deletion"

	MethodGetActionDefaults = "kite_get_action_defaults"
	MethodSetActionDefaults = "kite_set_action_defaults"

	MethodGetUIPreferences = "kite_get_ui_preferences"
	MethodSetUIPreferences = "kite_set_ui_preferences"
)

// ActionCreateMethod 把工具名映射成转发方法名；不是本组工具返回空。
func ActionCreateMethod(tool string) string {
	switch tool {
	case ListActionOptions:
		return MethodListActionOptions
	case StartCompanion:
		return MethodStartCompanion
	case RefreshModelOptions:
		return MethodRefreshModelOptions
	case GetDispatchPolicy:
		return MethodGetDispatchPolicy
	case UpdateDispatchPolicy:
		return MethodUpdateDispatchPolicy
	case GrantActionDispatch:
		return MethodGrantActionDispatch
	case RevokeActionGrant:
		return MethodRevokeActionGrant
	case SetActionConcurrency:
		return MethodSetActionConcurrency
	case ListAccountDeletionFailures:
		return MethodListAccountDeletionFailures
	case RedeliverAccountDeletion:
		return MethodRedeliverAccountDeletion
	case GetActionDefaults:
		return MethodGetActionDefaults
	case SetActionDefaults:
		return MethodSetActionDefaults
	case ListCreatorComputers:
		return ListCreatorComputers
	case GetUIPreferences:
		return MethodGetUIPreferences
	case SetUIPreferences:
		return MethodSetUIPreferences
	}
	return ""
}

// ActionCreateToolForMethod 是 ActionCreateMethod 的反向映射。
func ActionCreateToolForMethod(method string) string {
	switch method {
	case MethodListActionOptions:
		return ListActionOptions
	case MethodStartCompanion:
		return StartCompanion
	case MethodRefreshModelOptions:
		return RefreshModelOptions
	case MethodGetDispatchPolicy:
		return GetDispatchPolicy
	case MethodUpdateDispatchPolicy:
		return UpdateDispatchPolicy
	case MethodGrantActionDispatch:
		return GrantActionDispatch
	case MethodRevokeActionGrant:
		return RevokeActionGrant
	case MethodSetActionConcurrency:
		return SetActionConcurrency
	case MethodListAccountDeletionFailures:
		return ListAccountDeletionFailures
	case MethodRedeliverAccountDeletion:
		return RedeliverAccountDeletion
	case MethodGetActionDefaults:
		return GetActionDefaults
	case MethodSetActionDefaults:
		return SetActionDefaults
	case ListCreatorComputers:
		return ListCreatorComputers
	case MethodGetUIPreferences:
		return GetUIPreferences
	case MethodSetUIPreferences:
		return SetUIPreferences
	}
	return ""
}

// ActionCreateTools 返回这一组工具的定义（远程与本地同一份）。
func ActionCreateTools() []Tool {
	str := func(max int) map[string]any { return map[string]any{"type": "string", "maxLength": max} }
	effort := map[string]any{"type": "string", "maxLength": 40,
		"description": "思考深度。只能填 list_action_options 里这台机器上这一家列出的值（OpenCode、DeepSeek 看 effortOptions[].modelEfforts 里所选模型那一组；DeepSeek 所选模型不在表里或没选模型时用 companion 那一份）；不填或空串 = 智能体默认。带深度不带模型会被拒绝（effort_requires_model）。"}
	grantSpec := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"maxMembers": map[string]any{"type": "integer", "minimum": 1, "maximum": 20, "description": "已不再使用，写了也会被忽略：授权只管「要不要逐个问用户」，同时最多几路由 set_action_concurrency 管。"},
			"machines":   map[string]any{"type": "array", "maxItems": 50, "items": str(160), "description": "票覆盖的机器；不填 = 授权这一刻账号下已在线的机器。"},
			"agents":     map[string]any{"type": "array", "maxItems": 16, "items": str(64), "description": "票覆盖的智能体；不填 = 不限。"},
			"tiers":      map[string]any{"type": "array", "maxItems": DispatchTierMaxCount, "items": str(64), "description": "票只覆盖这些档位 key 或名称（服务端转为稳定 key）（派发时必须用 tier 点名且不改写取值）；不填 = 不限。"},
		},
		"additionalProperties": false,
	}
	obj := func(props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	return []Tool{
		{
			Name:        ListActionOptions,
			Annotations: ReadOnly(),
			Description: agenttext.T(agenttext.ZH, "tool.model_options.reading", nil) + "会话（工具里叫 action）：新建会话前先读这一份：capabilities 说明服务端支持哪些选项；" +
				"effortOptions 列出每台机器上每个智能体能选的思考深度，companion 是陪同主持的对话可选的；" +
				"OpenCode 2.x 与 DeepSeek 的深度按模型给，看同一行 effortOptions[].modelEfforts（model → 档位；DeepSeek 不选模型时用 companion 那一份）：先选模型再选深度，模型没有档位时不要渲染/填写深度；选了深度却没给模型会被拒绝（effort_requires_model）。" +
				"列表为空就只能用智能体默认，不要自己编一个档位。" +
				"defaultModel/defaultEffort 只在这台机器明确读到具体默认值时提供；缺失不能取列表第一项补造。modelOptions 列出每台机器上每个智能体起对话（start_session / start_companion）能选的模型，原名原样使用；" +
				agenttext.T(agenttext.ZH, "tool.model_options.read_state", nil) +
				"机器候选默认只列能派活的电脑（没有任何「不派活」用途的）；带「不派活」用途的电脑起不了新对话，默认不出现。每一行的 purposes 写明这台电脑的用途（可多个），dispatchable 写明现在能不能派活；" +
				"purpose 参数可换口径：写 all 全列，或写一个到多个用途名 / 用途 id，只看带其中任一用途的电脑，写 none 只看没有任何用途的电脑（点名 machineId 时不筛）。没有用途的电脑照常可用，可建议用户去给它设个用途。只读。",
			InputSchema: obj(map[string]any{"machineId": str(160), "purpose": map[string]any{"type": "array", "maxItems": 20, "items": str(128),
				"description": "机器候选的用途口径：缺省 = 能派活的；all = 全部；写用途名或 id 只看带其中任一用途的电脑；none = 没有任何用途的电脑。"}}),
		},
		{
			Name:        RefreshModelOptions,
			Annotations: Mutating(),
			Description: agenttext.T(agenttext.ZH, "tool.model_options.refresh", nil) + "让这台机器现在就重新读一次某个智能体的可选模型（等同于用户在机器设置里点「重新读取可选项」）。" +
				"list_action_options 的 modelOptions 里这一行 readState=failed（读过没读成）或 never（没读过），且用户要选模型时用它；" +
				"machineId、agent 都取自 modelOptions 那一行（只对 supported 的智能体有效）。" +
				"这会在那台机器上起一个真的智能体进程去读选择界面，约十几秒，不发任何提示、不消耗额度，所以有频率限制：同一台机器同一个智能体 5 分钟内最多 3 次，超了得到 rate_limited，别循环重试。" +
				"返回 readState（ok=读到了，failed=没读成）与 reason（失败成因码，如 needs_login 没登录、custom_model_only 用户给它配了自定义模型、probe_timeout 这次超时），读到时带 models（原名原样使用）；OpenCode 2.x、DeepSeek 另带 modelEfforts（模型 → 档位，空数组 = 这个模型不能调深度）。" +
				"没读成就如实告诉用户这台电脑上暂时读不到可选模型，只能用智能体默认，不要自己编模型名；needs_login 让用户先到那台机器上登录一次。" +
				"机器离线得到 machine_offline，同一家正在读得到 prober_busy，等一会儿再试。",
			InputSchema: obj(map[string]any{"machineId": str(160), "agent": str(64)}, "machineId", "agent"),
		},
		{
			Name:        StartCompanion,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：新建一条陪同会话：在选定机器与目录起一段主持的对话，goal 是它收到的第一句；以后它派出的成员都归在这个会话里。" +
				"effort 可选（claude/codex 用 list_action_options 里 companion 列出的值；OpenCode 2.x、DeepSeek 看所选模型的 modelEfforts 那一组；不填 = 智能体默认；带深度不带模型会被拒绝 effort_requires_model）；" +
				"model 可选（只能用 list_action_options 的 modelOptions 里这台机器、这个智能体列出的值，不填 = 智能体默认）。" +
				"tier 可选：按账号「派活分档」（get_dispatch_policy）按用户分档表里的 key 或名称点名；找不到回 tier_not_found，agent / model / effort 没写的按这一档补；不带 tier 时用账号默认档位，都没设置就是智能体默认。" +
				"显式写的 agent / model / effort 永远优先；预览的 effective 如实回显生效的 agent / model / effort 与 source（explicit = 自己写的，tier = 来自你点名的分档，default = 账号默认档位或智能体默认），把 source 告诉用户；" +
				"分档里的取值在这台机器上不可选会被拒绝（tier_option_unavailable，hint 说明缺哪一项、能选什么），不会悄悄改成默认——把情况告诉用户，由他决定。" +
				"第一次调用只拿预览（占用的并发名额、剩余额度、生效的智能体与深度），把它告诉用户（concurrentSlotsRemaining 为 null 且 concurrentSlotsUnlimited=true 表示这个账号的并发对话不限，如实说「不限」，不要当成 0 或缺失），得到同意后只带 confirmationToken 再调一次；起对话有账号级频率限制，超了得到 session_start_rate_limited，等一会儿再用同一张确认票重试，不要反复另起；" +
				"确认是幂等的，结果不确定就用同一个确认票再调，不要重新预览。深度不在可选清单里会被拒绝（effort_unsupported），模型不在可选清单里会被拒绝（invalid_model），机器上的云鸢太旧不认模型会被拒绝（model_upgrade_required），都不会悄悄改成默认。" +
				"memberGrant 可选：用户希望这个会话里的主持的对话派成员不用逐个问他时带上（machines 默认账号下已在线的机器；agents / tiers 默认不限；maxMembers 已不再使用，写了会被忽略），预览会把范围一并列给用户，用户同意那一次就同时授权；不带就逐个问用户。授权只给这个会话当前的主持，会话结束即失效，之后可用 revoke_action_grant 收回。每个会话另有「最多同时几个成员」的上限（默认 10），两个设置互不相干。",
			InputSchema: obj(map[string]any{
				"initialDeliveryId": str(160), "initialAttachments": map[string]any{"type": "array", "maxItems": 10, "items": map[string]any{"type": "object", "required": []string{"path"}, "properties": map[string]any{"path": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"}, "mime": map[string]any{"type": "string"}, "size": map[string]any{"type": "integer"}}}}, "machineId": str(160), "workspace": str(4096), "agent": str(64),
				"goal":   map[string]any{"type": "string", "maxLength": 16000},
				"effort": effort, "model": ModelSchema(), "tier": TierSchema(), "memberGrant": grantSpec, "confirmationToken": str(200),
			}),
		},
		{
			Name:        GetDispatchPolicy,
			Annotations: ReadOnly(),
			Description: "读账号的自定义「派活分档」：每档有稳定 key、名称 label、用途 description、智能体、模型与思考深度，数组顺序即用户排序，" +
				"以及默认档位 defaultTier。派对话、新建会话前先读一下，先按每档的 description 选择，再带 key 或名称作为 tier；新账号生效配置为空，未点名时沿用智能体默认，点名未配置档位报 tier_not_found。recommendedTiers 只提供 key、名称和说明，不预填厂商或模型，maxTiers 是上限。" +
				"未配置智能体的档位不可派发，点名或账号默认均返回 tier_not_configured；限定该档位的授权票也不会放行。每一档附 machines：这一档在各台机器上能不能用（available=false 时 missing 说明缺智能体、模型还是思考深度）。revision 是版本号，改的时候用 expectedRevision 带上。只读。" + agenttext.T(agenttext.ZH, "dispatch_policy.key_reason", nil),
			InputSchema: obj(map[string]any{}),
		},
		{
			Name:        UpdateDispatchPolicy,
			Annotations: Mutating(),
			Description: "修改账号的「派活分档」（整份替换，没写进 tiers 的档位视为删除；被会话启动设定或未收回的授权票引用的档位拒绝删除（tier_in_use，文案说明引用者，编号只在 MCP structuredContent.references），删除默认档会明确提示默认会被清空）。这会改变用户以后派活的默认，所以先预览、凭用户同意执行：" +
				"第一次调用带 policy 与 expectedRevision（取自 get_dispatch_policy 的 revision；从没设置过就是 0），只拿预览（改前改后对照），把它告诉用户；" +
				"用户明确同意后只带 confirmationToken 再调一次，确认是幂等的。预览之后别人改过 → conflict，重新读、重新预览。" +
				"新增档位省略 key，由服务端生成；修改和改名保留 key，不允许自行指定新 key。label 是名称（1–40 字、新写或改名时同账号唯一，未改的存量名称原样保留），description 是用途说明（1–240 字）；最多 20 档。tiers 数组顺序就是排序；defaultTier 用 key 或名称、空串清空。新增时 agent 必填；已有档位三个派发取值都留空可取消配置而保留身份；model / effort 不填 = 智能体默认，取值用 list_action_options 里列出的原名。" +
				"存的时候不判这台机器上现在能不能选——派发时才判，不可选会被拒绝（tier_option_unavailable）。",
			InputSchema: obj(map[string]any{
				"policy": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"tiers": map[string]any{
							"type": "array", "maxItems": DispatchTierMaxCount,
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"key":         str(64),
									"label":       str(40),
									"description": str(240),
									"agent":       str(64),
									"model":       ModelSchema(),
									"effort":      effort,
								},
								"required":             []string{"agent"},
								"additionalProperties": false,
							},
						},
						"defaultTier": str(64),
					},
					"required":             []string{"tiers"},
					"additionalProperties": false,
				},
				"expectedRevision":  map[string]any{"type": "integer", "minimum": 0},
				"confirmationToken": str(200),
			}),
		},
		{
			Name:        GrantActionDispatch,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：给一个会话设成「不逐个问用户」：之后这个会话**当前的主持**用 start_session 开成员，落在授权范围内（机器 / 智能体 / 任务类型）就直接起，不再每个都转给用户决定；" +
				"范围外的开成员、会员或额度要用户拍板的，照旧转给用户。这个授权只回答「要不要先问用户」，不带数字——同时最多几个成员是另一个设置（set_action_concurrency），两种审批方式下上限都生效，满了就拒绝。" +
				"授权随会话结束失效，主持交接后跟着新主持走；成员派成员、远程凭据都不能凭它。它还覆盖「收起本会话里已经交了报告（report_status 声明 done / delivered / failed）或已经结束的成员」，" +
				"不再逐个确认关闭 / 移除；结束会话本身仍要用户确认。只有**派出这个会话、且不属于这个会话**的对话 / 凭据能发起：这个会话自己的主持、成员都不能给自己授权（得到 not_action_dispatcher 就请用户在云鸢会话页头自己授权）。已经有授权时智能体只能收紧（不写的项沿用原范围，放宽返回 grant_cannot_widen，用户收回过返回 grant_revoked）；放宽只有用户在网页上能做。授权不按目录限定，派出的对话可落在已在线机器的任意目录。maxMembers 已不再使用，写了会被忽略。这会放宽用户的确认，所以先预览、凭用户同意执行：" +
				"第一次调用只拿预览（授权范围、会替换哪份旧授权），把它原样告诉用户；用户明确同意后只带 confirmationToken 再调一次，确认是幂等的。actionId 不填 = 你自己所在的会话。",
			InputSchema: obj(map[string]any{
				"actionId": str(64), "maxMembers": grantSpec["properties"].(map[string]any)["maxMembers"], "machines": grantSpec["properties"].(map[string]any)["machines"],
				"agents": grantSpec["properties"].(map[string]any)["agents"], "tiers": grantSpec["properties"].(map[string]any)["tiers"], "confirmationToken": str(200),
			}),
		},
		{
			Name:        RevokeActionGrant,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：收回一个会话的「不逐个问用户」，立即生效，之后在这个会话里开成员都转给用户逐个决定。收回只会收紧，不用预览；已经起好的成员不受影响，同时最多几个成员的上限也不变。actionId 不填 = 你自己所在的会话。",
			InputSchema: obj(map[string]any{"actionId": str(64)}),
		},
		{
			Name:        SetActionConcurrency,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：调整一个会话「最多同时几个成员」（1–20，新建会话默认 10；在跑的成员数达到上限，start_session 会得到 action_concurrency_full 被拒，成员结束或被收起后名额自动还回来）。" +
				"**调低立即生效**（status=updated，在跑的成员不受影响，只是暂时不能再开）；**调高只有用户本人能点头**：返回 status=user_decision_required 与 decisionId，已经转成一条给用户的决定，" +
				"用 wait_events（decisionIds）或 get_decision 等结果，用户同意才生效，别重复提交、也别换个参数再试一遍绕过。" +
				"只有这个会话当前的主持、或派出这个会话的对话 / 凭据能调用。maxConcurrent 等于现状返回 unchanged。actionId 不填 = 你自己所在的会话。",
			InputSchema: obj(map[string]any{
				"actionId": str(64), "maxConcurrent": map[string]any{"type": "integer", "minimum": 1, "maximum": 20, "description": "想要的同时在跑成员数上限。"},
			}, "maxConcurrent"),
		},
		{
			Name:        ListAccountDeletionFailures,
			Annotations: ReadOnly(),
			Description: "运维用：列出「注销事件核验连续失败、已停摆」的事件（最早停摆的在前）。仅系统管理员能调，其他人得到 forbidden。" +
				"每条有 eventId、attempts（连续失败次数）、lastError（成因码）、firstFailedAt、failedAt。列表为空 = 没有停摆的事件。limit 默认 50，最多 200。只读。",
			InputSchema: obj(map[string]any{"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 200}}),
		},
		{
			Name:        RedeliverAccountDeletion,
			Annotations: Mutating(),
			Description: "运维用：把一条已停摆的注销事件放回去重新核验（平台恢复后用）。仅系统管理员能调，其他人得到 forbidden。" +
				"eventId 取自 list_account_deletion_failures 或告警。调用只是清零失败计数、让下一轮领取重新向平台核验，不会跳过核验，也不会直接清理任何数据；" +
				"核验仍失败会重新计数，到上限再次停摆。幂等：事件不在停摆状态得到 not_parked（已经放回去或根本没停摆），不要循环重试。",
			InputSchema: obj(map[string]any{"eventId": map[string]any{"type": "string", "minLength": 36, "maxLength": 36}}, "eventId"),
		},
		{
			Name:        GetActionDefaults,
			Annotations: ReadOnly(),
			Description: "会话（工具里叫 action）：读账号的「新会话默认设置」：approvalMode（ask 逐个问 / auto 不逐个问）与 maxConcurrent（同时几个成员，1–20），以及 revision（版本号，改的时候带 expectedRevision）。" +
				"新会话第一次启动时按它落成那个会话自己的审批方式与同时成员数；之后改默认不影响已经在跑的会话。revision=0 表示用户从没设过（逐个问、10 个成员）。只读。",
			InputSchema: obj(map[string]any{}),
		},
		{
			Name:        SetActionDefaults,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：改账号的「新会话默认设置」，只影响之后第一次启动的会话。expectedRevision 取自 get_action_defaults（从没设过就是 0），读到之后别处改过返回 defaults_conflict，重新读再改；idempotencyKey 必填，同一个键重放回同一个结果。" +
				"只收紧的修改（调低或不改 maxConcurrent、approvalMode=ask 改回逐个问）直接生效，返回 status=updated 与新的 defaults。放宽（approvalMode=auto 改成不逐个问、把 maxConcurrent 调高）只有用户本人能点头：返回 status=user_decision_required 与 decisionId，已经转成用户「等你决定」里的一条；" +
				"一次调用里只要有一项放宽，整份都等用户，同意前一项都不写，拒绝或到期保持原样。用 wait_events（decisionIds）或 get_decision 等结果。不要换个键或参数重复申请。",
			InputSchema: obj(map[string]any{
				"expectedRevision": map[string]any{"type": "integer", "minimum": 0},
				"approvalMode":     map[string]any{"type": "string", "enum": []string{"ask", "auto"}},
				"maxConcurrent":    map[string]any{"type": "integer", "minimum": 1, "maximum": 20},
				"idempotencyKey":   str(120),
			}, "expectedRevision", "idempotencyKey"),
		},
		{
			Name:        ListCreatorComputers,
			Annotations: ReadOnly(),
			Description: agenttext.T(agenttext.ZH, "tool.list_creator_computers.desc", nil) +
				agenttext.T(agenttext.ZH, "eco.creator.quote", nil) +
				agenttext.T(agenttext.ZH, "tool.list_creator_computers.desc_tail", nil),
			InputSchema: obj(map[string]any{}),
		},
		{
			Name:        GetUIPreferences,
			Annotations: ReadOnly(),
			Description: agenttext.T(agenttext.ZH, "tool.get_ui_preferences.desc", nil),
			InputSchema: obj(map[string]any{}),
		},
		{
			Name:        SetUIPreferences,
			Annotations: Mutating(),
			Description: agenttext.T(agenttext.ZH, "tool.set_ui_preferences.desc", nil) +
				agenttext.T(agenttext.ZH, "tool.set_ui_preferences.desc_tail", nil),
			InputSchema: obj(map[string]any{
				"expectedRevision": map[string]any{"type": "integer", "minimum": 0},
				"uiMode":           map[string]any{"type": "string", "enum": []string{"geek", "easy"}},
				"locale":           map[string]any{"type": "string", "enum": []string{"zh", "en"}},
				"createRunOn":      str(64),
				"createOwnAsk":     map[string]any{"type": "string", "enum": []string{"yes", "later"}},
				"focus":            map[string]any{"type": "string", "enum": []string{"developer", "creator"}},
				"idempotencyKey":   str(120),
			}, "expectedRevision", "idempotencyKey"),
		},
	}
}

// TierSchema 是 起会话 / 新建行动可选的派活分档（start_session / start_companion）。
func TierSchema() map[string]any {
	return map[string]any{"type": "string", "maxLength": 64,
		"description": "用户派活分档表中的稳定 key 或名称（先读 get_dispatch_policy，按 description 选档）。找不到回 tier_not_found，不回落到别的档。显式 agent / model / effort 优先；不填 = 账号默认档。"}
}
