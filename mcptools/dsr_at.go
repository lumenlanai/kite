package sessiontools

const (
	ATStageAttachment  = "kite_stage_attachment"
	ATUploadAttachment = "kite_upload_session_attachment"
)

func dsrATTools(bool) []Tool { return nil }

// ATAttachmentTools are available only on a session machine with a workspace.
func ATAttachmentTools(writes bool) []Tool {
	if !writes {
		return nil
	}
	source := map[string]any{"type": "string", "description": "本机工作区内文件路径"}
	target := map[string]any{"type": "string", "description": "要接收附件的对话编号"}
	schema := func(properties map[string]any, required []string) map[string]any {
		return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
	}
	return []Tool{
		{Name: ATStageAttachment, Description: "暂存本机文件，取得新对话首条消息可用的附件编号。", Annotations: Mutating(), InputSchema: schema(map[string]any{"sourcePath": source}, []string{"sourcePath"})},
		{Name: ATUploadAttachment, Description: "把本机文件作为附件送到指定对话（工具里叫 session）。", Annotations: Mutating(), InputSchema: schema(map[string]any{"sourcePath": source, "sessionId": target}, []string{"sourcePath", "sessionId"})},
	}
}
func dsrATSkill() []SkillSection {
	return []SkillSection{{ID: "attachments", Title: "附件", Body: coreText("runtime.skill.attachments")}}
}

func atStartTool(t *Tool) {
	if t.Name != Start {
		return
	}
	if props, ok := t.InputSchema["properties"].(map[string]any); ok {
		props["attachments"] = map[string]any{"type": "array", "maxItems": 10, "items": map[string]any{"type": "string"}, "description": "暂存附件的编号。"}
	}
}
