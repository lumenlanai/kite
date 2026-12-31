package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

// 行动代号与续接相关的 MCP 工具。
//
// 以下工具通过各自的正式名称注册：
//   读        find_action / get_action_resume_pack / read_action_doc / list_action_todos
//   写·只审计  create_action_draft / update_action_dossier / put_action_doc / append_action_log
//             update_action_criteria_status（只有此刻的主持）/ set_action_todo_state / reply_action_todo（替用户）
//             propose_action_criteria_change（主持或用户的远程智能体申请改条件，用户同意才生效）
//   写·先预览  launch_action / resume_action / adopt_action_members
//   写·只审计  rename_action（改名 / 给普通行动补代号，任何状态的行动都行）
// update_action_dossier 的「定稿」、put_action_doc 覆盖已定稿文件也走预览 → 确认。
// 确认一律是「只带 confirmationToken 再调一次」；工具面没有任何参数能让智能体自己宣布「已确认」。

const (
	ListActionSync           = "kite_list_action_sync"
	RetryActionSync          = "kite_retry_action_sync"
	RecordIntake             = "kite_record_intake"
	TriageIntake             = "kite_triage_intake"
	GetActionDigest          = "kite_get_action_digest"
	UnbindActionProject      = "kite_unbind_action_project"
	BindActionProject        = "kite_bind_action_project"
	DispatchLane             = "kite_dispatch_lane"
	RetriageIntake           = "kite_retriage_intake"
	FindAction               = "kite_find_action"
	GetActionResumePack      = "kite_get_action_resume_pack"
	ListActionInsights       = "kite_list_action_insights"
	ListActionFiles          = "kite_list_action_files"
	ListActionDocVersions    = "kite_list_action_doc_versions"
	ListActionLog            = "kite_list_action_log"
	ReadActionDoc            = "kite_read_action_doc"
	CreateActionDraft        = "kite_create_action_draft"
	UpdateActionDossier      = "kite_update_action_dossier"
	PutActionDoc             = "kite_put_action_doc"
	AppendActionLog          = "kite_append_action_log"
	LaunchAction             = "kite_launch_action"
	ResumeAction             = "kite_resume_action"
	AdoptActionMembers       = "kite_adopt_action_members"
	RenameAction             = "kite_rename_action"
	AddActionCriteriaRefs    = "kite_add_action_criteria_refs"
	RemoveActionCriterionRef = "kite_remove_action_criterion_ref"
	// 行动关联的项目与依据（手动关联 / 取消关联仍是 bind_action_project / unbind_action_project）。
	ListActionProjects = "kite_list_action_projects"

	// 草稿的先后依赖：等另一条行动结束 / 等项目管理应用里程碑关闭 / 等项目管理应用某条判据达成；没满足时启动被拒。
	AddActionDependency    = "kite_add_action_dependency"
	RemoveActionDependency = "kite_remove_action_dependency"
	ListActionDependencies = "kite_list_action_dependencies"

	// 行动概览：达成条件与「等你处理」。
	UpdateActionCriteriaStatus = "kite_update_action_criteria_status"
	ListActionTodos            = "kite_list_action_todos"
	GetBatchBoard              = "kite_get_batch_board"
	SetActionTodoState         = "kite_set_action_todo_state"
	ReplyActionTodo            = "kite_reply_action_todo"
	// 条件本身的改动：任何智能体都只能申请（主持，或用户的远程智能体），用户同意才生效。
	ProposeActionCriteriaChange = "kite_propose_action_criteria_change"
)

// 会话内本地 MCP 经 wire.ActionToolRequest 转发时用的方法名（正名即方法名）。
const (
	MethodFindAction            = "kite_find_action"
	MethodGetActionResumePack   = "kite_get_action_resume_pack"
	MethodReadActionDoc         = "kite_read_action_doc"
	MethodListActionDocVersions = "kite_list_action_doc_versions"
	MethodCreateActionDraft     = "kite_create_action_draft"
	MethodUpdateActionDossier   = "kite_update_action_dossier"
	MethodPutActionDoc          = "kite_put_action_doc"
	MethodAppendActionLog       = "kite_append_action_log"
	MethodLaunchAction          = "kite_launch_action"
	MethodResumeAction          = "kite_resume_action"
	MethodAdoptActionMembers    = "kite_adopt_action_members"
	MethodRenameAction          = "kite_rename_action"

	MethodAddActionDependency    = "kite_add_action_dependency"
	MethodRemoveActionDependency = "kite_remove_action_dependency"
	MethodListActionDependencies = "kite_list_action_dependencies"

	MethodUpdateActionCriteriaStatus = "kite_update_action_criteria_status"
	MethodListActionTodos            = "kite_list_action_todos"
	MethodGetBatchBoard              = "kite_get_batch_board"
	MethodSetActionTodoState         = "kite_set_action_todo_state"
	MethodReplyActionTodo            = "kite_reply_action_todo"

	MethodProposeActionCriteriaChange = "kite_propose_action_criteria_change"

	// MethodPutActionDocChunk 是 daemon 替会话内智能体上传大文件（localPath）时用的内部方法：不是工具，不对模型开放。
	MethodPutActionDocChunk = "kite_put_action_doc_chunk"
)

var dossierToolMethods = map[string]string{
	ListActionSync: "kite_list_action_sync", RetryActionSync: "kite_retry_action_sync",
	GetActionRetroFacts:     "kite_get_action_retro_facts",
	GetUsageReport:          GetUsageReport,
	RequestDossierExpansion: RequestDossierExpansion,
	GetSkill:                "kite_get_skill",
	GetNoticeRefs:           MethodGetNoticeRefs,
	RequestActionForceEnd:   "kite_request_action_force_end", RequestActionCriterionDrop: "kite_request_action_criterion_drop",
	SubmitForReview: "kite_submit_for_review", DecideSubmission: "kite_decide_submission",
	RecordIntake: "kite_record_intake", TriageIntake: "kite_triage_intake", RetriageIntake: "kite_retriage_intake", GetActionDigest: "kite_get_action_digest",
	BindActionProject: "kite_bind_action_project", UnbindActionProject: "kite_unbind_action_project", AddActionCriteriaRefs: "kite_add_action_criteria_refs", RemoveActionCriterionRef: "kite_remove_action_criterion_ref", ListActionProjects: "kite_list_action_projects", DispatchLane: "kite_dispatch_lane",
	FindAction: MethodFindAction, GetActionResumePack: MethodGetActionResumePack, ReadActionDoc: MethodReadActionDoc, ListActionInsights: ListActionInsights, ListActionFiles: "kite_list_action_files", ListActionDocVersions: MethodListActionDocVersions, ListActionLog: "kite_list_action_log",
	CreateActionDraft: MethodCreateActionDraft, UpdateActionDossier: MethodUpdateActionDossier, PutActionDoc: MethodPutActionDoc,
	AppendActionLog: MethodAppendActionLog, LaunchAction: MethodLaunchAction, ResumeAction: MethodResumeAction,
	AdoptActionMembers: MethodAdoptActionMembers, RenameAction: MethodRenameAction,
	AddActionDependency: MethodAddActionDependency, RemoveActionDependency: MethodRemoveActionDependency, ListActionDependencies: MethodListActionDependencies,
	UpdateActionCriteriaStatus: MethodUpdateActionCriteriaStatus, ListActionTodos: MethodListActionTodos, GetBatchBoard: MethodGetBatchBoard,
	SetActionTodoState: MethodSetActionTodoState, ReplyActionTodo: MethodReplyActionTodo,
	ProposeActionCriteriaChange: MethodProposeActionCriteriaChange,
	// 项目页两件只读工具（定义见 projects.go）：会话内本地 MCP 按同一条转发路径交给 relay。
	ListProjects: "kite_list_projects", GetProject: "kite_get_project",
}

// DossierMethod 把工具名映射成转发方法名；不是本组工具返回空。
func DossierMethod(tool string) string {
	if IsStorageTool(tool) {
		return tool
	}
	return dossierToolMethods[tool]
}

// DossierToolForMethod 是 DossierMethod 的反向映射。
func DossierToolForMethod(method string) string {
	if IsStorageTool(method) {
		return method
	}
	for tool, m := range dossierToolMethods {
		if m == method {
			return tool
		}
	}
	return ""
}

// IsDossier 判断是不是本组工具；IsDossierRead 判断其中只读的四件。
func IsDossier(name string) bool { return DossierMethod(name) != "" }
func IsDossierRead(name string) bool {
	return (IsStorageTool(name) && StorageMethodRead(name)) || name == ListActionSync || name == ListActionInsights || name == ListActionFiles || name == ListActionDocVersions || name == ListActionLog || name == GetActionRetroFacts || name == GetUsageReport || name == GetSkill || name == GetNoticeRefs || name == GetActionDigest || name == FindAction || name == GetActionResumePack || name == ReadActionDoc || name == ListActionTodos || name == ListActionDependencies || name == ListActionProjects || name == GetBatchBoard || name == ListProjects || name == GetProject
}

// DossierContentMaxBytes 是 put_action_doc 的 content 上限；更大的文件只有会话内本地 MCP 能用 localPath。
const DossierContentMaxBytes = 512 << 10

// DossierTools 返回本组十六件工具（远程与会话内同一份）。
func DossierTools() []Tool {
	str := func(max int) map[string]any { return map[string]any{"type": "string", "maxLength": max} }
	described := func(m map[string]any, desc string) map[string]any { m["description"] = desc; return m }
	obj := func(props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	include := func(values ...string) map[string]any {
		return map[string]any{"type": "array", "maxItems": len(values), "items": map[string]any{"type": "string", "enum": values}, "description": "要一并返回的完整视图；默认只回本次变更的条目、最新版本号与计数。"}
	}
	actionID := described(str(64), "会话编号（工具里叫 action；tk_…），取自 find_action 的 id。与 codename 二选一。")
	codename := described(str(60), "会话代号（工具里叫 action）。与 actionId 二选一；代号不精确匹配时回 action_not_found，先用 find_action。")
	ref := func() map[string]any { return obj(map[string]any{"actionId": actionID, "codename": codename}) }
	token := described(str(200), "确认票：第一次调用返回的 confirmationToken。带它时不能再带别的参数；用户明确同意后才可以带，确认是幂等的。")
	launch := obj(map[string]any{"machineId": str(160), "workspace": str(1000), "agent": str(64), "model": str(80), "effort": str(40), "tier": TierSchema()})
	launch["description"] = "启动设定：「启动」「继续」时按它预填。可以不填，启动时再给。"
	refItem := obj(map[string]any{
		"kind":  map[string]any{"type": "string", "enum": []string{"robin_milestone", "robin_plan_item", "deerlight_doc", "deerlight_project", "flicker_project", "git", "url"}},
		"ref":   str(500),
		"label": str(120),
		"pin":   described(str(80), coreText("tool.dossier_ref.pin")),
	}, "kind", "ref")
	laneItem := obj(map[string]any{
		"laneKey": described(str(64), "这个成员的稳定名字，如 J3。"), "title": str(100), "agent": str(64), "model": str(80), "effort": str(40),
		"role": map[string]any{"type": "string", "enum": []string{"", "coordinator"}}, "coordinator": str(64),
		"briefDoc": str(255), "reportDoc": str(255), "sortOrder": map[string]any{"type": "integer"},
		"status": map[string]any{"type": "string", "enum": []string{"queued", "dispatched", "blocked", "rework", "planned", "running", "delivered", "in_review", "done", "dropped"}},
	}, "laneKey")
	for key, value := range LaneContractSchema()["properties"].(map[string]any) {
		laneItem["properties"].(map[string]any)[key] = value
	}
	laneItem["properties"].(map[string]any)["declaredStatus"] = laneItem["properties"].(map[string]any)["status"]
	laneItem["properties"].(map[string]any)["brief"] = obj(map[string]any{"path": str(255)}, "path")
	todoItem := obj(map[string]any{
		"id":   described(map[string]any{"type": "integer", "minimum": 1}, "改已有待办时给编号；不给就是新增。"),
		"body": str(500), "who": map[string]any{"type": "string", "enum": []string{"user", "host"}, "description": "user 等用户（开着时必须带 decisionId）/ host 主持自己跟进的事。"},
		"state":   map[string]any{"type": "string", "enum": []string{"open", "done", "dropped"}},
		"laneKey": str(64), "decisionId": described(str(160), "who=user 且开着时必填：先用 request_review 发决策卡，把返回的 decisionId 填在这里，卡必须还在等用户答复。用户只在「等你决定」里看到并答复这张卡，会话页不单列。"),
		"refs": map[string]any{"type": "array", "maxItems": 20, "items": str(255)},
	}, "body", "who")
	op := obj(map[string]any{
		"op":      map[string]any{"type": "string", "enum": []string{"set_brief", "set_goal", "rename", "set_launch", "set_binding", "set_criteria_refs", "set_policy", "add_ref", "remove_ref", "upsert_lane", "upsert_todo", "finalize"}},
		"text":    described(str(DossierContentMaxBytes), "set_brief 的简介（≤ 200 字）/ set_goal 的目标全文 / rename 的新代号。"),
		"policy":  obj(map[string]any{"reviewMode": map[string]any{"type": "string", "enum": []string{"host_first", "direct", "host_final"}, "description": "用户选择的交审模式；智能体修改必须先预览并经用户确认。"}}, "reviewMode"),
		"binding": actionBindingSchema(), "includeAllCriteria": map[string]any{"type": "boolean"}, "criterionRefs": map[string]any{"type": "array", "maxItems": 10000, "items": actionCriterionRefSchema()},
		"launch": launch, "ref": refItem, "lane": laneItem, "todo": todoItem,
		"paths": described(map[string]any{"type": "array", "maxItems": 50, "items": str(255)}, "finalize 要定稿的文件路径（锁住的是定稿那一刻的最新版本）。"),
	}, "op")
	startProps := func() map[string]any {
		return map[string]any{
			"actionId": actionID, "codename": codename,
			"machineId": described(str(160), "在哪台电脑上起新主持；不填 = 用启动设定里的。"),
			"workspace": described(str(1000), "目录；不填 = 用启动设定里的（机器没换时）。"),
			"agent":     str(64), "model": str(80), "effort": str(40), "tier": TierSchema(),
			"confirmationToken": token,
		}
	}
	resumeProps := startProps()
	resumeProps["keepPrevious"] = described(map[string]any{"type": "boolean"}, "换主持时保留原来的主持的对话（默认接手后关闭它）。")
	resumeProps["askPrevious"] = described(map[string]any{"type": "boolean"}, "换主持时先请在跑的前任写一份交接说明（默认 true；它 60 秒内没交就直接用续接包）。")
	adoptItem := obj(map[string]any{
		"sessionId": str(64), "laneKey": described(str(64), "收编后这个对话属于哪个成员。"), "laneTitle": str(100),
	}, "sessionId", "laneKey")
	tools := append(append(append(append(submissionTools(), retroTools()...), KiteSkill().Tool()), noticeRefTools()...), []Tool{
		{Name: RecordIntake, Annotations: Mutating(), Description: "会话（工具里叫 action）：逐字记录用户插单，不改写原话；来源省略时如实记为本对话转录。成员可代录在自己对话里收到的话，主持负责分拣。重试复用同一幂等键。", InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "text": str(16000), "source": obj(map[string]any{"kind": map[string]any{"type": "string", "enum": []string{"user_message", "decision", "session", "external"}}, "ref": str(1024)}, "kind", "ref"), "idempotencyKey": str(80)}, "text", "source", "idempotencyKey")},
		{Name: TriageIntake, Annotations: Mutating(), Description: coreText("tool.triage_intake.desc"), InputSchema: obj(map[string]any{
			"actionId": actionID, "codename": codename, "intakeId": str(64),
			"expectedVersion": map[string]any{"type": "integer", "minimum": 1},
			"idempotencyKey":  str(80),
			"laneActionId":    described(str(64), "Optional action ID from an existing member reference. It must identify the action containing the intake."),
			"triage": obj(map[string]any{
				"state":      map[string]any{"type": "string", "enum": []string{"to_lane", "to_next", "merged", "declined"}},
				"laneKey":    described(str(64), "Required for to_lane. Use the member key from this action, or match lane.laneKey when creating a member."),
				"planItemId": str(160), "robinProjectId": str(160), "milestoneId": str(160),
				"mergedInto": str(160), "reason": str(2000), "decisionId": str(160),
			}, "state"),
			"lane": described(obj(map[string]any{
				"laneKey": str(64), "title": str(400), "briefDoc": str(255), "agent": str(64), "model": str(80),
				"effort": str(40), "machineId": str(160), "workspace": str(1000), "tier": TierSchema(),
				"covers": LaneContractSchema()["properties"].(map[string]any)["covers"], "dependsOn": LaneContractSchema()["properties"].(map[string]any)["dependsOn"],
			}, "laneKey", "title", "briefDoc", "covers"), "Supply this declaration only when creating a new member with to_lane."),
		}, "intakeId", "expectedVersion", "triage", "idempotencyKey")},
		{Name: GetActionDigest, Annotations: ReadOnly(), Description: coreText("tool.get_action_digest.desc"), InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "cursor": str(128)})},
		{
			Name:        GetBatchBoard,
			Annotations: ReadOnly(),
			Description: "会话（工具里叫 action）：读本批进度看板——各路的最新提交、合入请求、检查结论、是否已进批次，与网页协理对话右栏是同一份数据。主持看全部；协理只看到自己与名下成员路；其他成员会被拒。只读，不现场打 GitHub（refresh=true 会尽力补一轮，最多等 5 秒、同一行动 30 秒内只生效一次）。返回 stale=true 时说明有一路观测早于 60 秒，不是没数据。",
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename,
				"coordinator": described(str(64), "只看这个协理路与它名下的成员路；协理调用时缺省就是自己那一路。"),
				"refresh":     described(map[string]any{"type": "boolean"}, "尽力补一轮观测（最多等 5 秒；积压与限流时可能仍为旧值）。"),
			}),
		},
		{
			Name:        FindAction,
			Annotations: ReadOnly(),
			Description: "会话（工具里叫 action）：默认仅查有代号的会话；kind=light 仅无代号的会话，kind=all 两者。按代号或关键词查会话。用户提到一个短名（如「牵线」「接着做牵线」）时先用这个：它可能是会话代号（工具里叫 action）。" +
				agenttext.T(agenttext.ZH, "tool.find_action.recent", nil) +
				"代号精确命中（含 30 天内的旧代号，matchedBy=alias）只回那一条；否则按代号 / 简介关键词最多回 10 条；没找到如实回空，不要猜。" +
				"返回代号、状态（draft 定稿未启动 / active 进行中 / unhosted 没人主持 / ended 已结束）、简介、编号、档案修订号。只读。",
			InputSchema: obj(map[string]any{
				"query": described(map[string]any{"type": []string{"string", "null"}, "maxLength": 200}, "代号或关键词。"+agenttext.T(agenttext.ZH, "tool.find_action.query_desc", nil)),
				"kind":  map[string]any{"type": "string", "enum": []string{"codename", "light", "all"}},
				"limit": described(map[string]any{"type": "integer", "minimum": 1, "maximum": 30}, agenttext.T(agenttext.ZH, "tool.find_action.limit_desc", nil)),
			}),
		},
		{
			Name:        GetActionResumePack,
			Annotations: ReadOnly(),
			Description: coreText("tool.get_action_resume_pack.desc"),
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename,
				"section": map[string]any{"type": "string", "enum": []string{"log", "todos", "milestones", "lanes", "criteria"}},
				"after":   described(str(1024), coreText("resume.paged.after_param")),
			}),
		},
		{
			Name:        ReadActionDoc,
			Annotations: ReadOnly(),
			Description: coreTextWith("tool.read_action_doc.desc", DossierPathParams()),
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename, "path": described(str(255), "如 目标.md、规格/xxx.md、任务单/J3.md、报告/J3.md。"),
				"version": map[string]any{"type": "integer", "minimum": 0}, "offset": map[string]any{"type": "integer", "minimum": 0},
				"limit": map[string]any{"type": "integer", "minimum": 0, "maximum": 60000},
			}, "path"),
		},
		{
			Name:        CreateActionDraft,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：建一条定稿未启动的会话草稿：代号、简介、目标全文、启动设定、引用。不起对话、不占并发名额，不需要用户确认（只记审计）；每个账号最多 20 条草稿。" +
				"代号 1–12 字（汉字、字母、数字、空格、·、-），永久唯一，被占用回 codename_taken 并带上占用者的编号。" +
				"档案里不写密钥值、令牌、内部端点凭据：含密钥形态的内容会被整体拒收（secret_like_content）。" +
				"一次排好几条草稿、它们有先后时，建好后用 add_action_dependency 把先后写进依赖，启动闸门只认依赖。",
			InputSchema: obj(map[string]any{
				"codename": described(str(60), "会话代号（工具里叫 action）。"), "brief": described(str(2000), "一句话简介（≤ 200 字）。"),
				"goal":   described(str(DossierContentMaxBytes), "目标全文（Markdown），写入「目标.md」。"),
				"launch": launch, "refs": map[string]any{"type": "array", "maxItems": 50, "items": refItem},
			}, "codename"),
		},
		{
			Name:        UpdateActionDossier,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：一次提交多条档案操作（set_binding 单独提交，其余支持批量；set_brief / set_goal / rename / set_launch / add_ref / remove_ref / upsert_lane / upsert_todo / finalize），整批要么都生效要么都不生效；" +
				"必须带 expectedRevision（取自 find_action / get_action_resume_pack 的 dossierRevision），按本次触及的对象核对；只有这些对象在你读过之后被改过才回 conflict，读冲突对象的现值再提交。" +
				"未定稿的部分只记审计。改已定稿的目标、「定稿」本身要先预览（改代号撞名直接得到 codename_taken，不用预览）：第一次调用返回 confirmation_required、reasons 和 confirmationToken，" +
				"用人话告诉用户要改什么（定稿时预览里 willLock 列着要锁的文件和版本），用户明确同意后只带 confirmationToken 再调一次。写档案的资格：此刻的主持的对话；本会话的成员只能改自己的成员信息和待办；前任主持的对话交接后只读。" +
				"要用户答复或动手的事只走统一决策卡：先 request_review，再写 who=user 的待办并带上它的 decisionId；没带或卡已答复 / 过期 / 撤回会得到 decision_required / decision_closed。只是你自己要跟进的写 who=host。" +
				"\n\n" + coreText("lane.coverage.description"),
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename,
				"expectedRevision":  described(map[string]any{"type": "integer", "minimum": 0}, "必填：档案修订号，取自 find_action / get_action_resume_pack 的 dossierRevision。只有凭 confirmationToken 确认时不用带。"),
				"ops":               described(map[string]any{"type": "array", "minItems": 1, "maxItems": 50, "items": op}, "必填：要做的操作（凭 confirmationToken 确认时不用带）。"),
				"confirmationToken": token,
			}),
		},
		{
			Name:        PutActionDoc,
			Annotations: Mutating(),
			Description: coreText("tool.put_action_doc.desc") +
				coreText("tool.put_action_doc.paths") + "\n\n" + coreText("tool.consent.flow"),
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename, "path": described(str(255), "档案内路径。"),
				"kind":              map[string]any{"type": "string", "enum": []string{"goal", "spec", "brief", "report", "review", "launch", "other"}, "description": coreText("tool.put_action_doc.kind")},
				"content":           described(str(DossierContentMaxBytes), "文件内容（UTF-8 文本）。"),
				"machineId":         described(str(160), coreText("tool.put_action_doc.machine")),
				"localPath":         described(str(4096), "仅对话内本地 MCP：对话工作区或本机 worktree 根内的普通文件（≤ 8 MiB）；相对路径按对话工作区解析。凭据、隐藏路径、.. 穿越及符号链接逃逸会被拒绝。"),
				"expectedRevision":  described(map[string]any{"type": "integer", "minimum": 0}, "可选：按本次触及的对象核对，文件在你读过之后被改过才回 conflict。"),
				"expectedVersion":   described(map[string]any{"type": "integer", "minimum": 0}, "可选：按文件自身的最新版本号核对；版本不符回 conflict。与 expectedRevision 各自核对，不互为别名。"),
				"confirmationToken": token,
			}, "path"),
		},
		{
			Name:        AppendActionLog,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：追加一条运行记录（只记审计）。主持每做一个裁定、派出、审查、合入都记一条；成员记自己的进展。" +
				"kind：decision / dispatch / review / merge / handoff / state / note，省略为 note。可带 idempotencyKey，显式键保留 24 小时，窗口内同键同参只追加一次，同键异参返回 idempotency_conflict；过期后同键可能追加新记录。正文统一截到 2000 字。含密钥形态的内容拒收。",
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename,
				"kind": map[string]any{"type": "string", "enum": []string{"decision", "dispatch", "review", "merge", "handoff", "state", "note"}},
				"body": str(2000), "refs": map[string]any{"type": "array", "maxItems": 20, "items": str(255)},
			}, "kind", "body"),
		},
		{
			Name:        LaunchAction,
			Annotations: Mutating(),
			Description: coreText("tool.launch_action.desc") + "\n\n" + coreText("tool.consent.flow"),
			InputSchema: obj(startProps()),
		},
		{
			Name:        ResumeAction,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：给一条已启动过的会话起新主持：没人主持（unhosted）= 续接；进行中（active）= 换主持；已结束（ended）= 重新打开。任意在线的电脑与智能体，前任不在也能续。" +
				coreText("tool.resume_action.consent") + coreText("tool.consent.flow") +
				"新主持在那台电脑上没起来会得到 start_session_exited（会话原样停着、没有换主持），换一台在线的电脑重新预览。",
			InputSchema: obj(resumeProps),
		},
		{
			Name:        AdoptActionMembers,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：把在跑的对话收编为本会话的某个成员（迁移用）：对话不中断，提醒改投给本会话的主持；原来的独立陪同会话以「并入」结束且不收起对话。" +
				coreText("tool.adopt_action_members.consent") + coreText("tool.consent.flow") +
				"只能收编自己账号下、还没结束的对话，主持自己和别的有代号的会话的成员不行。",
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename,
				"items": map[string]any{"type": "array", "minItems": 1, "maxItems": 50, "items": adoptItem}, "confirmationToken": token,
			}),
		},
		{
			Name:        RenameAction,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：按本次触及的对象核对。给会话改名，或给没有代号的普通会话补一个代号。任何状态的会话都行（进行中、没人主持、已结束）；只记审计，不需要预览确认。" +
				"有代号的会话：改的是代号（1–12 字，汉字、字母、数字、空格、·、-；永久唯一，旧代号 30 天内仍能找到这个会话）。" +
				"普通会话（find_action 里 plain=true）：默认改的是标题；asCodename=true 则把 name 当代号补上去，升级为有代号的会话——会话编号、主持的对话、成员的对话都不中断也不换主持，此后可以派成员的对话、按代号续接、取续接包，旧标题留作简介与目标初稿。" +
				"你是会话里的主持的对话时，actionId 与 codename 都可以不传：指的就是你所在的这个会话；如果你的对话还没有会话记录（用户直接开的对话、还没派过活），云鸢会为它建好会话并同时占住代号（代号被占用就什么都不建，得到 codename_taken），不必另开新会话；这时 name 就是代号。用户的远程凭据没有「自己的会话」，必须传 actionId 或 codename。" +
				"撞名得到 codename_taken（带占用者的编号）；别处刚改过得到 conflict，重新 find_action 读现状再改。" +
				"只有用户本人、此刻的主持的对话、用户的远程凭据能改；本会话的成员和前任主持不行（dossier_not_writable）。",
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename,
				"name":       described(str(200), "新名字：有代号的会话 = 新代号；普通会话 = 新标题（≤ 60 字），或 asCodename=true 时的新代号。"),
				"asCodename": described(map[string]any{"type": "boolean"}, "仅对普通会话：把 name 当代号补上，升级为有代号的会话。"),
				"expectedRevision": described(map[string]any{"type": "integer", "minimum": 0},
					"可选：有代号的会话按本次触及的对象核对（取自 find_action 的 dossierRevision）；不给就以此刻现状为准。"),
				"expectedTitle": described(str(200), "可选：普通会话按标题做 CAS（取自 find_action 的 title）。"),
			}, "name"),
		},
		{
			Name:        UpdateActionCriteriaStatus,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：更新达成条件的状态与进度（概览上「达成情况」读的就是它）。**只有这个会话此刻的主持**能调：成员、别的会话的主持、交接后的前任、用户的远程凭据都会得到 not_action_host" +
				"（成员把进展写进自己的报告，由主持来更新）。有可验证的进展就更新那一条：state（pending 未开始 / active 进行中 / met 已达成 / deferred 顺延；没有 dropped——放弃一条条件只能由用户本人决定，用 request_action_criterion_drop 请他答复，直接写会得到 criterion_drop_requires_user）、progress（0–100）、note（一句当前进展，≤ 120 字）、" +
				"evidence（依据链接，≤ 5 条，https 或本会话已存在文件的固定版本 kite-action:// 链接）。标 met 请附依据链接，结束会话前会核对。转交用 state=handoff，同时给 handoff.reason 和 projectId/milestoneId 或 actionId；顺延 deferred 仍是未闭合。" +
				"每条必须带 expectedVersion（取自 get_action_resume_pack 的条件 version），撞上别处先改了得到 conflict，重新读再提交；一次最多 30 条，整批要么都生效要么都不生效；必须带 idempotencyKey，同键同参重发回原结果、不重复写，同键异参得到 idempotency_conflict。" +
				"这个工具改不了条件本身（名称、口径、增删、排序）：要改请用 propose_action_criteria_change 申请，用户在「等你决定」里同意才生效。主持自己的写入不会回推给主持，只记审计。",
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename,
				"items": map[string]any{"type": "array", "minItems": 1, "maxItems": 30, "items": obj(map[string]any{
					"id":              described(str(500), "自有条件编号（c_…）；引用型条件以 robin: 开头，只读，写状态返回 criteria_owned_by_robin。"),
					"expectedVersion": map[string]any{"type": "integer", "minimum": 1},
					"state":           map[string]any{"type": "string", "enum": []string{"pending", "active", "met", "deferred", "handoff"}},
					"progress":        map[string]any{"type": "integer", "minimum": 0, "maximum": 100},
					"clearProgress":   described(map[string]any{"type": "boolean"}, "true = 清掉进度；不能与 progress 同给。"),
					"handoff":         obj(map[string]any{"projectId": str(160), "milestoneId": str(160), "actionId": str(64), "reason": str(4000)}, "reason"),
					"note":            described(str(480), "一句当前进展，≤ 120 字；给空字符串 = 清掉。"),
					"evidence": map[string]any{"type": "array", "maxItems": 5, "items": obj(map[string]any{
						"label": str(120), "url": described(str(2048), "https 或本会话文件的 kite-action:// 固定版本链接，取自 list_action_files / put_action_doc。"),
					}, "url")},
				}, "id", "expectedVersion")},
				"idempotencyKey": described(str(80), "必填，幂等键：同一次更新重试时用同一个值，换一次新的更新就换一个新值。"),
			}, "items", "idempotencyKey"),
		},
		{
			Name:        ListActionTodos,
			Annotations: ReadOnly(),
			Description: coreText("action.todos.description") + coreText("action.todos.details") +
				"默认只列等用户的、还开着的（每条都挂着一张统一决策卡，用户在「等你决定」里答复）；who=host 看主持自己的，who=all 都看；state=done / dropped / all 看别的。只读。",
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename,
				"who":   map[string]any{"type": "string", "enum": []string{"user", "host", "all"}},
				"state": map[string]any{"type": "string", "enum": []string{"open", "done", "dropped", "all"}},
			}),
		},
		{
			Name:        SetActionTodoState,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：把一条待办标成完成（done）或重新打开（open）。给**用户的远程智能体**替用户用：只在用户明确说「这件做完了」时调，不要替用户猜；只能动等用户的待办。" +
				"本会话此刻的主持也可以调（它对自己的写入不会回推给自己）。写入方不是主持时，云鸢会把「用户标了完成：条目原文」送给主持。" +
				"必须带 expectedVersion（取自 list_action_todos），旧了得到 conflict；必须带 idempotencyKey，同键同参重发回原结果、不重复通知。",
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename,
				"todoId": map[string]any{"type": "integer", "minimum": 1}, "state": map[string]any{"type": "string", "enum": []string{"done", "open"}},
				"expectedVersion": map[string]any{"type": "integer", "minimum": 1}, "idempotencyKey": str(80),
			}, "todoId", "state", "expectedVersion", "idempotencyKey"),
		},
		{
			Name:        ReplyActionTodo,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：替用户给主持回一句话（挂在某条等用户的待办下）：用户口述的话照实转述，不要自己编。回复随提醒送到主持（标明是智能体替用户说的），送达后状态变为已送到主持。这不代替答复待办挂的那张决策卡。" +
				"主持对话调用得到 not_for_host（主持没必要回自己的待办）；成员得到 not_action_host。text ≤ 2000 字，含密钥形态的内容拒收。必须带 idempotencyKey。",
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename,
				"todoId": map[string]any{"type": "integer", "minimum": 1}, "text": str(8000), "idempotencyKey": str(80),
			}, "todoId", "text", "idempotencyKey"),
		},
		{
			Name:        ProposeActionCriteriaChange,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：申请修改达成条件本身（增、删、改名称或口径、调排序）。**这个会话此刻的主持**，或**用户的远程智能体**（替用户提，按账号级处理，不受机器范围约束）能调；成员把建议写进自己的报告交给主持。任何智能体都不能直接改条件本身。" +
				"申请不会直接生效：它出现在用户的「等你决定」里，用户同意才一次应用全部改动；不同意、撤下或到期（7 天）都不改。这个工具没有任何参数能自己宣布「已确认」。" +
				"changes 里每条是 op（add 新增：title 必填，detail 可选 / edit 改名称或口径：id 必填 / remove 删除：id 必填 / reorder 只调排序：id 与 sortOrder），一次最多 30 条；reason 写清为什么要改（用户会看到，≤ 500 字）。" +
				agenttext.T(agenttext.ZH, "dossier.tool.criteria_change_result", nil) +
				"结论分三种：用户同意（改动已全部生效）、用户没同意（条件保持不变，附用户的话）、条件在你申请之后被用户改过（一条都没应用，请读最新的条件再重新申请，stale）。" +
				"每个会话同时最多 3 条在等的申请；必须带 idempotencyKey，同键同参重发回原结果、不重复申请。",
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename,
				"changes": map[string]any{"type": "array", "minItems": 1, "maxItems": 30, "items": obj(map[string]any{
					"op":        map[string]any{"type": "string", "enum": []string{"add", "edit", "remove", "reorder"}},
					"id":        described(str(32), "条件编号（c_…），取自 get_action_resume_pack；add 不给。"),
					"title":     described(str(480), "名称（≤ 120 字）。"),
					"detail":    described(str(4000), "口径（≤ 1000 字）。"),
					"sortOrder": map[string]any{"type": "integer", "minimum": -100000, "maximum": 100000},
				}, "op")},
				"reason":         described(str(2000), "为什么要改，≤ 500 字，用户在确认卡上看到。"),
				"idempotencyKey": described(str(80), "幂等键：同一次申请重试时用同一个值。"),
			}, "changes", "reason", "idempotencyKey"),
		},
		{
			Name:        AddActionDependency,
			Annotations: Mutating(),
			Description: coreText("tool.add_action_dependency.desc"),
			InputSchema: obj(map[string]any{
				"actionId": actionID, "codename": codename,
				"dependsOn": obj(map[string]any{
					"kind":           map[string]any{"type": "string", "enum": []string{"action", "milestone", "criterion"}},
					"actionId":       described(str(64), "`kind=action`：被等的会话编号，与 codename 二选一。"),
					"codename":       described(str(60), "`kind=action`：被等的会话代号，与 actionId 二选一。"),
					"robinProjectId": described(str(160), agenttext.T(agenttext.ZH, "eco.dependency.project_id", nil)),
					"milestoneId":    described(str(160), agenttext.T(agenttext.ZH, "eco.dependency.milestone_id", nil)),
					"criterionCode":  described(str(64), "kind=criterion：判据编号，如 C20。"),
				}, "kind"),
			}, "dependsOn"),
		},
		{
			Name:        RemoveActionDependency,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：去掉草稿的一个依赖（dependencyId 取自 list_action_dependencies）。不存在得到 dependency_not_found。只有草稿能改依赖。去掉依赖就是放宽启动条件：只在用户明确说「这个不用等了」或依赖已经不存在（被等的会话 / 里程碑没了）时才去掉，不要为了让启动通过而去掉。",
			InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "dependencyId": described(str(40), "依赖编号（dp_…），取自 list_action_dependencies。")}, "dependencyId"),
		},
		{
			Name:        ListActionDependencies,
			Annotations: ReadOnly(),
			Description: coreText("tool.list_action_dependencies.desc"),
			InputSchema: ref(),
		},
		{Name: BindActionProject, Annotations: Mutating(), Description: coreText("tool.bind_action_project.desc") + "\n\n" + coreText("tool.consent.flow"), InputSchema: obj(map[string]any{
			"actionId": actionID, "codename": codename, "expectedRevision": map[string]any{"type": "integer", "minimum": 0}, "confirmationToken": token,
			"binding": actionBindingSchema(), "includeAllCriteria": map[string]any{"type": "boolean", "description": "绑定时把全部绑定里程碑的当前判据引用加入条件，不复制状态。"},
			"include": include("binding", "criteria", "criterionRefs"),
		})},
		{Name: UnbindActionProject, Annotations: Mutating(), Description: "会话（工具里叫 action）：按本次触及的对象核对。删除会话的一个项目绑定。默认回执只给本次移除的项目、最新版本号与引用总数；要当前完整绑定传 include:[\"binding\"]，要引用判据全文传 include:[\"criteria\"]。先读取修订号；已定稿的目标需要预览与本人确认。" + "\n\n" + coreText("tool.consent.flow"), InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "expectedRevision": map[string]any{"type": "integer", "minimum": 0}, "robinProjectId": str(160), "confirmationToken": token, "include": include("binding", "criteria", "criterionRefs")})},
		{Name: AddActionCriteriaRefs, Annotations: Mutating(), Description: coreText("tool.add_action_criteria_refs.desc") + "\n\n" + coreText("lane.coverage.description") + "\n\n" + coreText("tool.consent.flow"), InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "expectedRevision": map[string]any{"type": "integer", "minimum": 0}, "projectId": str(160), "milestoneId": str(160), "codes": map[string]any{"type": "array", "maxItems": 10000, "items": str(64)}, "all": map[string]any{"type": "boolean"}, "confirmationToken": token, "include": include("criteria", "criterionRefs")})},
		{Name: RemoveActionCriterionRef, Annotations: Mutating(), Description: coreText("tool.remove_action_criterion_ref.desc") + "\n\n" + coreText("tool.consent.flow"), InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "expectedRevision": map[string]any{"type": "integer", "minimum": 0}, "projectId": str(160), "milestoneId": str(160), "code": str(64), "confirmationToken": token, "include": include("criteria", "criterionRefs")})},
		{Name: ListActionProjects, Annotations: ReadOnly(), Description: "会话（工具里叫 action）：列出会话关联的项目和关联依据。每个项目带 basis.kind：manual 是人或主持绑定的；milestone 是派出成员时 relay 发现这个成员覆盖了它的里程碑而自动关联的（basis.laneKey 是哪个成员）；workspace 是这个成员的工作目录对应账号登记过的仓库而自动关联的（basis 里有 laneKey、machineId、path、repo）。unlinkedProjects 是被取消过关联的项目，自动关联不会再把它们加回来；用 bind_action_project 重新绑定才解除。关联错了用 unbind_action_project 取消。只读，与网页「项目」页签同一份。" + coreText("tool.list_action_projects.tail"), InputSchema: ref()},
		{Name: RetriageIntake, Annotations: Mutating(), Description: agenttext.T(agenttext.ZH, "intake_reopen.tool", nil), InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "intakeId": str(64), "expectedVersion": map[string]any{"type": "integer", "minimum": 1}, "triage": obj(map[string]any{"state": str(32), "laneKey": str(64), "planItemId": str(160), "robinProjectId": str(160), "milestoneId": str(160), "mergedInto": str(160), "reason": str(2000), "decisionId": str(160)}, "state"), "lane": obj(map[string]any{"laneKey": str(64), "title": str(400), "briefDoc": str(255), "agent": str(64), "model": str(80), "effort": str(40), "machineId": str(160), "workspace": str(1000), "tier": TierSchema(), "covers": LaneContractSchema()["properties"].(map[string]any)["covers"], "dependsOn": LaneContractSchema()["properties"].(map[string]any)["dependsOn"]}, "laneKey", "title", "briefDoc", "covers"), "reason": str(500), "decisionId": str(160), "idempotencyKey": str(80)}, "intakeId", "expectedVersion", "triage", "reason", "idempotencyKey")},
		{Name: DispatchLane, Annotations: Mutating(), Description: coreText("tool.dispatch_lane.order") + "\n\n" + coreTextWith("tool.dispatch_lane.example", DossierPathParams()) + "\n\n" + agenttext.T(agenttext.ZH, "dispatch.tool.peak_hours", nil) + coreText("tool.dispatch_lane.details") + ActionContractInstructions(), InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "laneKey": str(64), "agent": str(64), "model": str(80), "effort": str(40), "machineId": str(160), "workspace": str(1000), "tier": TierSchema(), "idempotencyKey": str(80), "overrideReason": str(2000), "permissionMode": permissionModeSchema()}, "laneKey", "idempotencyKey")},
		{Name: ListActionSync, Annotations: ReadOnly(), Description: coreText("tool.list_action_sync.desc"), InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "after": str(64), "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}})},
		{Name: RetryActionSync, Annotations: Mutating(), Description: coreText("tool.retry_action_sync.desc"), InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "syncId": str(64), "expectedGeneration": map[string]any{"type": "integer", "minimum": 1}}, "syncId", "expectedGeneration")},
		{Name: ListActionFiles, Annotations: ReadOnly(), Description: "会话（工具里叫 action）：列出会话档案里的文件（文本和二进制），每路径最新版本、无正文。after 用上页 nextAfter，limit 默认50、最多100。link 是固定版本的 kite-action:// 档案引用；downloadPath 是登录态下的下载接口。上传用 put_action_doc（localPath），读取用 read_action_doc。", InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "after": str(255), "dir": described(str(255), agenttext.T(agenttext.ZH, "action.files.dir_param", nil)), "kinds": described(str(255), agenttext.T(agenttext.ZH, "action.files.kinds_param", nil)), "prefix": described(str(255), "只列路径以此前缀开头的文件，先筛选再分页。"), "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}})},
		{Name: ListActionDocVersions, Annotations: ReadOnly(), Description: coreText("tool.list_action_doc_versions.desc"), InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "path": described(str(255), coreText("tool.list_action_doc_versions.path")), "before": described(map[string]any{"type": "integer", "minimum": 1}, coreText("tool.list_action_doc_versions.before")), "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}}, "path")},
		{Name: ListActionLog, Annotations: ReadOnly(), Description: "会话（工具里叫 action）：读取会话的运行记录（主持每做一个裁定、派出、审查、合入留下的条目），旧的在前、新的在后，每条有编号、时刻、类别和正文。续接包里的运行记录只带最近几条、正文也可能被截短，要读更早的或完整正文用它。不带 after 取最新的一页，返回里 earlier=true 表示前面还有更早的；要往前读，就从 after=0 起逐页翻，每页带上一页返回的 nextAfter，直到不再返回 nextAfter。limit 默认 30、最多 100。只读。", InputSchema: obj(map[string]any{"actionId": actionID, "codename": codename, "after": described(map[string]any{"type": "integer", "minimum": 0}, "游标：返回编号大于它的记录。0 = 从最早一条起；不给 = 取最新的一页。往后翻时用上一页返回的 nextAfter。"), "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}})},
	}...)
	corrections := map[string]string{
		RecordIntake: "dossier_correction.record_intake", AppendActionLog: "dossier_correction.append_log", DecideSubmission: "dossier_correction.decide_submission", DispatchLane: "dossier_correction.dispatch", UpdateActionCriteriaStatus: "dossier_correction.criterion", RequestActionCriterionDrop: "dossier_correction.drop",
	}
	for i := range tools {
		if key := corrections[tools[i].Name]; key != "" {
			tools[i].Description += " " + agenttext.T(agenttext.ZH, key, nil)
		}
	}
	return ArgumentTools(append(tools, StorageTools()...))
}

// ActionInsightTools 是独立的只读行动洞察列表工具：只接用户会话 / direct MCP 与应用权限桥，
// 绝不并入 DossierTools 或 LoopTools(true)，避免暴露给远程凭据面。
func ActionInsightTools() []Tool {
	return []Tool{{
		Name:        ListActionInsights,
		Annotations: ReadOnly(),
		Description: agenttext.T(agenttext.ZH, "tool.list_action_insights.desc", nil),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"state": map[string]any{"type": "string", "enum": []string{"ended", "open"}, "description": agenttext.T(agenttext.ZH, "tool.list_action_insights.state", nil)},
				"kind":  map[string]any{"type": "string", "enum": []string{"codename"}, "description": agenttext.T(agenttext.ZH, "tool.list_action_insights.kind", nil)},
				"after": map[string]any{"type": "string", "maxLength": 1024, "description": agenttext.T(agenttext.ZH, "tool.list_action_insights.after", nil)},
				"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "description": agenttext.T(agenttext.ZH, "tool.list_action_insights.limit", nil)},
			},
			"required":             []string{},
			"additionalProperties": false,
		},
	}}
}

// LaneSchema 是 start_session 的 lane 参数：派出的任务对话挂到代号行动的哪一路。
func LaneSchema() map[string]any {
	return map[string]any{"type": "string", "maxLength": 64,
		"description": "仅有代号的会话的主持用：这次派出的对话归到会话中的哪个成员（工具里叫 lane；稳定名字，如 J3）。"}
}

func actionBindingSchema() map[string]any {
	str := func(n int) map[string]any { return map[string]any{"type": "string", "maxLength": n} }
	obj := func(props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}

	return obj(map[string]any{"projects": map[string]any{"type": "array", "maxItems": 30, "items": obj(map[string]any{"robinProjectId": str(160), "milestoneIds": map[string]any{"type": "array", "minItems": 1, "maxItems": 30, "items": str(160)}, "deerlightProjectId": str(160), "flickerProject": str(160)}, "robinProjectId", "milestoneIds")}}, "projects")
}

func actionCriterionRefSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"projectId", "milestoneId", "code"}, "properties": map[string]any{"projectId": map[string]any{"type": "string", "maxLength": 160}, "milestoneId": map[string]any{"type": "string", "maxLength": 160}, "code": map[string]any{"type": "string", "maxLength": 64}}}
}
