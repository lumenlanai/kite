package sessiontools

// 项目页（汇流 PJ）对应的智能体工具：与网页 /v1/projects* 读同一份，只读。
// 定义放在这里是因为会话内本地 MCP（daemon）也要列出它们：新会话里的智能体绑定行动要先查到项目与里程碑编号，
// 不该靠读别的行动的绑定去猜。调用都转给 relay，由 relay 用用户自己的项目管理应用 / 验收应用连接去读。
const (
	ListProjects = "kite_list_projects"
	GetProject   = "kite_get_project"
)

// ProjectTools 是项目页对应的两件只读工具（远程凭据与会话内本地 MCP 同一份定义；调用都由 relay 执行）。
func ProjectTools() []Tool {
	ro := &ToolAnnotations{ReadOnlyHint: true}
	return []Tool{
		{
			Annotations: ro, Name: ListProjects,
			Description: coreText("tool.list_projects.desc"),
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		},
		{
			Annotations: ro, Name: GetProject,
			Description: coreText("tool.get_project.desc"),
			InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{"projectId": map[string]any{"type": "string"}, "milestoneId": map[string]any{"type": "string"}},
				"required": []string{"projectId"}, "additionalProperties": false,
			},
		},
	}
}
