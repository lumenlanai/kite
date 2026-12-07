package sessiontools

import (
	"context"
	"encoding/json"

	"github.com/lumenlanai/kite/mcptools/argcheck"
)

// McpTool describes a tool offered by the daemon's local MCP transport.
type McpTool struct {
	Name string `json:"name"`
	// Annotations 是服务端写死的读写声明；从共享定义转成本地工具时必须原样带上，丢了就等于没声明。
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
	Description string           `json:"description"`
	InputSchema map[string]any   `json:"inputSchema"`
	// OutputSchema 声明结构化结果的形状（MCP 2025-06-18）。目前只有 ask_to_show 声明：它的结局分支多，
	// 智能体要凭 outcome 决定下一步，不该去解析人话。
	OutputSchema map[string]any `json:"outputSchema,omitempty"`
}

func (t McpTool) MarshalJSON() ([]byte, error) {
	type public McpTool
	out := public(t)
	out.InputSchema = argcheck.PublicSchema(ArgumentSchema(t.Name, t.InputSchema))
	return json.Marshal(out)
}

type ToolContent struct {
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
}

type ToolResult struct {
	Content []ToolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
	// StructuredContent 是与 OutputSchema 对应的结构化结果；声明了 outputSchema 的工具必须给，且文本块里另附一份同值 JSON，
	// 不认 structuredContent 的客户端也拿得到。
	StructuredContent any             `json:"structuredContent,omitempty"`
	Meta              json.RawMessage `json:"_meta,omitempty"`
}

type ToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// TextResult makes a single text block for a tools/call response.
func TextResult(text string, isErr bool) ToolResult {
	return ToolResult{Content: []ToolContent{{Type: "text", Text: text}}, IsError: isErr}
}

const (
	ToolActionRequestDecision = "kite_request_decision"
	ToolActionSubmitReport    = "kite_submit_work_report"
	ToolCheckWorkspace        = "kite_check_workspace"
	ToolListMachines          = "kite_list_machines"
	ToolLookupWorkspace       = LookupWorkspace
	ToolMemoryForget          = "kite_forget_memory"
	ToolMemoryOverview        = "kite_get_memory_overview"
	ToolMemorySearch          = "kite_search_memory"
	ToolMemoryUpdate          = "kite_update_memory"
	ToolMemoryWrite           = "kite_write_memory"
)

type toolProfileKey struct{}

// WithMCPToolProfile sets the tool profile that the daemon has bound to this connection.
func WithMCPToolProfile(ctx context.Context, profile string) context.Context {
	if profile == "" {
		return ctx
	}
	return context.WithValue(ctx, toolProfileKey{}, profile)
}

// McpToolProfileFrom returns the profile bound to the connection in ctx.
func McpToolProfileFrom(ctx context.Context) string {
	profile, _ := ctx.Value(toolProfileKey{}).(string)
	return profile
}
