package sessiontools

import "fmt"

// 记忆三件写工具的单一来源：定义、上限与描述都在这里。
// 会话内本地 MCP（daemon）和远程凭据面（relay）从这里取同一份 schema，校验用的也是同一组常量，
// 描述里写的数字不会和校验走样。

const (
	MemoryWrite       = "kite_write_memory"
	MemoryUpdate      = "kite_update_memory"
	MemoryForget      = "kite_forget_memory"
	TeamProposeMemory = "kite_team_propose_memory"
)

// 记忆各字段的上限，单位都是字符（rune）。
const (
	MemoryContentMaxRunes = 2000
	MemoryTitleMaxRunes   = 160
	MemoryPurposeMaxRunes = 240
	MemoryFolderMaxRunes  = 240
	MemoryFolderMaxDepth  = 8
	MemorySceneMaxRunes   = 64
	MemoryTagsMax         = 16
	MemoryTagMaxRunes     = 64
	MemoryEvidenceMax     = 32
	TeamNormMaxRunes      = 16000
	TeamPinnedMax         = 10
	TeamNormsInUseMax     = 50
	TeamNotesInUseMax     = 500
	TeamProposalsOpenMax  = 20
)

// MemoryLimitsText 是各字段上限的一句话，同时写进工具描述和 Skill 的 memory 段。
func MemoryLimitsText() string {
	return fmt.Sprintf("正文最多 %d 字符（约 4–6 KB 中文），超了会回 memory_content_too_long 并给出上限和当前长度，该拆成两条或删掉过程性的内容；"+
		"library 里标题最多 %d 字符、用途 %d、目录 %d 且最多 %d 级、场景 %d、标签最多 %d 个且每个 %d 字符。",
		MemoryContentMaxRunes, MemoryTitleMaxRunes, MemoryPurposeMaxRunes, MemoryFolderMaxRunes, MemoryFolderMaxDepth,
		MemorySceneMaxRunes, MemoryTagsMax, MemoryTagMaxRunes)
}

// IsMemoryTool 判断这个名字是不是记忆层工具（含只读的查与概览）。名字一律是正名。
func IsMemoryTool(name string) bool {
	switch name {
	case MemoryWrite, MemoryUpdate, MemoryForget, MemorySearch, MemoryOverview,
		"kite_check_workspace", "kite_lookup_workspace", "kite_list_workspaces", "kite_remember_workspace",
		"kite_list_archives", "kite_search_archives", "kite_read_archive", "kite_mark_archive_digested":
		return true
	}
	return false
}

// 记忆层的只读工具名（定义在 relay 侧，名字在这里登记以便分流）。
const (
	MemorySearch   = "kite_search_memory"
	MemoryOverview = "kite_get_memory_overview"
)

// MemoryTools 返回 write / forget / update 三件工具。
//
// attended=true 是有人在看的会话里的本地 MCP，写入和改写可以带 evidence（哪次会话、哪个行动）；
// attended=false 是远程凭据面，依据由服务端按凭据记录，write 没有 evidence 参数。
// 两处唯一的差别就是 write 的 evidence，其余字节相同。
func MemoryTools(attended bool) []Tool {
	text := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	category := map[string]any{"type": "string", "enum": []string{"alias", "pairing", "habit", "portrait"}}
	evidence := memoryEvidenceSchema()

	writeProps := map[string]any{
		"library":   memoryLibrarySchema(false),
		"category":  category,
		"content":   text(fmt.Sprintf("记忆正文，最多 %d 字符。", MemoryContentMaxRunes)),
		"projectId": map[string]any{"type": "string"},
	}
	writeDesc := "记一条上下文记忆，必须带上依据（哪次对话或会话）。没有依据的判断不要写；用户没开这一层时写入不生效，会如实回报。"
	if attended {
		writeProps["evidence"] = evidence
	} else {
		writeDesc = "记一条上下文记忆。依据由云鸢按这把凭据记录，不用也不能自己填。用户没开这一层时写入不生效，会如实回报。"
	}
	writeDesc += MemoryLimitsText()

	updateProps := map[string]any{
		"id":      text("要改的那条记忆（取自 search_memory）。"),
		"content": text(fmt.Sprintf("改成什么，最多 %d 字符。不填 = 不动内容。", MemoryContentMaxRunes)),
		"category": map[string]any{
			"type": "string", "enum": []string{"alias", "pairing", "habit", "portrait"},
			"description": "改归类。不填 = 不动。",
		},
		"projectId": map[string]any{
			"type": "string", "description": "改挂到哪个项目下；给空串 = 从项目上摘下来。",
		},
		"state": map[string]any{
			"type": "string", "enum": []string{"active", "disabled"},
			"description": "停用或重新启用这一条。",
		},
		"library": memoryLibrarySchema(true),
		"expectedLibraryVersion": map[string]any{
			"type": "integer", "minimum": 0,
			"description": "你读到这条记忆时的 libraryVersion。可以不填：不填时云鸢按它这次读到的那一版核对，期间被别人改过会回 memory_conflict。只有 removeEvidence 必须带。",
		},
		"removeEvidence": memoryRemoveEvidenceSchema(),
		"evidence":       evidence,
	}
	updateDesc := "改一条已有的记忆：内容写错了、说法过时了、该挂到另一个项目下、目录或标签要调整。" +
		"**要改就改这一条，不要删了重记**——删了重记会丢掉它是什么时候记下的、当初凭什么记下，" +
		"而那正是判断这条还作不作数的依据。用户推翻或改写旧说法时，改内容并删掉支撑旧说法的依据；仍成立的依据保留。" +
		"过时或被推翻的依据删掉，整条过时就删条目，不让互相矛盾的说法留在记忆里。" +
		"可以只改内容，也可以只改 library 里的某几项（只给要改的键，其余不动），还可以顺带补一条新的依据。" +
		"用户没开这一层时改不进去，会如实回报。" + MemoryLimitsText()

	return []Tool{
		{Name: MemoryWrite, Annotations: Mutating(), Description: writeDesc, InputSchema: memoryObject(writeProps, []string{"category", "content"})},
		{
			Name: MemoryForget, Annotations: Mutating(),
			Description: "停用或删掉一条记忆。默认是停用——用户往往只是这次不想要，不是这条写错了。整条过时用 mode=delete 删除；能改对的优先改对。",
			InputSchema: memoryObject(map[string]any{
				"id":   map[string]any{"type": "string"},
				"mode": map[string]any{"type": "string", "enum": []string{"disable", "delete"}},
			}, []string{"id"}),
		},
		{Name: MemoryUpdate, Annotations: Mutating(), Description: updateDesc, InputSchema: memoryObject(updateProps, []string{"id"})},
	}
}

func MemoryObject(props map[string]any, required []string) map[string]any {
	return memoryObject(props, required)
}

func memoryObject(props map[string]any, required []string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

func MemoryLibrarySchema(update bool) map[string]any {
	return memoryLibrarySchema(update)
}

// memoryLibrarySchema 是 library 对象。update=true 时说明「只改给出的键」。
func memoryLibrarySchema(update bool) map[string]any {
	text := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	date := func(desc string) map[string]any {
		if update {
			desc += "给 null = 清空。"
		}
		return map[string]any{"type": []string{"string", "null"}, "description": desc}
	}
	tagsDesc := fmt.Sprintf("标签，最多 %d 个，每个最多 %d 字符。", MemoryTagsMax, MemoryTagMaxRunes)
	desc := "这条记忆放在哪、做什么用。新建时没给的项取默认（目录 inbox、场景 unclassified、类型 note）。"
	if update {
		tagsDesc += "给空数组 = 清空标签。"
		desc = "只给要改的键，没给的保持原样。目录、场景、标题、用途、标签、类型、到期与复核日期都可以单独改，不必连正文一起传。"
	}
	return map[string]any{
		"type": "object", "additionalProperties": false, "description": desc,
		"properties": map[string]any{
			"purpose": text(fmt.Sprintf("这条记忆是干什么用的，最多 %d 字符。", MemoryPurposeMaxRunes)),
			"title":   text(fmt.Sprintf("标题，最多 %d 字符。", MemoryTitleMaxRunes)),
			"folder": text(fmt.Sprintf("目录路径，用 / 分级，最多 %d 级，整串最多 %d 字符；每一级不能为空，也不能是 . 或 ..，不能含反斜杠。",
				MemoryFolderMaxDepth, MemoryFolderMaxRunes)),
			"scene": text(fmt.Sprintf("适用场景，最多 %d 字符。", MemorySceneMaxRunes)),
			"kind":  map[string]any{"type": "string", "enum": []string{"note", "project", "workspace"}},
			"tags": map[string]any{
				"type": "array", "items": map[string]any{"type": "string"}, "description": tagsDesc,
			},
			"expiresAt":   date("到期时间，RFC 3339（例如 2026-12-31T23:59:59Z）。"),
			"reviewAfter": date("该复核的时间，RFC 3339。"),
		},
	}
}

// memoryRemoveEvidenceSchema 用 search_memory 返回的顺序，序号取自本次更新之前。
func memoryRemoveEvidenceSchema() map[string]any {
	return map[string]any{
		"type": "array", "uniqueItems": true,
		"items":       map[string]any{"type": "integer", "minimum": 0},
		"description": "要删除的依据序号，从 0 开始，按 search_memory 返回的 evidence 顺序。必须同时传 expectedLibraryVersion（按序号删，得知道你看的是哪一份清单）；冲突后重新读取再决定。先删除，再追加 evidence；返回 removedEvidence 供核对。",
	}
}

func memoryEvidenceSchema() map[string]any {
	return map[string]any{
		"type": "array", "maxItems": MemoryEvidenceMax,
		"description": "依据（追加，不覆盖原有的）：哪次对话或会话让你做出这条判断。",
		"items": map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"kind":  map[string]any{"type": "string", "enum": []string{"session", "action"}},
				"id":    map[string]any{"type": "string"},
				"label": map[string]any{"type": "string"},
			},
			"required": []string{"kind", "id"},
		},
	}
}
