package wire

import "encoding/json"

const (
	// Action tool calls originate from the local session-bound MCP bridge. Relay resolves the
	// authenticated origin machine and durable session binding; daemon-supplied project ids are
	// never accepted as authority.
	TypeActionToolRequest  Type = "action.tool.request"
	TypeActionToolResponse Type = "action.tool.response"
)

const (
	ActionToolStatusOK     = "ok"
	ActionToolStatusDenied = "denied"
	ActionToolStatusError  = "error"
)

type ActionToolRequest struct {
	ReqID     string          `json:"reqId"`
	SessionID string          `json:"sessionId"`
	Method    string          `json:"method"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type ActionToolResponse struct {
	ReqID     string          `json:"reqId"`
	SessionID string          `json:"sessionId"`
	Status    string          `json:"status"`
	Data      json.RawMessage `json:"data,omitempty"`
	ErrorCode string          `json:"errorCode,omitempty"`
	Message   string          `json:"message,omitempty"`
	Detail    json.RawMessage `json:"detail,omitempty"`
	Meta      json.RawMessage `json:"meta,omitempty"`
}

const (
	TypeActionWorkspaceResolveRequest  Type = "action.workspace.resolve.request"
	TypeActionWorkspaceResolveResponse Type = "action.workspace.resolve.response"
)

type ActionWorkspaceResolveRequest struct {
	ReqID           string           `json:"reqId"`
	Workspace       string           `json:"workspace"`
	GitRef          string           `json:"gitRef,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

type ActionWorkspaceResolveResponse struct {
	ReqID              string `json:"reqId"`
	CanonicalWorkspace string `json:"canonicalWorkspace,omitempty"`
	CanonicalGitRef    string `json:"canonicalGitRef,omitempty"`
	RepoFingerprint    string `json:"repoFingerprint,omitempty"`
	ErrorCode          string `json:"errorCode,omitempty"`
	Message            string `json:"message,omitempty"`
}

// ── 一次性调用的工具面─────────────────────────────────────

// ToolProfileLead 是领队那一套**只读查询**工具：机群、平台、目录在不在、项目记在哪儿。
//
// 它是 RemoteAgentRequest.ToolProfile 的取值，也是 MCP 桥 hello 里的 toolProfile。
const ToolProfileLead = "lead"

// ToolProfileMemory 是记忆整理那一套工具：
// 记忆三层——事实层（工作区）、上下文层（四类记忆）、归档层（上下文层的原始来源）。
//
// 🔴 它必须存在，否则提炼那条链是断的：提示词里写着「正文自己去 read_archive 取」，
// 而那次调用根本没挂任何工具面——模型会去找一个不存在的东西，然后把找不到当成失败。
// 提示词与进程里的工具面是同一件事的两半，不许只改一半。
const ToolProfileMemory = "memory"
const ToolProfileBot = "bot"

// ToolProfileWorker 是**无人值守执行体**那一套。
//
// 无人值守执行体需要少量只读工具来理解工单。
// 工单可能要求读取项目管理应用中的项目和文档应用中的原文，
// 或记录 documentId@version。因此执行体需要只读查询工具。
// request_review 让它在遇到阻塞时可以请求用户决定。
//
// 给它什么：提问通道（这是第一位的）、工作区在哪、记忆里的只读两件。
// 不给什么：**一件派活的都没有**——remote_agent / remote_shell / start_action 一概不给。
// 「relay 是唯一派发者」这条边界，执行体和领队一样绕不过。
const ToolProfileWorker = "worker"

// AllToolProfiles 是**全部**一次性调用的工具档。
//
// 🔴 它存在的理由是让回归遍历得到它：一条断言如果写死了「lead / worker /
// memory 三档」，新增第四档时它照样全绿——而新增一档恰恰是「指引提到了这一档没有的工具」
// 因此回归测试必须覆盖所有可连接的工具档。
//
// 新增一档时必须加进这里，否则 ValidToolProfile 认不出它；而加进来之后，
// 「指引里提到的每一个工具都在该档的白名单里」那条断言自动覆盖它。
func AllToolProfiles() []string {
	return []string{ToolProfileBot, ToolProfileLead, ToolProfileMemory, ToolProfileWorker}
}

// ValidToolProfile 报告这是不是一个认得出的工具档。空 = 不挂工具面（既有默认）。
func ValidToolProfile(profile string) bool {
	for _, known := range AllToolProfiles() {
		if profile == known {
			return true
		}
	}
	return false
}

// headlessToolProfileVendors 是**一次性调用**里挂得上云鸢工具面的家。
//
// 🔴 这张表是 relay 与 daemon 的共识，所以放在 wire：relay 据它决定提示词里要不要提工具，
// daemon 据它决定要不要往 argv 里注入。两边各写一张的下场是「提示词让它用工具、
// 进程里根本没有工具」——领队会去找一个不存在的东西，然后把找不到当成失败写进输出。
//
// 只登记**真机核实过**的家（2026-08-23，本机）：
//   - claude-code 2.1.241：`--mcp-config <file>` + `--permission-mode auto`，工具调用成功。
//   - codex-cli 0.145.0：`-c mcp_servers.<name>.*`（必须在 exec 子命令之前）+ `-s read-only`，
//     工具调用成功。
//
// 其余各家一律不挂——不是「暂不支持」这种研发话术，是**没有核实过的写法不许进表**。
var headlessToolProfileVendors = map[string]bool{
	"claude-code": true,
	"codex":       true,
}

// HeadlessToolsSupported 报告这一家的一次性调用挂不挂得上工具面。
func HeadlessToolsSupported(vendor string) bool {
	return headlessToolProfileVendors[VendorOf(vendor)]
}

// headlessModelVendors 是一次性调用里**指定得了模型**的家。
//
// 🔴 与工具面那张表同一个理由放在 wire：daemon 据它往 argv 里放 `--model`，
// relay 据它决定要不要给领队列出「这一步还能换成什么模型」。两边各写一张的下场，
// 2026-09-03 在生产上完整演了一遍——daemon 那侧 opencode 没有写法、一个参数都不传，
// relay 这侧照样把档案里的默认模型写进工单与界面，还列了 8 个「可换模型」：
// 用户看到的模型、成本与「谁做的」全是错的，而换哪一个都不会生效。
//
// 只登记**真机核实过**的家（写法与核实记录见 daemon 的 headless_spec.go，
// 那里有一条守卫用例盯着两张表逐字一致）。
var headlessModelVendors = map[string]bool{
	"claude-code": true,
	"codex":       true,
	"codebuddy":   true,
	"copilot":     true,
	"opencode":    true,
	"grok":        true,
}

// HeadlessModelSupported 报告这一家的一次性调用能不能指定模型。
func HeadlessModelSupported(vendor string) bool {
	return headlessModelVendors[VendorOf(vendor)]
}
