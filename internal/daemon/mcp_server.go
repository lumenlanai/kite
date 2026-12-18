package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/secretguard"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// mcp_server.go —— daemon 内嵌的 **kite MCP server**。
//
// 给本机运行的编码 agent（如 claude / codex / opencode / kimi 真 TUI）一个能触发**跨机委派**的原生工具面：
// 三工具 list_machines / run_remote_shell / run_remote_agent，经本地 stdio 桥（mcp-stdio 子命令）
// 打进运行中的 daemon（本机 unix socket），路由到的发起方 RemoteList / RemoteExec / RemoteAgent
// 经 relaylink 上行。**MCP 层不自证身份**——relay 以连接登记身份定 originActor，本层只是同进程
// 的一层薄工具封装，绝不注入 key、绝不触公网入站口（socket 只在本机、仅本用户可连）。
//
// 传输是最小手写 stdio JSON-RPC（零新依赖）：initialize / tools/list / tools/call over newline-delimited
// JSON。核心 handleMessage 与传输解耦，便于单测直接钉死协议行为。

// mcpProtocolVersion 是 daemon MCP server 声明的协议版本（与主流 MCP 客户端握手）。
const mcpProtocolVersion = "2024-11-05"

// remoteDelegate 抽象跨机委派发起方（RelayLink 实现之），供 MCP server 路由工具，便于单测注入桩。
type remoteDelegate interface {
	RemoteList(ctx context.Context) (wire.RemoteListResponse, error)
	RemoteExec(ctx context.Context, target, command, workdir string, timeout time.Duration) (wire.RemoteExecResponse, error)
	RemoteAgent(ctx context.Context, target, prompt, agent, workdir string) (wire.RemoteAgentResponse, error)
	// RequestAttach 主动请求接入某自有机：relay 生成待审批请求，用户批准后装 grant 自动放行。
	RequestAttach(ctx context.Context, target, mode, kind, root, agent, reason string) (wire.AttachRequestResult, error)
	// RequestReview 发起评审并**阻塞等待**用户答复：relay 落 pending + 推送真用户，
	// 答复回流即返回；超时返回 error（诚实报超时，绝不默认放行，红线 G1）。
	RequestReview(ctx context.Context, req wire.ReviewRequest) (wire.ReviewAnswer, error)
	// RemotePutFile 跨机写文件：内容经会话作用域 OSS 预签名通道上行，
	// 目标机沙箱落盘——大内容不进 relay / 不进终端字节流（治 base64 内联撑爆渲染的根）。
	// 注意这条的字节来自调用方（即模型的输出），所以它只适合现写的短文本；文件走下面那条。
	RemotePutFile(ctx context.Context, sessionID, target, path string, content []byte) (wire.RemoteFilePutResponse, error)
	// RemotePutFileFrom 跨机写文件，内容由 daemon 从**本机工作区内的文件**直接读盘：
	// 调用方只给两个路径，文件字节一个都不经过模型输出——二进制与大产物只有这条走得通。
	RemotePutFileFrom(ctx context.Context, sessionID, target, path, sourcePath string) (wire.RemoteFilePutResponse, int64, error)
	// RemoteReadFile 跨机读文件：目标机沙箱读 → OSS 中转 → 本机拉回内容。
	RemoteReadFile(ctx context.Context, sessionID, target, path string) ([]byte, wire.RemoteFileReadResponse, error)
	// RemoteReadFileTo 跨机读文件并原样落到**本机工作区内**某路径：内容不回给调用方，
	// 因此大文件与二进制能完整拿回来（内联那条路必须截断、二进制只能回摘要）。
	// 返回 (回投响应, 落盘绝对路径, 字节数, error)。
	RemoteReadFileTo(ctx context.Context, sessionID, target, path, destPath string) (wire.RemoteFileReadResponse, string, int64, error)
	// ActionCall enters the relay-owned action coordinator. SessionID comes from the local MCP
	// bridge binding; relay resolves project/role from durable state and rejects spoofed callers.
	ActionCall(ctx context.Context, sessionID, method string, arguments json.RawMessage) (wire.ActionToolResponse, error)
	// AskToShowDebugPage 替 agent 向用户转告「想让你看一眼这个端口的调试页」并等 relay 的回执
	// 开关由用户在控制台决定，智能体拿不到该地址。
	// 传输层错误（未连 / 超时）走 error；relay 的拒绝走 result.Status=rejected + Code。
	AskToShowDebugPage(ctx context.Context, sessionID string, req wire.DebugTunnelRequest) (wire.DebugTunnelRequestResult, error)
	// KeepServingPort 记下「这一次执行里这个端口上的服务，收尾被收割时留着」。
	// 纯本机登记，不经 relay；回的是记没记下、为什么没记下。
	KeepServingPort(sessionID string, port int) keepServingOutcome
}

type actionResultUploader interface {
	UploadActionResult(
		ctx context.Context,
		sessionID, workOrderID, schema, sha string,
		size int64,
		putURL string,
		data []byte,
	) error
}

// mcpServer 是 daemon 内嵌 MCP server 的协议核心（无传输 / 无 socket 状态，纯逻辑，便于单测）。
type mcpServer struct {
	del remoteDelegate
	log *zap.Logger
	// identities 是本机会话身份凭据表：hello 里自报的会话 id 必须在这里验过密钥才会绑定。
	// 永不为 nil——空表等于「没有任何会话能绑定」，是安全的默认。
	identities *mcpIdentityRegistry
	// plugins 是这条链接装配的插件（指引、记忆工具补丁与插件本地工具）；单测与未接 relay 时为 nil。
	plugins           *daemonPluginSet
	mcpServices       *mcpServiceState
	conversationTools *conversationToolState
	catalogMu         sync.Mutex
	catalogReads      map[catalogReadKey]chan struct{}
	fleet             fleetCache
	// relayIdentities 是 relay 对每条会话身份的最近一次回答（角色、语言、可选能力），catalogMu 保护。
	// MCP 握手只读它、不等它（F-MCP I1）；工具调用的闸门仍现问 relay。
	relayIdentities map[string]relayIdentity
	// hubTools 记住握手时算出的本地工具面，initialize 的指引与随后的 tools/list 共用一份（F-MCP R5）。
	hubToolsMu sync.Mutex
	hubTools   map[string]hubToolsMemo
}

func newMCPServer(del remoteDelegate, log *zap.Logger) *mcpServer {
	if log == nil {
		log = zap.NewNop()
	}
	server := &mcpServer{del: del, log: log, identities: newMCPIdentityRegistry(),
		mcpServices: &mcpServiceState{}, conversationTools: &conversationToolState{}}
	if link, ok := del.(*RelayLink); ok {
		server.mcpServices = &link.mcpServices
		server.conversationTools = &link.conversationTools
		refetch := func() {
			for _, sessionID := range server.identities.catalogSessions() {
				server.prefetchRemoteCatalog(sessionID)
			}
		}
		link.mcpServices.refetch.Store(&refetch)
		reread := server.prefetchRemoteCatalog
		link.mcpServices.reread.Store(&reread)
	}
	server.mcpServices.dropHubTools = server.dropHubTools
	server.mcpServices.onLastRelease = func(id string, relGen uint64) {
		server.dropHubTools(id)
		state := server.mcpServices
		state.mu.Lock()
		released := len(state.emitters[id]) == 0 && state.gens[id] == relGen
		state.mu.Unlock()
		if released {
			server.conversationTools.releaseSession(id, &state.changes)
		}
	}
	// The catalogs are read when a PTY or ACP session is issued its identity, before the
	// process starts, so the first tools/list usually finds them in the cache.
	server.identities.onSpawn = func(sessionID string) { server.prefetchRemoteCatalog(sessionID) }
	return server
}

// ── JSON-RPC 2.0 信封（over stdio，newline-delimited；响应单行、无内嵌换行，[MCP stdio transport]）──

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"` // 缺省 = 通知（无需响应）
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// JSON-RPC 标准错误码子集（协议层错误；工具执行错误不用这个，走 result.isError）。
const (
	rpcErrParse          = -32700
	rpcErrInvalidRequest = -32600
	rpcErrMethodNotFound = -32601
	rpcErrInvalidParams  = -32602
	rpcErrInternal       = -32603
)

// ── MCP 工具调用结果（tools/call 的 result）──
//
// 约定（MCP）：工具**执行**错误（如撞授权门 op_password_required / 未连 relay）走 result.isError=true 的
// 正常响应——让模型看得见错因、能转达用户；只有协议层错误（坏 method / 坏 params）才用 JSON-RPC error。

type toolContent = sessiontools.ToolContent

type toolResult = sessiontools.ToolResult

func textResult(text string, isErr bool) toolResult {
	return sessiontools.TextResult(text, isErr)
}

type toolCallParams = sessiontools.ToolCallParams

// handleMessage 处理一条入站 JSON-RPC 消息，返回应发回的响应字节（单行、无换行）+ 是否有响应
// （通知 / 已回投失败 → respond=false，调用方不写回）。ctx 用于 tools/call 的跨机调用超时 / 取消。
func (s *mcpServer) handleMessage(ctx context.Context, raw []byte) (resp []byte, respond bool) {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return s.encode(nil, nil, &rpcError{Code: rpcErrParse, Message: "parse error: " + err.Error()})
	}
	// 通知（无 id）或 notifications/* 方法：不回响应（MCP：initialized 等通知无响应）。
	isNotification := len(req.ID) == 0 || string(req.ID) == "null" || strings.HasPrefix(req.Method, "notifications/")

	switch req.Method {
	case "initialize":
		if isNotification {
			return nil, false
		}
		return s.encode(req.ID, s.initializeResult(ctx), nil)
	case "resources/list", "resources/templates/list":
		if isNotification {
			return nil, false
		}
		// The DSH MCP client probes both catalogs. Its missing-capability
		// fallback writes console.debug to ACP stdout, terminating that peer.
		// Offer truthful empty catalogs only to the existing bound DSH scope.
		if !s.dshAskAvailable(ctx) {
			return s.encode(req.ID, nil, &rpcError{Code: rpcErrMethodNotFound, Message: "method not found: " + req.Method})
		}
		field := "resources"
		if req.Method == "resources/templates/list" {
			field = "resourceTemplates"
		}
		return s.encode(req.ID, map[string]any{field: []any{}}, nil)
	case "tools/list":
		if isNotification {
			return nil, false
		}
		return s.encode(req.ID, s.toolsListResult(ctx), nil)
	case "tools/call":
		if isNotification {
			return nil, false
		}
		return s.handleToolsCall(ctx, req)
	case "ping":
		if isNotification {
			return nil, false
		}
		return s.encode(req.ID, map[string]any{}, nil)
	default:
		if isNotification {
			return nil, false // initialized / cancelled / progress 等通知：静默吞掉
		}
		return s.encode(req.ID, nil, &rpcError{Code: rpcErrMethodNotFound, Message: "method not found: " + req.Method})
	}
}

// encode 组装一条 JSON-RPC 响应字节；序列化失败兜底成 internal error（绝不返回空帧断桥）。
// E2：整段响应过一遍出口守卫，范围取全部会话——工具返回值也是上行出口，值不该从这里回到
// 智能体的上下文（旧版只遮帧与参数，返回值是漏的）。
func (s *mcpServer) encode(id json.RawMessage, result any, rerr *rpcError) ([]byte, bool) {
	if id == nil {
		id = json.RawMessage("null")
	}
	out := rpcResponse{JSONRPC: "2.0", ID: id, Result: result, Error: rerr}
	b, err := json.Marshal(out)
	if err != nil {
		fallback, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: id,
			Error: &rpcError{Code: rpcErrInternal, Message: "encode error"}})
		return fallback, true
	}
	b = secretEgressText(secretguard.AllSessions, b, secretExitMCPResult)
	return b, true
}

func (s *mcpServer) initializeResult(ctx context.Context) map[string]any {
	ctx = withMCPHandshake(ctx)
	capabilities := map[string]any{"tools": map[string]any{"listChanged": true}}
	if s.dshAskAvailable(ctx) {
		capabilities["resources"] = map[string]any{}
	}
	result := map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    capabilities,
		"serverInfo":      map[string]any{"name": mcpServerName, "version": buildOptions.Version},
		"instructions":    s.instructionsFor(ctx, mcpToolProfileFrom(ctx)),
	}
	if h := s.sessionHub(ctx); h != nil {
		if meta := h.InitializeMeta(); meta != nil {
			result["_meta"] = meta
		}
	}
	return result
}

// sessionHub 是这条连接的生态工具入口：团队版没有；连接的身份要与登记的身份一致；过了这两道再问插件。
func (s *mcpServer) sessionHub(ctx context.Context) daemonext.SessionToolHub {
	if mcpToolProfileFrom(ctx) == wire.ToolProfileBot {
		return nil
	}
	if s.teamSurfaceEnabled() {
		return nil
	}
	id := mcpSessionIDFrom(ctx)
	ident := mcpIdentityFrom(ctx)
	if ident == nil || s.identities.lookup(id) != ident {
		return nil
	}
	hub, ok := s.plugins.sessionHub(id)
	if !ok {
		return nil
	}
	return hub
}

// hubLocal 是交给生态工具入口的这条连接的本地工具面。
type hubLocal struct{ s *mcpServer }

func (h hubLocal) Tools(ctx context.Context) []json.RawMessage {
	key, memo := h.s.hubToolsKey(ctx)
	if memo {
		if out, ok := h.s.cachedHubTools(key); ok {
			return out
		}
	}
	tools, _ := h.s.fullToolsListResult(ctx)["tools"].([]mcpTool)
	out := make([]json.RawMessage, 0, len(tools))
	for _, tool := range tools {
		if mcpServiceToolPattern.MatchString(tool.Name) {
			continue
		}
		raw, _ := json.Marshal(tool)
		out = append(out, raw)
	}
	if memo {
		h.s.storeHubTools(key, out)
	}
	return out
}

// hubToolsMemo 是一次握手算出的本地工具面。目录或身份一变（emit 计数前进），或过了几秒，就重算。
type hubToolsMemo struct {
	key   hubToolsKey
	at    time.Time
	tools []json.RawMessage
}

type hubToolsKey struct {
	ident   *mcpIdentity
	changes uint64
	gen     uint64
}

const hubToolsMemoTTL = 5 * time.Second

// hubToolsKey 只给握手用：工具调用路径上的身份读法不同，不共用这份记忆。
func (s *mcpServer) hubToolsKey(ctx context.Context) (hubToolsKey, bool) {
	ident := mcpIdentityFrom(ctx)
	if !mcpHandshakeFrom(ctx) || ident == nil || ident.sessionID != mcpSessionIDFrom(ctx) {
		return hubToolsKey{}, false
	}
	changes := s.mcpServices.changes.Load()
	if snapshot, ok := ctx.Value(visibleCatalogKey{}).(visibleCatalog); ok {
		if changes != snapshot.changes {
			return hubToolsKey{}, false
		}
		changes = snapshot.changes
	}
	return hubToolsKey{ident: ident, changes: changes, gen: s.catalogGeneration()}, true
}

func (s *mcpServer) dropHubTools(id string) {
	s.hubToolsMu.Lock()
	defer s.hubToolsMu.Unlock()
	if id == "" {
		clear(s.hubTools)
	} else {
		delete(s.hubTools, id)
	}
}

func (s *mcpServer) cachedHubTools(key hubToolsKey) ([]json.RawMessage, bool) {
	s.hubToolsMu.Lock()
	defer s.hubToolsMu.Unlock()
	memo, ok := s.hubTools[key.ident.sessionID]
	if !ok || memo.key != key || time.Since(memo.at) >= hubToolsMemoTTL {
		return nil, false
	}
	return memo.tools, true
}

func (s *mcpServer) storeHubTools(key hubToolsKey, tools []json.RawMessage) {
	s.hubToolsMu.Lock()
	defer s.hubToolsMu.Unlock()
	if s.hubTools == nil {
		s.hubTools = make(map[string]hubToolsMemo)
	}
	now := time.Now()
	for sid, memo := range s.hubTools {
		if now.Sub(memo.at) >= hubToolsMemoTTL {
			delete(s.hubTools, sid)
		}
	}
	s.hubTools[key.ident.sessionID] = hubToolsMemo{key: key, at: now, tools: slices.Clip(tools)}
}

func (h hubLocal) ActionRole(ctx context.Context) string {
	return string(h.s.actionRoleForSession(ctx))
}

// Call 走与直接调用相同的本地授权与参数闸门，只取回工具结果（闸门路径上只有解析参数一处会回 JSON-RPC 错误，
// 这里的参数是编好的，到不了那一处）。
func (h hubLocal) Call(ctx context.Context, name string, args json.RawMessage) json.RawMessage {
	params, _ := json.Marshal(toolCallParams{Name: name, Arguments: args})
	resp, _ := h.s.handleCheckedToolsCall(ctx, rpcRequest{Params: params})
	var envelope struct {
		Result json.RawMessage `json:"result"`
	}
	_ = json.Unmarshal(resp, &envelope)
	return envelope.Result
}

// instructionsFor 在按工具档给的指引之后，补上密钥请求那一节——只在这条连接的工具清单里真有那几件工具时
// （既有会话工具面、relay 开放了这项能力）。领队 / 记忆 / 执行体档不列密钥工具，也就不提。
func (s *mcpServer) instructionsFor(ctx context.Context, profile string) string {
	if h := s.sessionHub(ctx); h != nil {
		loc := "zh"
		if s.agentLocale(ctx) == agenttext.EN {
			loc = "en"
		}
		return s.plugins.appendInstructions(h.Instructions(ctx, hubLocal{s}, loc), profile, agenttext.Locale(loc)) + s.skillIndexSection(ctx, agenttext.Locale(loc), true)
	}
	loc := s.agentLocale(ctx)
	out := s.plugins.appendInstructions(mcpInstructionsFor(profile), profile, loc)
	if profile == "" {
		out += "\n\n" + s.plugins.textOverlay().Text(sessiontools.ActionContractInstructions())
	}
	out = s.plugins.appendContractInstructions(out, profile, loc)
	out += s.skillIndexSection(ctx, loc, false)
	// 语言声明只加英文的：英文对话要明确的「用户读英文」；中文对话这一句不输出。
	if loc == agenttext.EN {
		out = agenttext.T(loc, "instr.user_language", nil) + "\n\n" + out
	}
	return out
}

// agentLocale 是这条连接所属会话的智能体语言，只读本地：起会话时 relay 带下的语言，
// 其次是 relay 身份回答里记下的，都没有按 zh。从不为它问 relay（F-MCP I1）。
func (s *mcpServer) agentLocale(ctx context.Context) agenttext.Locale {
	sessionID := mcpSessionIDFrom(ctx)
	if sessionID == "" {
		return agenttext.ZH
	}
	if ident := mcpIdentityFrom(ctx); ident != nil && ident.sessionID == sessionID {
		if raw := ident.localAgentLocale(); raw != "" {
			return agenttext.Normalize(raw)
		}
	}
	if facts, ok := s.cachedRelayIdentity(sessionID); ok && facts.locale != "" {
		return agenttext.Normalize(facts.locale)
	}
	return agenttext.ZH
}

// mcpInstructionsFor 按**这条连接拿得到的工具面**给指引。
//
// 工具指引和 tools/list 必须面向同一连接。若所有连接都收到同一份指引，
// MCP 连接无差别下发，其中「要在别的机器上做事，用 run_remote_shell / run_remote_agent
// 派过去」会指向领队与执行体拿不到的工具。
// 派发统一由 relay 管理。
// 「用 write_memory 记下来」那一句对这两档也是假的——它们只有 overview 与 search。
//
// 让模型去找一个不存在的工具，正是这个仓反复栽过的那一跤：2026-08-25 行动 ap_df7fdbc1 里
// 执行体撞墙后把「我做不到」写进报告，那一轮就废了。加指引时只想着 PTY 会话，
// 忘了它对每一条连接都下发。
//
// 插件的指引（例如团队记忆）由调用方经插件集合补在后面。
func mcpInstructionsFor(profile string) string {
	return mcpBaseInstructions(profile)
}

func mcpBaseInstructions(profile string) string {
	instructions := mcpServerInstructions
	switch profile {
	case wire.ToolProfileLead, wire.ToolProfileWorker, wire.ToolProfileBot:
		instructions = mcpReadOnlyProfileInstructions
	case wire.ToolProfileMemory:
		instructions = mcpMemoryProfileInstructions
	}
	instructions = sessiontools.QualifyText(instructions,
		toolMemoryOverview, toolMemorySearch, toolMemoryWrite, toolMemoryUpdate,
		toolMemoryForget, toolListMachines, toolRemoteShell, toolRemoteAgent)
	return instructions + " " + sessiontools.KiteSkillInstructions()
}

// mcpReadOnlyProfileInstructions 是给领队与执行体那两档的指引：
// 只讲它们工具面里**真有**的东西，一句派活的话都不提。
const mcpReadOnlyProfileInstructions = "云鸢（Kite）替这个账号存着一份记忆。\n\n" +
	"开工前先调 get_memory_overview 看一眼：那里有用户的称呼与偏好、他习惯把哪类活交给谁、" +
	"以及各个项目记在哪台机器的哪个目录。需要更具体的就用 search_memory。" +
	"这一步很便宜，能省掉大量重复确认。\n\n" +
	"你手上没有派活的工具，那是刻意的：派发由云鸢统一负责。别的机器上要做的事，写进你的产出里。"

// mcpMemoryProfileInstructions 是给记忆整理那一档的指引：它读得也写得，但同样一件派活的都没有。
const mcpMemoryProfileInstructions = "云鸢（Kite）替这个账号存着一份记忆，你这一次的活就是维护它。\n\n" +
	"先用 get_memory_overview 看现在记着什么，用 search_memory 找具体的一条。" +
	"新确立的事实用 write_memory 记下来，改既有的一条用 update_memory，" +
	"已经不成立的用 forget_memory 的 mode=delete 删掉。过时或被推翻的依据删掉，整条过时就删条目，不让互相矛盾的说法留在记忆里。只记**以后还用得上、而且基本不会变**的东西：" +
	"偏好、约定、目录、搭配；不要记这一轮的过程、临时状态或会变的东西。\n\n" +
	"你手上没有派活的工具，那是刻意的：派发由云鸢统一负责。"

// mcpServerInstructions 是 MCP 的服务器使用指引。
//
// 🔴 它解决的是一个**没有别处可落**的问题：记忆工具一直挂在会话的工具面里
// （见 toolsListResult 里那句「记忆三层那几件不按角色分权」），可智能体不知道该去查。
//
// 而 PTY 主路上云鸢**不注入提示词**——那是保订阅计费与「真 TUI 裸字节镜像」的红线：
// 不注入 API key、不覆盖 HOME、不篡改用户看到的界面。所以「开工前先看一眼记忆」这句话
// 在这条路上唯一合规的落点就是 MCP 协议自己的 instructions 字段：它由客户端在
// initialize 时读走，是服务器对自己的说明，不是往用户的 TUI 里塞东西。
//
// 2026-09-02 owner 反馈的三条里，前两条（「会话里不会主动参考记忆」「会话完成不会主动
// 更新记忆」）说的都是这一处缺口：记着的东西没人读，等于白记；读到的新事实不回流，
// 记忆只会越用越旧，而手动维护的东西没人会长期维护。
const mcpServerInstructions = "云鸢（Kite）把这台机器接进了用户的云鸢设备列表，并替这个账号存着一份记忆。\n\n" +
	"开工前先调 get_memory_overview 看一眼：那里有用户的称呼与偏好、他习惯把哪类活交给谁、" +
	"以及各个项目记在哪台机器的哪个目录。需要更具体的就用 search_memory。" +
	"这一步很便宜，能省掉大量重复确认——用户不该把同一件事对你说第二遍。\n\n" +
	"这一轮里确立了新事实、或者用户纠正了某个旧习惯，用 write_memory 记下来（改既有的一条用 " +
	"update_memory）。过时或被推翻的依据删掉，整条过时就删条目，不让互相矛盾的说法留在记忆里。只记**以后还用得上、而且基本不会变**的东西：偏好、约定、目录、搭配。" +
	"不要记这一轮的过程、临时状态或会变的东西。\n\n" +
	"要在别的机器上做事，用 list_machines 看有哪些，再用 run_remote_shell / run_remote_agent 派过去。"

// ── 三工具定义（含 JSON Schema 入参）──
//
// 描述里明确写清「跨机、未预授权会回 op_password_required、生成待授权事件等控制台放行」——让 agent 能把
// 该错误**正确转达用户**（提示去「等你决定」里放行后重试）。

const (
	toolListMachines              = sessiontools.ToolListMachines
	toolRemoteShell               = "kite_run_remote_shell"
	toolRemoteAgent               = "kite_run_remote_agent"
	toolRequestAttach             = "kite_request_attach"
	toolRequestReview             = "kite_request_review"
	toolRemotePutFile             = "kite_put_remote_file"
	toolRemoteReadFile            = "kite_read_remote_file"
	toolListActions               = "kite_list_actions"
	toolGetAction                 = "kite_get_action"
	toolActionContext             = "kite_get_action_context"
	toolActionSnapshot            = "kite_get_resource_snapshot"
	toolActionList                = "kite_list_work_orders"
	toolActionUpdatePlan          = "kite_update_action_plan"
	toolActionSpawn               = "kite_spawn_worker"
	toolActionCancel              = "kite_cancel_worker"
	toolActionReadInbox           = "kite_read_inbox"
	toolActionWaitInbox           = "kite_wait_for_inbox"
	toolActionAckInbox            = "kite_ack_inbox"
	toolActionAcceptReport        = "kite_accept_work_report"
	toolActionRequestUserDecision = "kite_request_user_decision"
	toolActionSubmitReport        = sessiontools.ToolActionSubmitReport
	toolActionRequestDecision     = sessiontools.ToolActionRequestDecision
	// 取某一步的完整报告：摘录不够用时，领队与执行体都从这里拿全文。
	toolActionWorkReport = "kite_get_work_report"
	// 记忆与工作区：**不按角色分权**——领队、执行体、
	// 用户自己开的会话拿到的是同一套。第七个工具 request_decision 是既有的，不新造。
	toolLookupWorkspace = sessiontools.ToolLookupWorkspace
	toolListWorkspaces  = sessiontools.ListWorkspaces
	// toolCheckWorkspace 是「这个目录在那台机器上在不在」。
	//
	// 🔴 与 list_workspaces 的分工：那个扫的是**git 仓库**，而行动的工作区常常是
	// 一个装着好几个仓的父目录（/home/you/Projects），扫仓库回答不了它。这一个直接问路径。
	toolCheckWorkspace    = sessiontools.ToolCheckWorkspace
	toolRememberWorkspace = "kite_remember_workspace"
	toolMemorySearch      = sessiontools.ToolMemorySearch
	toolMemoryWrite       = sessiontools.ToolMemoryWrite
	toolMemoryForget      = sessiontools.ToolMemoryForget
	// 记忆的分层在工具面上要看得见：事实层（工作区）/
	// 上下文层（四类记忆）/ 归档层（上下文层的原始来源）。overview 是第一跳——
	// 一次调用讲清三层各有什么，不必先猜该调哪个工具。
	toolMemoryOverview = sessiontools.ToolMemoryOverview
	// toolMemoryUpdate 改一条既有记忆：避免记忆腐败的正解是改对，
	// 不是删了重开——删了重开会把创建时间与既有依据一并丢掉。
	toolMemoryUpdate = sessiontools.ToolMemoryUpdate
	// 归档层：列得出、找得着、读得到、记得住读到哪儿了。
	toolArchiveList                 = "kite_list_archives"
	toolArchiveSearch               = "kite_search_archives"
	toolArchiveRead                 = "kite_read_archive"
	toolArchiveMarkDigested         = "kite_mark_archive_digested"
	actionMethodIdentity            = "identity"
	actionMethodListActions         = "kite_list_actions"
	actionMethodGetAction           = "kite_get_action"
	actionMethodGetContext          = "kite_get_action_context"
	actionMethodGetResourceSnapshot = "kite_get_resource_snapshot"
	actionMethodListWorkOrders      = "kite_list_work_orders"
	actionMethodGetWorkReport       = "kite_get_work_report"
	actionMethodUpdatePlan          = "update_action_plan"
	actionMethodSpawnWorker         = "spawn_worker"
	actionMethodCancelWorker        = "cancel_worker"
	actionMethodReadInbox           = "kite_read_inbox"
	actionMethodWaitInbox           = "wait_for_inbox"
	actionMethodAckInbox            = "ack_inbox"
	actionMethodAcceptWorkReport    = "accept_work_report"
	actionMethodRequestUserDecision = "kite_request_user_decision"
	actionMethodSubmitWorkReport    = "kite_submit_work_report"
	actionMethodPrepareResultUpload = "prepare_result_upload"
	actionMethodRequestDecision     = "kite_request_decision"
	memoryMethodCheckWorkspace      = "kite_check_workspace"
	memoryMethodLookupWorkspace     = "kite_lookup_workspace"
	memoryMethodListWorkspaces      = "kite_list_workspaces"
	memoryMethodRememberWorkspace   = "kite_remember_workspace"
	memoryMethodSearch              = "memory_search"
	memoryMethodWrite               = "memory_write"
	memoryMethodForget              = "memory_forget"
	memoryMethodOverview            = "memory_overview"
	memoryMethodUpdate              = "memory_update"
	memoryMethodArchiveList         = "archive_list"
	memoryMethodArchiveSearch       = "archive_search"
	memoryMethodArchiveRead         = "archive_read"
	memoryMethodArchiveMarkDigested = "archive_mark_digested"
)

// remoteShellCommandSoftLimit —— run_remote_shell 的 command 软上限：
// 超此长度多半是把文件内容 base64/heredoc 内联进命令跨机重建文件（正是刷爆终端渲染的根源场景）。
// **不硬拒**（免误伤合法长命令），只在结果里追加改道提示，引导 agent 走文件通道。
const remoteShellCommandSoftLimit = 16 << 10 // 16KB

// remoteReadInlineLimit —— read_remote_file 结果内联展示上限：超此截断 + 诚实标注全文字节数
// （防把 50MB 文件整段灌进模型上下文；全文已在会话临时文件面板 / 可再按需分段读）。
const remoteReadInlineLimit = 64 << 10 // 64KB

type mcpTool = sessiontools.McpTool

func (s *mcpServer) tools() []mcpTool {
	tools := []mcpTool{diagnoseDaemonTool()}
	if s.debugPagesOffered() {
		// 请用户看一眼某个端口的调试页。**只能申请**——开一条调试隧道等于把
		// 这台机器上的一个端口摆到公网上，那是人的决定。
		tools = append(tools, askToShowTool())
	}
	return append(tools, []mcpTool{
		{
			Name:        toolListActions,
			Annotations: sessiontools.ReadOnly(),
			Description: agenttext.T(agenttext.ZH, "d1.tool.list.prefix", nil) +
				"id 以 tk_ 开头，含对话已全部结束或被移除的那些；带代号的会话另有 codename / state / brief / dossierRevision，按代号找会话用 find_action）。只读；返回与会话中心相同的安全投影，" +
				"projects 按更新时间与标识降序键集分页：limit 默认200、最多1000；有 nextCursor 时原样作为 cursor 续读。total 是该账号当前项目总数，新写入的较新项目刷新首屏读取。不包含提示词、账号指纹、幂等键、对话路由或底层原始错误。",
			InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{
					"kind":   map[string]any{"type": "string", "enum": []string{"codename", "light", "all"}},
					"cursor": map[string]any{"type": "string", "description": "上一页返回的 nextCursor；不传从头读取。"},
					"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 1000, "description": "每页项目数，默认200。"},
				}, "additionalProperties": false,
			},
		},
		{
			Name:        toolGetAction,
			Annotations: sessiontools.ReadOnly(),
			Description: "会话（工具里叫 action）：读取本人一个会话的当前事实：计划（如有）、工单、实际目标、attempt 回执、报告、" +
				agenttext.T(agenttext.ZH, "d1.tool.get.workflow", nil) +
				"返回与会话中心相同的安全投影，不包含底层原始错误或内部恢复字段。" +
				"action_id 是 tk_ 开头的陪同会话时，返回它的会话记录：成员的对话（含已被移除的）与各自最后结论、对话归档、" +
				"交接、产出线索、结束原因与收尾记录；进行中的陪同会话还带 approvalMode（ask 逐个问我 / auto 不逐个问）、maxConcurrent（最多同时几个成员）与 running（此刻在跑的成员数）。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action_id": map[string]any{"type": "string", "description": "会话 id（取自 list_actions）。"},
					"after_seq": map[string]any{"type": "integer", "minimum": 0, "description": "可选：只返回此事件序号之后的增量。"},
				},
				"required": []string{"action_id"}, "additionalProperties": false,
			},
		},
		{
			Name:        toolListMachines,
			Annotations: sessiontools.ReadOnly(),
			Description: "列出你（同一账号）名下、云鸢（Kite）已接入的其他机器——跨机委派的可选目标。" +
				"只读、无需授权即可调用。返回每台机器的 machineId、主机名、是否在线、可用 agent 列表，以及用户给它标的用途" +
				"（可多个，如开发机、环境机、生产机，或用户自己起的名字）和现在能不能派活。" +
				"只要有一个用途开了「不派活」，这台电脑就不能开新对话、不接派活；没有用途的电脑照常可用。run_remote_shell 等远程命令对所有电脑都可用。" +
				"可用 purpose 参数只看带某个用途的电脑（写用途名；none = 没有任何用途的电脑）。" +
				"在调用 run_remote_shell / run_remote_agent 之前，先用它发现可用的 machineId 与在线状态。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"purpose": map[string]any{"type": "string", "maxLength": 64,
						"description": "只列带这个用途的电脑（用途名）；none = 没有任何用途的电脑；省略 = 全部。"},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolRemoteShell,
			Annotations: sessiontools.Mutating(),
			Description: "在另一台自有机器上执行一条 shell 命令，返回 stdout / stderr / 退出码。" +
				"执行时限省略或不大于零时为 60 秒，最长 3600 秒；更长值会明确拒绝。长任务保持前台，父脚本等待自己的子进程，客户端也须允许同样时长。" +
				"脱离子进程不由此调用持续管理；父进程结束后最多等 2 秒排空输出，未排空会说明。超时清理是尽力而为，不能保证脱离子进程退出。" +
				"Windows 不使用 WMI 脱离启动代替此路径；失败时保持前台执行，不修改安全设置。" +
				"这是跨机操作（写类），需授权。**本调用是同步等待的**：若未预授权，云鸢会**挂起本次请求、" +
				"等待用户在控制台的『等你决定』里批准，最多约 1-2 分钟**——请耐心等待，不要立刻当失败改路。" +
				"批准后直接返回真实执行结果，无需你重试；等待窗内仍未批准则返回 op_password_required（**这是可重试的待批准态、不是失败**，" +
				"请转达用户放行后**重试完全相同的本次调用**，命令/参数一字不差）；被用户**明确拒绝**则返回明确的拒绝提示（此时**勿重试**）。" +
				"若要在该机**连发多条**命令（如一串诊断/验证）且尚无机器级授权，可先调 request_attach；" +
				"已有长期委派/全部设备解锁时它会直接确认已授权，不会重复生成审批。" +
				agenttext.T(agenttext.ZH, "d1.tool.remote.shell_permission", nil) +
				agenttext.T(agenttext.ZH, "d1.tool.remote.daemon_guard", nil) +
				"用 list_machines 先确认目标 machineId 在线。" +
				"**跨机传文件内容切勿用本工具**：不要把文件内容 base64 / heredoc 内联进 command 去目标机重建文件——" +
				"巨块会灌爆终端渲染与传输链路。写文件用 put_remote_file、读文件用 read_remote_file（走文件通道，不占终端）。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"machine": map[string]any{
						"type":        "string",
						"description": "目标机器的 machineId（取自 list_machines）。",
					},
					"command": map[string]any{
						"type":        "string",
						"description": "要在目标机上执行的 shell 命令原文。",
					},
					"workdir": map[string]any{
						"type":        "string",
						"description": "可选：命令在目标机上的工作目录（绝对路径）；省略用目标机默认工作区。",
					},
					"timeout_seconds": map[string]any{
						"type":        "number",
						"maximum":     3600,
						"description": "目标机执行时限秒数；省略或 ≤0 为 60 秒，正值至少 0.001、最长 3600 秒。旧目标最长 600 秒，超出明确提示升级。",
					},
				},
				"required":             []string{"machine", "command"},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolRemoteAgent,
			Annotations: sessiontools.Mutating(),
			Description: "把一个任务（prompt）委派给另一台自有机器上的编码 agent 去跑，返回其最终结果。" +
				"这是跨机操作（写类），需授权。**本调用是同步等待的**：若未预授权，云鸢会**挂起本次请求、" +
				"等待用户在控制台的『等你决定』里批准，最多约 1-2 分钟**——请耐心等待，不要立刻当失败改路。" +
				"批准后直接返回真实结果，无需你重试；等待窗内仍未批准则返回 op_password_required（**这是可重试的待批准态、不是失败**，" +
				"请转达用户放行后**重试完全相同的本次调用**，prompt/参数一字不差）；被用户**明确拒绝**则返回明确的拒绝提示（此时**勿重试**）。" +
				"若要在该机**连发多个**任务且尚无机器级授权，可先调 request_attach；已有授权时不会重复申请。" +
				"用 list_machines 先确认目标 machineId 在线及其可用 agent。" +
				"目标机若带有「不派活」的用途（list_machines 的用途一栏），本工具会被拒绝（machine_kind_not_dispatchable）：这类电脑不用来派活，请换一台可派活的电脑，不要重试。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"machine": map[string]any{
						"type":        "string",
						"description": "目标机器的 machineId（取自 list_machines）。",
					},
					"prompt": map[string]any{
						"type":        "string",
						"description": "交给目标机 agent 执行的任务描述（prompt 原文）。",
					},
					"agent": map[string]any{
						"type":        "string",
						"description": "可选：指定目标机上的 agent（如 claude / codex / opencode / kimi；以 list_machines 返回为准）；省略用目标机配置的默认 agent（未配则 claude）。",
					},
					"workdir": map[string]any{
						"type":        "string",
						"description": "可选：任务在目标机上的工作目录（绝对路径，如某工程根）；省略用目标机默认工作区。",
					},
				},
				"required":             []string{"machine", "prompt"},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolRemotePutFile,
			Annotations: sessiontools.Mutating(),
			Description: "把一个文件送到另一台自有机器的工作区里。**跨机传文件 / 传代码 / 传配置一律用本工具**——" +
				"切勿把文件内容 base64 / heredoc 内联进 run_remote_shell 的 command 去目标机重建文件：那会把巨块灌进终端渲染与传输链路，" +
				"撑爆界面。内容有两个入口，二选一：" +
				"① **source_path —— 本机工作区里一个已存在文件的路径**，云鸢自己开盘读它的原始字节。" +
				"**二进制、构建产物、大文件一律走这条**：你只给两个路径，文件字节一个都不用你产出。" +
				"② **content —— 你当场现写的短文本**（UTF-8 原样写入），适合配置片段、小脚本这类本来就在你手上的内容；" +
				"走这条时那些字节要由你逐字写出来，所以它塞不下二进制，也不适合大文件。" +
				"两个都给或一个都不给都会被拒。字节走云鸢对话作用域对象存储通道从本机直传目标机沙箱落盘，不经 relay、不进终端。" +
				"这是跨机写操作，需授权——授权与等待语义同 run_remote_shell（未预授权会挂起等用户批准，批准后直接返回结果；" +
				"op_password_required 是可重试的待批准态；被明确拒绝则勿重试）。" +
				"path 相对目标机默认工作区解析（也接受工作区内的绝对路径），越出工作区会被目标机沙箱拒绝；" +
				"source_path 同理受本机工作区约束。用 list_machines 先确认目标 machineId 在线。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"machine": map[string]any{
						"type":        "string",
						"description": "目标机器的 machineId（取自 list_machines）。",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "目标机上的落盘路径：相对目标机默认工作区（如 src/app.ts），或工作区内的绝对路径。",
					},
					"source_path": map[string]any{
						"type": "string",
						"description": "本机工作区里已存在文件的路径（相对本机工作区，或工作区内的绝对路径）。" +
							"给了它就由云鸢直接读盘取原始字节，文件内容不经过你的输出——传二进制、构建产物、大文件用它。与 content 二选一。",
					},
					"content": map[string]any{
						"type": "string",
						"description": "要写入的文件内容（UTF-8 文本，原样写入）。只适合你当场现写的短文本——" +
							"这些字节要由你逐字产出，塞不下二进制、也不适合大文件。与 source_path 二选一。",
					},
				},
				"required":             []string{"machine", "path"},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolRemoteReadFile,
			Annotations: sessiontools.Mutating(),
			Description: "读回另一台自有机器工作区内某文件的内容（如跨机做 diff / 审阅 / 比对配置），或把它整个搬到本机来。" +
				"**切勿用 run_remote_shell 的 cat / base64 回传文件内容**——巨块会灌爆终端渲染与传输链路；" +
				"本工具经云鸢对话作用域对象存储通道回传（不进终端）。内容默认内联在结果里给你看：" +
				"超过 64KB 会截断展示（标注全文字节数），二进制只回摘要不内联。" +
				"**给了 dest_path 就改为原样落到本机工作区内那个路径、内容不进这次对话**——" +
				"**二进制与大文件要完整拿回来必须用它**，内联那条路拿不全。落盘前校 sha256，不符拒收。" +
				"这是跨机读取敏感操作，需授权——授权与等待语义同 run_remote_shell。" +
				"path 相对目标机默认工作区解析（也接受工作区内的绝对路径），越界被沙箱拒；dest_path 同理受本机工作区约束。" +
				"用 list_machines 先确认目标 machineId 在线。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"machine": map[string]any{
						"type":        "string",
						"description": "目标机器的 machineId（取自 list_machines）。",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "目标机上要读取的文件路径：相对目标机默认工作区，或工作区内的绝对路径。",
					},
					"dest_path": map[string]any{
						"type": "string",
						"description": "可选：把读到的字节原样落到本机的这个路径（相对本机工作区，或工作区内的绝对路径），" +
							"内容不再内联进结果。二进制与大文件要完整拿回来就给它；不给则按上面的规则内联展示。",
					},
				},
				"required":             []string{"machine", "path"},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolRequestAttach,
			Annotations: sessiontools.Mutating(),
			Description: "检查或请求 kite 授权你**接管**另一台自有机器做验证（把它的 shell/agent 当工具就地驱动，你不迁移）。" +
				"若长期委派/全部设备解锁已覆盖，kite 会直接返回已授权、不会生成重复审批；否则在控制台生成一条『接入请求』。批准后你对该机的 run_remote_shell / " +
				"run_remote_agent 调用即自动放行、不再逐条撞门。适合你需要在某台测试机上连续跑一串验证时**一次性拿到授权**。" +
				"请把『已生成接入请求、请用户前往控制台批准』转达用户，批准后重试你的跨机调用。" +
				"只能请求接入**同账号自有**机器（分享给你的机器不走此路）。用 list_machines 先确认 machineId 在线。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"machine": map[string]any{
						"type":        "string",
						"description": "目标机器的 machineId（取自 list_machines）。",
					},
					"kind": map[string]any{
						"type":        "string",
						"enum":        []string{wire.AttachKindShell, wire.AttachKindAgent},
						"description": "接管目标：shell（裸 shell 命令）或 agent（目标机上的编码 agent）。省略默认 shell。",
					},
					"root": map[string]any{
						"type":        "string",
						"description": "可选：授权目录（活动根 + 执行边界）；省略用目标机默认工作区。",
					},
					"reason": map[string]any{
						"type":        "string",
						"description": "可选：向用户说明本次请求接入的缘由（展示给用户，不参与授权判定）。",
					},
				},
				"required":             []string{"machine"},
				"additionalProperties": false,
			},
		},
		requestReviewTool(),
	}...)
}

func (s *mcpServer) debugPagesOffered() bool {
	offer, ok := s.del.(interface{ DebugPagesOffered() bool })
	return !ok || offer.DebugPagesOffered()
}

// requestReviewTool 是有人值守的会话中创建持久待决项的工具。
//
// 🔴 描述里不再有「超时视为未获批准」：单次等待到点只是这一次没等到，问题仍挂在用户的待决队列里，
// 答复晚到会作为一条输入送回这个会话。「没有答复」与「拒绝」是两回事。
func requestReviewTool() mcpTool {
	waitMax := int(wire.ReviewSyncWaitMax / time.Second)
	waitDef := int(wire.ReviewDefaultSyncWait / time.Second)
	return mcpTool{
		Name:        toolRequestReview,
		Annotations: sessiontools.Mutating(),
		Description: "向真实用户提一个需要他拍板的问题（云鸢会推送到用户的网页与手机锁屏），生成一条**待决项**。" +
			"当你处于自动模式（不逐条弹权限框）而走到**语义检查点**——方案取舍、破坏性操作前确认、验收结论要人拍板、" +
			"缺关键信息无法继续——用本工具把问题交给真人，**不要擅自替用户做重大决定**。" +
			agenttext.T(agenttext.ZH, "tool.review.requirements", nil) +
			"本调用会先同步等一段时间（wait_seconds，默认 " + fmt.Sprint(waitDef) + " 秒，单次最长 9 分钟）：" +
			"等到了就返回用户的答复与待决项编号（decisionId）；没等到就返回「用户还没有答复」——**那不是拒绝**，" +
			"待决项仍留在用户的待决队列里，用户答复后答复会作为一条带来源标注的输入送回这个对话。" +
			"在那之前可以先做不依赖它的事，或在后台调 wait_events 等它，或用 get_decision 查它的状态；" +
			"问题不再需要回答时用 withdraw_decision 撤回。**不要重复发起同一个问题。**" +
			"expire_after_seconds 可给一个期限（不给 = 一直等到用户答复或你撤回）；到期没有答复同样不是拒绝。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"question": map[string]any{
					"type":        "string",
					"description": agenttext.T(agenttext.ZH, "tool.review.question", nil),
				},
				"options": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "可选：候选答案列表（用户可点选，也可自由输入其他答复）。",
				},
				"context": map[string]any{
					"type":        "string",
					"description": agenttext.T(agenttext.ZH, "tool.review.context", nil),
				},
				"wait_seconds": map[string]any{
					"type":        "number",
					"description": "可选：这一次同步等多少秒（默认 " + fmt.Sprint(waitDef) + "，最长 " + fmt.Sprint(waitMax) + "）。到点返回「还没有答复」，待决项不受影响。",
				},
				"timeout_seconds": map[string]any{
					"type":        "number",
					"description": "可选：wait_seconds 的旧名，含义相同（两个都给时以 wait_seconds 为准）。",
				},
				"expire_after_seconds": map[string]any{
					"type":        "number",
					"description": "可选：待决项的期限（秒，从现在算，60 秒到 30 天）。不给 = 不过期。到期没有答复不是拒绝。",
				},
			},
			"additionalProperties": false,
		},
	}
}

const (
	remoteCatalogWait        = 300 * time.Millisecond
	remoteCatalogReadTimeout = 15 * time.Second
	sessionIdentityTimeout   = 3 * time.Second
)

type remoteCatalogListKey struct{}

type visibleCatalogKey struct{}

type visibleCatalog struct {
	services        mcpCachedServices
	servicesLoaded  bool
	servicesOffered bool
	conversation    []mcpTool
	changes         uint64
}

func (s *mcpServer) withVisibleCatalog(ctx context.Context) context.Context {
	snapshot := visibleCatalog{changes: s.mcpServices.changes.Load(), servicesOffered: s.mcpServicesOffered()}
	snapshot.services, snapshot.servicesLoaded = s.visibleServices(ctx)
	snapshot.conversation = s.visibleConversationTools(ctx)
	return context.WithValue(ctx, visibleCatalogKey{}, snapshot)
}

type catalogReadKey struct {
	sessionID, kind string
	gen, entryGen   uint64
}

type fleetCache struct {
	at   time.Time
	gen  uint64
	text string
}

func (s *mcpServer) catalogGeneration() uint64 {
	if link, ok := s.del.(*RelayLink); ok {
		return link.remoteConnectionGeneration()
	}
	return 0
}

// prefetchRemoteCatalog 在握手之外补读这条会话的远端目录与身份：会话起来前、relay 连上后、首次列出工具后。
// 读到的东西与上次不同才发 list_changed。工具档取签发时登记的。
func (s *mcpServer) prefetchRemoteCatalog(sessionID string) {
	profile := ""
	if ident := s.identities.lookup(sessionID); ident != nil {
		profile = ident.profile
		if profile == "" && ident.localActionRole() == wire.ActionRoleWorker {
			profile = wire.ToolProfileWorker
		}
	}
	s.startRemoteCatalog(sessionID, profile)
}

// startReadLocked 起一次远端读取；同一个键已经在读就并进去。调用方持有 catalogMu。
func (s *mcpServer) startReadLocked(key catalogReadKey, sessionID string, read func(context.Context)) chan struct{} {
	if inFlight := s.catalogReads[key]; inFlight != nil {
		return inFlight
	}
	if s.catalogReads == nil {
		s.catalogReads = make(map[catalogReadKey]chan struct{})
	}
	done := make(chan struct{})
	s.catalogReads[key] = done
	go func() {
		defer func() {
			s.catalogMu.Lock()
			delete(s.catalogReads, key)
			close(done)
			s.catalogMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), remoteCatalogReadTimeout)
		defer cancel()
		read(withMCPSessionID(ctx, sessionID))
	}()
	return done
}

func (s *mcpServer) startRemoteCatalog(sessionID string, profile string) []<-chan struct{} {
	if s.del == nil || profile == wire.ToolProfileLead || profile == wire.ToolProfileMemory {
		return nil
	}
	gen := s.catalogGeneration()
	if _, linked := s.del.(*RelayLink); linked && gen == 0 {
		return nil
	}
	now := time.Now()
	var services, conversation catalogReadKey
	if sessionID != "" && s.mcpServicesOffered() {
		state := s.mcpServices
		state.mu.Lock()
		if !state.retrying[sessionID] && !now.Before(state.cache[sessionID].expires) {
			services = catalogReadKey{sessionID: sessionID, kind: "services", gen: state.version, entryGen: state.gens[sessionID]}
		}
		state.mu.Unlock()
	}
	if sessionID != "" && profile == "" && s.conversationToolsOffered() {
		state := s.conversationTools
		state.mu.Lock()
		if !state.retrying[sessionID] && !now.Before(state.cache[sessionID].expires) {
			conversation = catalogReadKey{sessionID: sessionID, kind: "conversation", gen: state.version, entryGen: state.gens[sessionID]}
		}
		state.mu.Unlock()
	}

	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	var pending []<-chan struct{}
	add := func(key catalogReadKey, read func(context.Context)) {
		pending = append(pending, s.startReadLocked(key, sessionID, read))
	}
	if profile == "" && (s.fleet.gen != gen || now.Sub(s.fleet.at) >= time.Minute) {
		add(catalogReadKey{kind: "fleet", gen: gen}, func(ctx context.Context) {
			response, err := s.del.RemoteList(ctx)
			if err != nil || response.Error != "" || s.catalogGeneration() != gen {
				return
			}
			text := renderFleetManifest(response.Machines)
			s.catalogMu.Lock()
			changed := s.fleet.at.IsZero() || s.fleet.gen != gen || s.fleet.text != text
			s.fleet = fleetCache{at: time.Now(), gen: gen, text: text}
			s.catalogMu.Unlock()
			if changed {
				s.mcpServices.emitAll()
			}
		})
	}
	if sessionID == "" {
		return pending
	}
	if facts, ok := s.relayIdentities[sessionID]; !ok || facts.gen != gen || now.Sub(facts.at) >= time.Minute {
		add(catalogReadKey{sessionID: sessionID, kind: "identity", gen: gen}, func(ctx context.Context) {
			s.fetchRelayIdentity(ctx, sessionID, gen)
		})
	}
	if services.kind != "" {
		add(services, s.servicesRead(sessionID, services.gen, services.entryGen))
	}
	if conversation.kind != "" {
		add(conversation, func(ctx context.Context) {
			state := s.conversationTools
			state.mu.Lock()
			stale := state.version != conversation.gen || state.gens[sessionID] != conversation.entryGen ||
				state.retrying[sessionID] || time.Now().Before(state.cache[sessionID].expires)
			state.mu.Unlock()
			if stale {
				return
			}
			if catalog, ok := s.fetchConversationTools(ctx, sessionID, nil); ok {
				if changed, saved := s.cacheConversationTools(sessionID, conversation.gen, conversation.entryGen, catalog); saved && changed {
					s.mcpServices.emit(sessionID)
				}
				return
			}
			s.retryConversationTools(sessionID, conversation.gen, conversation.entryGen, nil)
		})
	}
	return pending
}

// servicesRead refreshes the services catalog and retries a failed read.
func (s *mcpServer) servicesRead(sessionID string, version, gen uint64) func(context.Context) {
	return func(ctx context.Context) {
		state := s.mcpServices
		state.mu.Lock()
		stale := state.version != version || state.gens[sessionID] != gen ||
			state.retrying[sessionID] || time.Now().Before(state.cache[sessionID].expires)
		state.mu.Unlock()
		if stale {
			return
		}
		if _, changed, ok := s.fetchMCPServices(ctx, sessionID, version, gen); !ok {
			s.retryMCPServices(sessionID, version, gen)
		} else if changed {
			s.mcpServices.emit(sessionID)
		}
	}
}

// joinServicesRead 在握手之外要服务目录而缓存里没有时用：与在途的预取并成一次读取，等它读完。
func (s *mcpServer) joinServicesRead(ctx context.Context, sessionID string, version, gen uint64) {
	s.catalogMu.Lock()
	done := s.startReadLocked(catalogReadKey{sessionID: sessionID, kind: "services", gen: version, entryGen: gen}, sessionID, s.servicesRead(sessionID, version, gen))
	s.catalogMu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// relayIdentity 是 relay 对一条会话身份的一次回答。
type relayIdentity struct {
	gen    uint64
	at     time.Time
	role   wire.ActionRole
	locale string
	caps   localSessionCapabilities
}

func (s *mcpServer) cachedRelayIdentity(sessionID string) (relayIdentity, bool) {
	gen := s.catalogGeneration()
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	facts, ok := s.relayIdentities[sessionID]
	return facts, ok && facts.gen == gen
}

// fetchRelayIdentity 问一次 relay 并记下回答。握手时已按旧回答（或本地事实）列过工具，
// 新回答让工具面变了就发 list_changed。
func (s *mcpServer) fetchRelayIdentity(ctx context.Context, sessionID string, gen uint64) (relayIdentity, bool) {
	checkCtx, cancel := context.WithTimeout(ctx, sessionIdentityTimeout)
	defer cancel()
	r, err := s.del.ActionCall(checkCtx, sessionID, actionMethodIdentity, nil)
	if err != nil || r.Status != wire.ActionToolStatusOK {
		return relayIdentity{}, false
	}
	var v struct {
		Role              wire.ActionRole `json:"role"`
		AgentLocale       string          `json:"agentLocale"`
		CanRestartMachine bool            `json:"canRestartMachine"`
		CanInstallAgents  bool            `json:"canInstallAgents"`
		CanEnrollMachines bool            `json:"canEnrollMachines"`
	}
	if json.Unmarshal(r.Data, &v) != nil {
		return relayIdentity{}, false
	}
	facts := relayIdentity{gen: gen, at: time.Now(), role: v.Role, locale: v.AgentLocale}
	if v.Role == "" {
		facts.caps = localSessionCapabilities{canRestart: v.CanRestartMachine, canInstall: v.CanInstallAgents, canEnroll: v.CanEnrollMachines}
	}
	local := s.identities.lookup(sessionID).localActionRole()
	s.catalogMu.Lock()
	prev, had := s.relayIdentities[sessionID]
	if s.relayIdentities == nil {
		s.relayIdentities = make(map[string]relayIdentity)
	}
	if s.catalogGeneration() == gen {
		s.relayIdentities[sessionID] = facts
	}
	s.catalogMu.Unlock()
	before := handshakeView(prev, had && prev.gen == gen, local)
	if before != handshakeView(facts, true, local) {
		s.mcpServices.emit(sessionID)
	}
	return facts, true
}

// identityView 是身份里决定工具面的那几项。
type identityView struct {
	role wire.ActionRole
	caps localSessionCapabilities
}

// handshakeView 是握手按这份回答（ok=false 即还没有回答）会给出的工具面。
func handshakeView(facts relayIdentity, ok bool, local wire.ActionRole) identityView {
	if local != "" {
		if ok && facts.role != "" {
			return identityView{role: facts.role}
		}
		if ok {
			return identityView{role: wire.ActionRoleWorker}
		}
		return identityView{role: local}
	}
	if !ok {
		return identityView{}
	}
	return identityView{role: facts.role, caps: facts.caps}
}

// sessionIdentity 是这条连接的身份事实。握手只读记下的回答，没有就按本地事实（F-MCP I1）；
// 工具调用的闸门现问 relay（与在途的读取并成一次）。
func (s *mcpServer) sessionIdentity(ctx context.Context) identityView {
	sessionID := mcpSessionIDFrom(ctx)
	local := mcpIdentityFrom(ctx).localActionRole()
	if sessionID == "" {
		return identityView{}
	}
	if mcpHandshakeFrom(ctx) {
		facts, ok := s.cachedRelayIdentity(sessionID)
		return handshakeView(facts, ok, local)
	}
	if s.del == nil {
		return handshakeView(relayIdentity{}, true, local)
	}
	gen := s.catalogGeneration()
	asked := time.Now()
	s.catalogMu.Lock()
	done := s.startReadLocked(catalogReadKey{sessionID: sessionID, kind: "identity", gen: gen}, sessionID, func(ctx context.Context) {
		s.fetchRelayIdentity(ctx, sessionID, gen)
	})
	s.catalogMu.Unlock()
	wait := time.NewTimer(sessionIdentityTimeout)
	defer wait.Stop()
	select {
	case <-done:
	case <-ctx.Done():
	case <-wait.C:
	}
	// 只认这次问到的回答：读取失败时缓存里留着的是更早的。
	facts, ok := s.cachedRelayIdentity(sessionID)
	ok = ok && !facts.at.Before(asked)
	if local != "" && !ok {
		// 没拿到可信回答：行动里的会话按最严格的执行体档收紧。
		return identityView{role: wire.ActionRoleWorker}
	}
	return handshakeView(facts, ok, local)
}

// mcpHandshakeKey 标出 initialize 与 tools/list：这两步响应之前不发任何跨机请求（F-MCP I1），
// 身份、服务目录、机群清单都只读已有的；没有的等首次列出之后补读，读到了发 list_changed。
type mcpHandshakeKey struct{}

func withMCPHandshake(ctx context.Context) context.Context {
	return context.WithValue(ctx, mcpHandshakeKey{}, true)
}

func mcpHandshakeFrom(ctx context.Context) bool {
	handshake, _ := ctx.Value(mcpHandshakeKey{}).(bool)
	return handshake
}

// waitForRemoteCatalog 只等这条会话已经在途的远端读取（最多 remoteCatalogWait），自己不起读取、
// 也不先问角色：起会话时的预取多半已经读完，没读完的到了再通知。
func (s *mcpServer) waitForRemoteCatalog(ctx context.Context) context.Context {
	if ctx.Value(remoteCatalogListKey{}) != nil {
		return ctx
	}
	listed := context.WithValue(ctx, remoteCatalogListKey{}, true)
	sessionID := mcpSessionIDFrom(ctx)
	s.catalogMu.Lock()
	var pending []chan struct{}
	for key, done := range s.catalogReads {
		if key.kind == "fleet" || (sessionID != "" && key.sessionID == sessionID) {
			pending = append(pending, done)
		}
	}
	s.catalogMu.Unlock()
	if len(pending) == 0 {
		return listed
	}
	wait := time.NewTimer(remoteCatalogWait)
	defer wait.Stop()
	for _, done := range pending {
		select {
		case <-done:
		case <-wait.C:
			return listed
		case <-ctx.Done():
			return listed
		}
	}
	return listed
}

// toolsListResult 组装 tools/list 响应，并在 remote_shell / remote_agent 的描述里**动态注入当前机群清单**
// 让 agent 知道「用户说的 @机器名就指哪台机器的 machineId」。
// 拉清单是尽力而为——失败 / 超时 / 未连 relay 时回落纯静态工具（agent 仍可用 list_machines 实时查），
// 绝不因机群暂不可达而让 tools/list 报错。清单只是**描述文本**：不注入 key、不覆盖 HOME。
func (s *mcpServer) toolsListResult(ctx context.Context) map[string]any {
	ctx = s.withVisibleCatalog(s.waitForRemoteCatalog(withMCPHandshake(ctx)))
	if hub := s.sessionHub(ctx); hub != nil {
		var serviceTools []json.RawMessage
		names := make(map[string]bool)
		for _, tool := range s.serviceToolsForHub(ctx) {
			if raw, err := json.Marshal(tool); err == nil && !names[tool.Name] {
				names[tool.Name] = true
				serviceTools = append(serviceTools, raw)
			}
		}
		tools := make([]json.RawMessage, 0)
		for _, raw := range hub.ToolsList(ctx, hubLocal{s}) {
			var tool struct{ Name string }
			if json.Unmarshal(raw, &tool) == nil && mcpServiceToolPattern.MatchString(tool.Name) {
				zap.L().Warn("discarding ecosystem tool with reserved MCP service name", zap.String("tool", tool.Name))
				continue
			}
			if names[tool.Name] {
				continue
			}
			names[tool.Name] = true
			tools = append(tools, raw)
		}
		return map[string]any{"tools": append(tools, serviceTools...)}
	}
	return s.fullToolsListResult(ctx)
}
func (s *mcpServer) fullToolsListResult(ctx context.Context) map[string]any {
	ctx = s.waitForRemoteCatalog(ctx)
	qualifyCore := func(tools []mcpTool) []mcpTool {
		if s.plugins == nil || len(s.plugins.tools) == 0 {
			return qualifyLocalTools(tools)
		}
		// Some profiles include tools registered alongside the core memory tools.
		var core []mcpTool
		var indices []int
		for i, tool := range tools {
			if !s.plugins.localToolOffered(tool.Name) {
				core = append(core, tool)
				indices = append(indices, i)
			}
		}
		out := slices.Clone(tools)
		for i, tool := range qualifyLocalTools(core) {
			out[indices[i]] = tool
		}
		return out
	}
	// 领队档：一条一次性调用绑上来的连接，只看得见查询工具。
	// 它没有会话，也就没有会话作用域的那一套；机群清单不必再往描述里塞——
	// list_machines 本身就是那份清单，要用时问一句即可。
	switch mcpToolProfileFrom(ctx) {
	case wire.ToolProfileLead:
		return s.localToolListResult(qualifyCore(s.leadProfileTools()))
	case wire.ToolProfileMemory:
		// 记忆档：整理记忆那次一次性调用看得见的三层工具。
		return s.localToolListResult(qualifyCore(s.memoryProfileTools()))
	case wire.ToolProfileWorker:
		// 执行体档：提问通道 + 干活前要知道的只读事实，不含派活。
		return s.localToolListResult(append(qualifyCore(s.workerProfileTools()), s.serviceTools(ctx, true)...))
	case wire.ToolProfileBot:
		if link, ok := s.del.(*RelayLink); ok && !link.botsCap.Load() {
			return s.localToolListResult([]mcpTool{})
		}
		return s.localToolListResult(append(qualifyCore(s.botProfileTools()), s.serviceToolsForHubAsTools(ctx)...))
	}
	// 🔴 记忆三层那几件**不按角色分权**：
	// 用户自己开的会话同样要拿得到——「让智能体整理一下」开出来的正是这样一个会话，
	// 它手上没有记忆工具的话，这条入口从第一步就是断的（2026-08-24 实验场实拍）。
	tools := append(s.tools(), s.plugins.memoryTools(memoryLayerTools())...)
	// 有人在看的会话里的智能体也能起、读、介入会话（用户决定开放）：与远程智能体同一套工具形态
	// （起会话 / 关闭 / 移除先预览再确认）。领队与执行体在下面按角色剔掉；relay 另有一道：只认有人在看的交互会话。
	for _, tool := range append(sessiontools.AgentTools(), sessiontools.SSHServerTools()...) {
		tools = append(tools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
	}
	// 推进与决策闭环（待决项 / 通知用户 / 等事件）：与远程智能体同一组定义，本地等待上限 9 分钟。
	// 只给有人在看的会话：领队 / 执行体 / 记忆档在上面已提前返回，行动角色在下面按角色剔掉。
	for _, tool := range localLoopTools() {
		tools = append(tools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: s.plugins.amendToolSchema(tool.Name, tool.InputSchema)})
	}
	// 发布推进：只在 relay 说这个账号接入了发布时列出（总开关开着、且有可用的发布档案）。
	// Restart discovery follows the relay's attended-session gate, not just a
	// caller-selected profile. Unknown, shell and non-TUI identities fail closed.
	caps := s.localSessionCaps(ctx)
	if caps.canRestart {
		for _, tool := range append(sessiontools.RestartTools(), sessiontools.MachineUpdateTools()...) {
			tools = append(tools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
		}
	}
	if caps.canInstall {
		for _, tool := range append(sessiontools.AgentInstallTools(), sessiontools.AdminRunTools()...) {
			tools = append(tools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
		}
	}
	// 接入新电脑的授权：relay 认这个对话有人在看才列；发起后卡出现在用户的「等你决定」。
	if caps.canEnroll {
		for _, tool := range append(sessiontools.MachineEnrollTools(), sessiontools.CustomAgentTools()...) {
			tools = append(tools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
		}
	}
	if s.releaseToolsOffered() {
		for _, tool := range sessiontools.ReleaseTools() {
			tools = append(tools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
		}
	}
	role := s.actionRoleForSession(ctx)
	if link, ok := s.del.(*RelayLink); ok && link.groupsCap.Load() && role == "" {
		for _, tool := range append(sessiontools.GroupTools(), sessiontools.PlanTools()...) {
			tools = append(tools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
		}
	}
	if link, ok := s.del.(*RelayLink); ok && link.botsCap.Load() && role == "" {
		for _, tool := range sessiontools.BotTools() {
			tools = append(tools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
		}
	}
	if role == wire.ActionRoleWorker {
		// The legacy remote_agent surface must not become a delegation bypass for
		// an Action worker. WorkOrder-scoped extra tools can be added explicitly.
		tools = nil
	} else if role == wire.ActionRoleOrchestrator {
		filtered := tools[:0]
		for _, tool := range tools {
			if tool.Name != toolListActions && tool.Name != toolGetAction && !sessiontools.IsRead(tool.Name) && !sessiontools.IsWrite(tool.Name) && sessiontools.LoopMethod(tool.Name) == "" {
				filtered = append(filtered, tool)
			}
		}
		tools = filtered
		tools = append(tools, readinessMCPTools()...)
	}
	tools = append(tools, actionToolsForRole(role, s.plugins)...)
	if role != wire.ActionRoleWorker {
		tools = append(tools, atMCPTools()...)
	}
	if s.dshAskAvailable(ctx) {
		tools = append(tools, dshAskTool())
	}
	tools = qualifyCore(tools)
	// 插件按连接决定列不列的本地工具（密钥请求：relay 开放了这项能力才列，hello.ack 回显 wire.CapSecretDelivery）。
	tools = append(tools, s.plugins.listedTools(ctx, mcpToolProfileFrom(ctx), role)...)
	tools = append(tools, s.serviceTools(ctx, role == wire.ActionRoleWorker)...)
	manifest := ""
	if role != wire.ActionRoleWorker {
		manifest = s.fleetManifest()
	}
	if manifest != "" {
		for i := range tools {
			switch tools[i].Name {
			case toolRemoteShell, toolRemoteAgent, toolRemotePutFile, toolRemoteReadFile:
				tools[i].Description += manifest
			}
		}
	}
	result := s.localToolListResult(tools)
	if role == wire.ActionRoleWorker {
		return result
	}
	local, _ := result["tools"].([]mcpTool)
	names := make(map[string]bool, len(local))
	for _, tool := range local {
		names[tool.Name] = true
	}
	result["tools"] = append(local, s.conversationToolsFor(ctx, names)...)
	return result
}

// Core references can point across profiles or to a capability-gated tool.
var localDescriptionNames = sync.OnceValue(func() []string {
	local := &mcpServer{}
	var names []string
	for _, defs := range [][]mcpTool{local.tools(), memoryLayerTools(), readinessMCPTools(),
		local.leadProfileTools(), local.workerProfileTools(), local.botProfileTools(),
		actionToolsForRole(wire.ActionRoleOrchestrator, nil), atMCPTools(), {dshAskTool()},
	} {
		for _, tool := range defs {
			names = append(names, tool.Name)
		}
	}
	for _, defs := range [][]sessiontools.Tool{
		sessiontools.AgentTools(), sessiontools.SSHServerTools(), sessiontools.DossierTools(),
		localLoopTools(), sessiontools.RestartTools(), sessiontools.MachineUpdateTools(),
		sessiontools.AgentInstallTools(), sessiontools.AdminRunTools(), sessiontools.MachineEnrollTools(),
		sessiontools.CustomAgentTools(), sessiontools.SecretTools(false), sessiontools.ReleaseTools(),
		sessiontools.GroupTools(), sessiontools.PlanTools(), sessiontools.BotTools(),
	} {
		for _, tool := range defs {
			names = append(names, tool.Name)
		}
	}
	return names
})

func qualifyLocalTools(tools []mcpTool) []mcpTool {
	out := slices.Clone(tools)
	definitions := make([]sessiontools.Tool, len(tools))
	names := slices.Clone(localDescriptionNames())
	for i, tool := range tools {
		definitions[i] = sessiontools.Tool{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema}
		names = append(names, tool.Name)
	}
	for i, tool := range sessiontools.QualifyToolDescriptions(definitions, names) {
		out[i].Description = tool.Description
		out[i].InputSchema = tool.InputSchema
	}
	return out
}

func (s *mcpServer) localToolListResult(tools []mcpTool) map[string]any {
	tools = s.withRelaySkillEnum(s.plugins.amendToolDescriptions(s.teamSurfaceTools(tools)))
	if relay, ok := s.del.(interface{ unavailableMCPTools() map[string]bool }); ok {
		if hidden := relay.unavailableMCPTools(); len(hidden) > 0 {
			tools = slices.DeleteFunc(tools, func(tool mcpTool) bool { return hidden[tool.Name] })
		}
	}
	return map[string]any{"tools": tools}
}

func (s *mcpServer) withRelaySkillEnum(tools []mcpTool) []mcpTool {
	relay, ok := s.del.(interface{ SkillSections() []string })
	if !ok {
		return tools
	}
	sections := relay.SkillSections()
	if len(sections) == 0 {
		return tools
	}
	for i, tool := range tools {
		if tool.Name == sessiontools.GetSkill {
			schema := maps.Clone(tool.InputSchema)
			props, _ := schema["properties"].(map[string]any)
			section, _ := props["section"].(map[string]any)
			if section == nil {
				continue
			}
			props = maps.Clone(props)
			section = maps.Clone(section)
			section["enum"] = sections
			props["section"] = section
			schema["properties"] = props
			tools[i].InputSchema = schema
		}
	}
	return tools
}

func (s *mcpServer) teamSurfaceEnabled() bool {
	offer, ok := s.del.(interface{ TeamSurfaceEnabled() bool })
	return ok && offer.TeamSurfaceEnabled()
}

func (s *mcpServer) teamSurfaceTools(tools []mcpTool) []mcpTool {
	if !s.teamSurfaceEnabled() {
		return tools
	}
	out := make([]mcpTool, 0, len(tools))
	hidden := sessiontools.TeamHiddenTools()
	for _, tool := range tools {
		if _, exclude := hidden[sessiontools.Canonical(tool.Name)]; exclude {
			continue
		}
		view := sessiontools.TeamSurfaceTool(sessiontools.Tool{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema})
		tool.Description, tool.InputSchema = view.Description, view.InputSchema
		out = append(out, tool)
	}
	return out
}

// releaseToolsOffer 由 RelayLink 实现：relay 在 hello.ack 里下发了 wire.CapReleaseToolsV1。
type releaseToolsOffer interface{ ReleaseToolsOffered() bool }

func (s *mcpServer) releaseToolsOffered() bool {
	o, ok := s.del.(releaseToolsOffer)
	return ok && o.ReleaseToolsOffered()
}

// localLoopTools 是会话内本地 MCP 固定列出的推进闭环工具，不含发布推进：发布工具要看 relay 的结论
// （这个账号接入了发布才列，见 releaseToolsOffered），免得没接入的账号看到调不通的工具。
func localLoopTools() []sessiontools.Tool {
	all := sessiontools.LoopTools(false)
	out := make([]sessiontools.Tool, 0, len(all))
	for _, tool := range all {
		if !sessiontools.IsRelease(tool.Name) {
			out = append(out, tool)
		}
	}
	return out
}

// actionRoleForSession 是这个会话在行动里的角色（"" = 普通会话）。握手时只读记下的 relay 回答，
// 还没有回答就用起会话时 relay 签发的角色（SessionStart.ActionRole）；工具调用时现问 relay。
//
// 🔴 查不到不等于「不是执行体」。出错、状态不是 OK、回包解析不了，都不能落成 ""——
// 调用方只在角色为 worker 时才收紧工具面，空角色就是整张工具表。
// 所以查询失败时改看这条连接 hello 时绑定的身份凭据里的行动角色（daemon 起会话时记下，
// relay 签发、hello 自报改不了，见 mcpIdentity.actionRole）：会话属于某个行动，就按最严格的执行体档处理；
// 不属于任何行动的普通会话保持原样。
//
// 读的是连接**已绑定**的那份凭据（hello 时核对通过、挂在连接上下文里），不是现查登记表：
// 凭据作废后登记项没了，现查会把「已注销」误当成「从来不属于行动」。
// 本地记录只用来收紧，权威仍是 relay；行动角色为空的会话（主持、代号行动的分路、普通会话）
// 不受任何影响。
func (s *mcpServer) actionRoleForSession(ctx context.Context) wire.ActionRole {
	return s.sessionIdentity(ctx).role
}

// leadProfileToolNames 是**领队档**看得见的工具：只有查的。
//
// 🔴 这一档存在的理由是渐进式披露：机群里有哪些机器、那台是什么平台、某个目录在不在它上面、
// 某个项目记在哪儿——全是**按需**才需要的事实。预先摊进提示词，领队每拟一次计划都要为
// 并不需要的信息付上下文，而真要核实的那一台反而是过时快照。
//
// 🔴 一件「做」的都不给：relay 是唯一派发者（架构基线）。派发工具面在就整批退役过，
// 这里绝不借「领队要方便」把它捡回来。relay 侧还有一道方法白名单终判，这里是第一道。
var leadProfileToolNames = map[string]bool{
	sessiontools.TeamProposeMemory:   true,
	sessiontools.CheckAgentReadiness: true,
	// 摘录不够用时取全文。
	toolActionWorkReport: true,
	// 宿主上的端口 / 进程 / 容器核验：沙箱里看不见的，由 daemon 在宿主命名空间答。
	toolCheckHost:       true,
	toolDiagnoseDaemon:  true,
	toolListMachines:    true,
	toolCheckWorkspace:  true,
	toolLookupWorkspace: true,
	toolListWorkspaces:  true,
	// 记忆里那两件**只读**的也给：领队拟计划时该知道
	// 「这类活这个人通常交给谁」，那正是上下文层记着的东西。仍然一件「做」的都没有。
	toolMemoryOverview: true,
	toolMemorySearch:   true,
}

func (s *mcpServer) serviceToolsForHubAsTools(ctx context.Context) []mcpTool {
	if mcpSessionIDFrom(ctx) == "" || !s.mcpServicesOffered() {
		return nil
	}
	list, _ := s.mcpServicesFor(ctx)
	return mcpServiceCatalogTools(list)
}

func (s *mcpServer) botProfileTools() []mcpTool {
	pool := append(s.tools(), s.plugins.memoryTools(memoryLayerTools())...)
	definitions := [][]sessiontools.Tool{
		sessiontools.AgentTools(), sessiontools.DossierTools(), sessiontools.GroupTools(), sessiontools.BotTools(), {sessiontools.BotPostTool()},
	}
	for _, tools := range definitions {
		for _, tool := range tools {
			pool = append(pool, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
		}
	}
	seen := make(map[string]bool)
	filtered := make([]mcpTool, 0, len(pool))
	for _, tool := range pool {
		if sessiontools.BotToolAllowlist[tool.Name] && !seen[tool.Name] {
			filtered = append(filtered, tool)
			seen[tool.Name] = true
		}
	}
	return filtered
}

// leadProfileTools 从既有工具定义里筛出领队那几件，描述文本一字不改地复用——
// 同一个工具在两处各写一份描述，迟早会漂成两种说法。
func (s *mcpServer) leadProfileTools() []mcpTool {
	// 记忆与工作区工具从各工具定义收集，权限与任务角色无关，
	// 所以两套都要进池子，再按白名单筛、按名字去重。
	pool := append(s.tools(), actionToolsForRole(wire.ActionRoleOrchestrator, s.plugins)...)
	pool = append(pool, readinessMCPTools()...)
	pool = append(pool, s.plugins.memoryTools(memoryLayerTools())...)
	pool = append(pool, checkWorkspaceTool(), checkHostTool())
	out := make([]mcpTool, 0, len(leadProfileToolNames))
	seen := make(map[string]bool, len(leadProfileToolNames))
	for _, tool := range pool {
		if !leadProfileToolNames[tool.Name] || seen[tool.Name] {
			continue
		}
		seen[tool.Name] = true
		out = append(out, tool)
	}
	return out
}

// workerProfileToolNames 是**无人值守执行体**看得见的工具。
//
// 提交工作报告、向领队提问，以及干活前需要的只读事实：项目位置、本机运行条件、记忆。
// TUI 与 headless 使用同一保守权限集合，不因名单合一开放新的审阅、报告读取或远程目录检查。
// **一件派活的都没有**——执行体拿到 remote_agent / remote_shell
// 就等于绕开 relay 自己开分身，那条边界对领队和执行体是同一条。
var workerToolDenied = agenttext.T(agenttext.ZH, "d1.daemon.owner.1", nil)

var workerProfileToolNames = map[string]bool{
	sessiontools.ATUploadAttachment: true,
	toolActionSubmitReport:          true,
	toolActionRequestDecision:       true,
	// 残留核验的真实入口。
	toolCheckHost:      true,
	toolDiagnoseDaemon: true,
	// 事实层：这个项目记在哪台机器的哪个目录。
	toolLookupWorkspace: true,
	toolListWorkspaces:  true,
	// 上下文层的两件只读：这类活这个人通常怎么做。写记忆不给——执行体的产出是工作报告，
	// 不是结论，往记忆里写等于让它给自己的活下判断。
	toolMemoryOverview: true,
	toolMemorySearch:   true,
}

// workerProfileTools 与 leadProfileTools 同构：从既有工具定义里筛，描述一字不改地复用。
func (s *mcpServer) workerProfileTools() []mcpTool { return actionWorkerTools(s.plugins) }

// actionWorkerTools uses the same policy for discovery, profiles and direct calls.
func actionWorkerTools(plugins *daemonPluginSet) []mcpTool {
	pool := append((&mcpServer{}).tools(), actionWorkerToolDefinitions()...)
	pool = append(pool, atMCPTools()...)
	pool = append(pool, plugins.memoryTools(memoryLayerTools())...)
	pool = append(pool, checkWorkspaceTool(), checkHostTool())
	out := make([]mcpTool, 0, len(workerProfileToolNames))
	seen := make(map[string]bool)
	for _, tool := range pool {
		if !workerProfileToolNames[tool.Name] || seen[tool.Name] {
			continue
		}
		seen[tool.Name] = true
		out = append(out, tool)
	}
	return out
}

// memoryProfileToolNames 是**记忆档**看得见的工具：
// 记忆三层各自的那几件，一件派活的都没有。
//
// 🔴 提炼那次一次性调用此前**没有任何工具面**——而提示词却让它「正文自己去取」。
// 提示词与进程里的工具面是同一件事的两半，只改一半就等于让模型去找一个不存在的东西。
var memoryProfileToolNames = map[string]bool{
	sessiontools.TeamProposeMemory: true,
	// 事实层：这个项目记在哪台机器的哪个目录。
	toolLookupWorkspace: true,
	toolListWorkspaces:  true,
	toolCheckWorkspace:  true,
	// 上下文层：读出来的那四类结论。
	toolMemoryOverview: true,
	toolMemorySearch:   true,
	toolMemoryWrite:    true,
	toolMemoryUpdate:   true,
	toolMemoryForget:   true,
	// 归档层：上下文层的原始来源。
	toolArchiveList:         true,
	toolArchiveSearch:       true,
	toolArchiveRead:         true,
	toolArchiveMarkDigested: true,
}

// memoryProfileTools 从既有工具定义里筛出记忆那几件，描述文本一字不改地复用——
// 同一个工具在两处各写一份描述，迟早会漂成两种说法。
func (s *mcpServer) memoryProfileTools() []mcpTool {
	pool := append(s.tools(), s.plugins.memoryTools(memoryLayerTools())...)
	pool = append(pool, checkWorkspaceTool())
	out := make([]mcpTool, 0, len(memoryProfileToolNames))
	seen := make(map[string]bool, len(memoryProfileToolNames))
	for _, tool := range pool {
		if !memoryProfileToolNames[tool.Name] || seen[tool.Name] {
			continue
		}
		seen[tool.Name] = true
		out = append(out, tool)
	}
	return out
}

// checkWorkspaceTool 是「这个目录在那台机器上在不在」。
func checkWorkspaceTool() mcpTool {
	return mcpTool{
		Name:        toolCheckWorkspace,
		Annotations: sessiontools.ReadOnly(),
		Description: "问一台机器：这个目录在你上面存在吗？返回它认可的规范路径，或者说清为什么不行" +
			"（不存在、不是目录、不在授权范围内）。只读、不改任何东西。" +
			"派活之前拿不准某台机器上有没有这个工作区时用它——目录不存在的机器派过去会当场作废。" +
			"路径在不同机器上未必一样：同一个账号下 macOS 与 Linux 的目录结构本来就不同。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"machineId": map[string]any{
					"type":        "string",
					"description": "要问的那台机器（取自 list_machines）。",
				},
				"path": map[string]any{
					"type":        "string",
					"description": "要确认的目录绝对路径。",
				},
			},
			"required":             []string{"machineId", "path"},
			"additionalProperties": false,
		},
	}
}

func actionToolsForRole(role wire.ActionRole, plugins *daemonPluginSet) []mcpTool {
	if role == wire.ActionRoleWorker {
		return actionWorkerTools(plugins)
	}
	if role != wire.ActionRoleOrchestrator {
		return nil
	}
	// 🔴 领队的**派发工具面整批退役**。
	//
	// direct / route 压根不起领队；managed 里由 harness 自己派发——这正是本版的核心，
	// 把调度权从模型手里收回来。spawn_worker / cancel_worker / update_action_plan /
	// wait_for_inbox / ack_inbox / accept_work_report 因此失去全部调用方。
	//
	// **不保留兼容路径**：留着只会诱导将来又滑回「模型自己派活」。
	//
	// 留下的是读与问：读上下文、读资源快照、读工单、读收件箱、向人提问。
	// headless 领队本来就只做这几件事——它读完就产出计划，然后退出。
	return append([]mcpTool{
		{
			Name:        toolActionWorkReport,
			Annotations: sessiontools.ReadOnly(),
			Description: "读取本会话里某一步交回的**完整**报告：正文全文（界面与任务书里那份是前 8000 字的摘录）、" +
				"截断前总字数、证据引用、完成状态与评审结论。work_order_id 必填；attempt 不填取最新一次尝试。" +
				"只读；只能读同一个会话里的工单。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"work_order_id": map[string]any{"type": "string"},
					"attempt":       map[string]any{"type": "integer", "minimum": 1},
				},
				"required":             []string{"work_order_id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolActionContext,
			Annotations: sessiontools.ReadOnly(),
			Description: agenttext.T(agenttext.ZH, "d1.daemon.owner.2", nil) +
				"只返回引用和结构化元数据，不复制文档正文。",
			InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{}, "additionalProperties": false,
			},
		},
		{
			Name:        toolActionSnapshot,
			Annotations: sessiontools.ReadOnly(),
			Description: "读取当前会话的 owner-scoped 资源快照。返回机器/智能体在线与安装态、" +
				"会员/项目/机器/Agent/同账号各层 used、reserved、limit、remaining 与精确 blocker，" +
				"以及额度状态和排他租约；只读，不做目标选择，不暴露账号或 token。",
			InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{}, "additionalProperties": false,
			},
		},
		{
			Name:        toolActionList,
			Annotations: sessiontools.ReadOnly(),
			Description: "列出当前会话的持久 WorkOrder、依赖、固定目标、attempt、对话与状态。",
			InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{}, "additionalProperties": false,
			},
		},
	}, actionOrchestratorDecisionTools()...)
}

func actionOrchestratorDecisionTools() []mcpTool {
	return []mcpTool{
		{
			Name:        toolActionReadInbox,
			Annotations: sessiontools.ReadOnly(),
			Description: agenttext.T(agenttext.ZH, "d1.daemon.owner.3", nil) +
				"报告事件会附当前结构化 WorkReport，包括变更、证据、待决策项和 follow-up。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"after_seq":     map[string]any{"type": "integer", "minimum": 0},
					"include_acked": map[string]any{"type": "boolean"},
					"limit":         map[string]any{"type": "integer", "minimum": 1, "maximum": 32},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolActionRequestUserDecision,
			Annotations: sessiontools.Mutating(),
			Description: agenttext.T(agenttext.ZH, "d1.daemon.owner.4", nil) +
				agenttext.T(agenttext.ZH, "d1.daemon.owner.5", nil),
			InputSchema: decisionRequestInputSchema(),
		},
	}
}

func actionWorkerToolDefinitions() []mcpTool {
	stringArray := func(maxItems int) map[string]any {
		return map[string]any{
			"type": "array", "items": map[string]any{"type": "string"}, "maxItems": maxItems,
		}
	}
	genericProperties := map[string]any{
		"work_order_id":                map[string]any{"type": "string"},
		"expected_work_order_revision": map[string]any{"type": "integer", "minimum": 1},
		"expected_report_revision":     map[string]any{"type": "integer", "minimum": 0},
		"idempotency_key":              map[string]any{"type": "string"},
		"schema":                       map[string]any{"type": "string"},
	}
	genericProperties["completion_state"] = map[string]any{
		"type": "string", "enum": []string{"done", "partial", "blocked"},
		"description": "这一步做成什么样了：done = 做到了验收标准；partial = 只做了一部分；" +
			"blocked = 被挡住了，没做完。**必填**，而且要与正文一致——" +
			"正文里写着「未推送 / 未开 PR / 不放行 / 未完成」而这里填 done 的报告会被退回来（[v0.10.20 A4]）。",
	}
	// review_decision：这一步的产出是**对别人的活下的判断**时填它。
	//
	// 🔴 与 completion_state 不是一回事：一个审查节点把该审的都审完了，
	// 它的 completion_state 就是 done，而它的结论可能是「不放行」。
	// 那句结论此前只存在于正文里，要经「审查写进正文 → 领队读懂 → 领队填 redo」
	// 两次人工传递才变得成行为，第二次断了整条链就断。
	genericProperties["review_decision"] = map[string]any{
		"type": "string", "enum": []string{"accept", "changes"},
		"description": "只有当你这一步是**评审 / 验收别人的产出**时才填：" +
			"accept = 可以放行；changes = 不放行，要返工。" +
			agenttext.T(agenttext.ZH, "d1.daemon.owner.6", nil) +
			"所以别把它当成语气词，它是会真的让活重跑一遍的开关。不是评审就不要填。",
	}
	genericProperties["summary"] = map[string]any{"type": "string"}
	genericProperties["changes"] = map[string]any{
		"type": "array", "maxItems": 32,
		"items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"repo":    map[string]any{"type": "string"},
				"ref":     map[string]any{"type": "string"},
				"summary": map[string]any{"type": "string"},
			},
			"required":             []string{"repo", "ref", "summary"},
			"additionalProperties": false,
		},
	}
	genericProperties["evidence_refs"] = stringArray(64)
	genericProperties["decision_requests"] = stringArray(16)
	genericProperties["follow_ups"] = stringArray(32)
	genericProperties["result"] = map[string]any{
		"type": "object", "additionalProperties": true,
	}
	// Shared report/decision definitions; worker policy selects the complete tool surface.
	return []mcpTool{
		{
			Name:        toolActionWorkReport,
			Annotations: sessiontools.ReadOnly(),
			Description: "读取本会话里某一步交回的**完整**报告：正文全文（界面与任务书里那份是前 8000 字的摘录）、" +
				"截断前总字数、证据引用、完成状态与评审结论。work_order_id 必填；attempt 不填取最新一次尝试。" +
				"只读；只能读同一个会话里的工单。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"work_order_id": map[string]any{"type": "string"},
					"attempt":       map[string]any{"type": "integer", "minimum": 1},
				},
				"required":             []string{"work_order_id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolActionSubmitReport,
			Annotations: sessiontools.Mutating(),
			Description: "提交当前对话绑定的结构化报告。schema 与 result 的业务契约由调用产品声明；" +
				"workOrder/project/session/owner 由 relay 权威校验；" +
				agenttext.T(agenttext.ZH, "d1.daemon.owner.7", nil) +
				"调用方可省略 expected revision 使用本次权威对话快照，修订仍须使用新幂等键。",
			InputSchema: map[string]any{
				"type": "object", "properties": genericProperties,
				// 🔴 completion_state 进 required：
				// 它此前是可选的，而下游（自动裁决、给领队的第一行、界面）全都按它说话。
				// 「加一个字段，谁来写它——如果没人写，会不会有人发现它没被写」。
				"required": []string{
					"work_order_id", "idempotency_key", "schema", "completion_state",
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolActionRequestDecision,
			Annotations: sessiontools.Mutating(),
			Description: agenttext.T(agenttext.ZH, "d1.daemon.owner.8", nil) +
				agenttext.T(agenttext.ZH, "d1.daemon.owner.9", nil) +
				"worker 不能借此创建子任务或扩大权限。" +
				"要用户选一个目录时把 answer_kind 填成 workspace，界面会弹目录选择器；" +
				"这时 options 仍要给出别的出路（这个库这次先不动 / 结束这场会话）。",
			InputSchema: decisionRequestInputSchema(),
		},
	}
}

func decisionRequestInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"question": map[string]any{"type": "string"},
			"options": map[string]any{
				"type": "array", "items": map[string]any{"type": "string"}, "maxItems": 16,
			},
			// answer_kind：要用户**选一个目录**时填 workspace，界面会弹目录选择器。
			// 不填就是普通选项按钮。填了仍要给 options（「这个库这次先不动」「结束这场行动」
			// 这类出路得有地方放）。
			"answer_kind": map[string]any{
				"type": "string", "enum": []string{"workspace"},
			},
			"idempotency_key": map[string]any{"type": "string"},
		},
		"required":             []string{"question", "options", "idempotency_key"},
		"additionalProperties": false,
	}
}

func (s *mcpServer) fleetManifest() string {
	gen := s.catalogGeneration()
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	if s.fleet.gen != gen {
		return ""
	}
	return s.fleet.text
}

// manifestLabel 是用户在控制台「@机器」时会写的名字：与 web 一致优先 displayName，其次 hostname，回落 machineId。
func manifestLabel(m wire.RemoteMachineInfo) string {
	if m.DisplayName != "" {
		return m.DisplayName
	}
	if m.Hostname != "" {
		return m.Hostname
	}
	return m.MachineID
}

// renderFleetManifest 把机群渲成注入工具描述的清单块（纯函数，便于单测）。空机群返回空串（不追加噪声）。
// 约定写清：用户「@机器名」即指对应机器，调用时 machine 参数填 machineId（离线机器标注、仍可作为目标由目标机再判可达）。
func renderFleetManifest(machines []wire.RemoteMachineInfo) string {
	if len(machines) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【当前设备】用户说的「@机器名」就指下列对应机器；调用本工具时 machine 参数请填其 machineId：")
	for _, m := range machines {
		label := manifestLabel(m)
		state := "离线"
		if m.Online {
			state = "在线"
		}
		fmt.Fprintf(&b, "\n- @%s（machineId=%s，%s", label, m.MachineID, state)
		// label 用了 displayName 但 hostname 另有其名时，一并标出（用户也可能按主机名 @）。
		if m.Hostname != "" && !strings.EqualFold(m.Hostname, label) {
			fmt.Fprintf(&b, "，主机名 %s", m.Hostname)
		}
		if len(m.Agents) > 0 {
			fmt.Fprintf(&b, "，agent=[%s]", strings.Join(m.Agents, ", "))
		}
		b.WriteString("）")
	}
	b.WriteString(agenttext.T(agenttext.ZH, "runtime.fleet.refresh_note", nil))
	return b.String()
}

// handleToolsCall 解出 tools/call 参数、按名路由到对应跨机委派、把结果格式化成 MCP tool result。
func (s *mcpServer) handleToolsCall(ctx context.Context, req rpcRequest) ([]byte, bool) {
	return s.handleLocalArgumentCall(ctx, req)
}

func (s *mcpServer) handleCheckedToolsCall(ctx context.Context, req rpcRequest) ([]byte, bool) {
	var p toolCallParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return s.encode(req.ID, nil, &rpcError{Code: rpcErrInvalidParams, Message: "invalid params: " + err.Error()})
	}
	if mcpServiceToolPattern.MatchString(p.Name) || p.Name == sessiontools.CallMCPTool {
		if secretEgressArgsHit(mcpSessionIDFrom(ctx), p.Arguments) {
			return s.encode(req.ID, textResult(secretArgsRejected, true), nil)
		}
		return s.encode(req.ID, s.callServiceTool(ctx, p.Name, p.Arguments), nil)
	}
	if hub := s.sessionHub(ctx); hub != nil {
		if secretEgressArgsHit(mcpSessionIDFrom(ctx), p.Arguments) {
			return s.encode(req.ID, textResult(secretArgsRejected, true), nil)
		}
		entry := p.Name == "search_tools" || p.Name == "load_tools" || p.Name == "call_tool" || p.Name == "get_skill"
		if entry || (strings.Contains(p.Name, "_") && !strings.HasPrefix(p.Name, "kite_") && strings.HasPrefix(p.Name, strings.Split(p.Name, "_")[0]+"_") && daemonext.IsHubProductName(p.Name)) {
			return s.encode(req.ID, hub.ToolsCall(ctx, hubLocal{s}, p.Name, p.Arguments), nil)
		}
	}
	// Normalize before profile and role gates. Renamed tools return their canonical replacement.
	var normalizeErr error
	var renames sessiontools.ToolRenames
	if s.plugins != nil {
		renames = s.plugins.toolRenames
	}
	p.Name, normalizeErr = renames.NormalizeCall(p.Name)
	if normalizeErr != nil {
		result := textResult(normalizeErr.Error(), true)
		var renamed *sessiontools.RenamedToolError
		if errors.As(normalizeErr, &renamed) {
			result.StructuredContent = map[string]any{"code": sessiontools.ErrToolRenamed, "use": renamed.Use}
		}
		return s.encode(req.ID, result, nil)
	}
	if p.Name == "kite_confirm_storage_cleanup" {
		return s.encode(req.ID, textResult("storage_confirm_requires_user", true), nil)
	}
	// ⑥ MCP 参数守卫：参数里带了交给会话的值（任一变形）就不发出——任何工具都一样，
	// 智能体把值写进 remote_shell 的命令、记忆或报告，值就离开了这台电脑。
	if secretEgressArgsHit(mcpSessionIDFrom(ctx), p.Arguments) {
		return s.encode(req.ID, textResult(secretArgsRejected, true), nil)
	}
	if s.teamSurfaceEnabled() && sessiontools.IsTeamHiddenTool(p.Name) {
		return s.encode(req.ID, textResult("unknown_tool", true), nil)
	}
	if s.del == nil { // 未接发起方（不应发生）：诚实工具错误，不 panic。
		return s.encode(req.ID, textResult("kite: 内部错误——跨机委派发起方未就绪", true), nil)
	}
	profile := mcpToolProfileFrom(ctx)
	if profile == wire.ToolProfileBot {
		if !sessiontools.BotToolAllowlist[p.Name] {
			return s.encode(req.ID, textResult(sessiontools.CodeBotToolNotAllowed, true), nil)
		}
		if link, ok := s.del.(*RelayLink); !ok || !link.botsCap.Load() {
			return s.encode(req.ID, textResult("mcp_feature_off", true), nil)
		}
		return s.encode(req.ID, s.callActionTool(ctx, p.Name, p.Arguments), nil)
	}
	if mcpGuideTool(p.Name) && profile != wire.ToolProfileLead && profile != wire.ToolProfileMemory && s.mcpServicesOffered() {
		return s.encode(req.ID, s.callActionTool(ctx, p.Name, p.Arguments), nil)
	}
	// 领队档只放行它那几件查询工具。
	//
	// 🔴 tools/list 里没给的东西，模型仍然可能凭训练记忆直接叫名字调用——**清单不是闸门**。
	// 这里是 daemon 侧那道闸；relay 侧还有一道方法白名单终判。两道都在，是因为这条边界
	// 兜的正是「relay 是唯一派发者」：一旦漏了，领队就能绕过 harness 自己起活。
	switch profile {
	case wire.ToolProfileLead:
		if !leadProfileToolNames[p.Name] {
			return s.encode(req.ID, textResult(
				"这次调用只有查询工具可用（设备、目录、项目位置）；派活由云鸢按你的计划安排。", true), nil)
		}
	case wire.ToolProfileMemory:
		// 记忆档同理：这次调用是来整理记忆的，只给记忆三层那些工具。
		if !memoryProfileToolNames[p.Name] {
			return s.encode(req.ID, textResult(
				"这次调用只有记忆与归档相关的工具可用。", true), nil)
		}
	case wire.ToolProfileWorker:
		// 执行体档：清单不是闸门（模型可能凭训练记忆直接叫名字），这里是 daemon 侧那道闸。
		// 尤其挡住派活那几件——执行体拿到它们就等于绕开 relay 自己开分身。
		if !workerProfileToolNames[p.Name] {
			return s.encode(req.ID, textResult(
				workerToolDenied, true), nil)
		}
	}
	// Discovery and invocation share one worker policy, including headless profiles.
	if s.actionRoleForSession(ctx) == wire.ActionRoleWorker && !workerProfileToolNames[p.Name] && !(p.Name == toolDSHAskUser && s.dshAskAvailable(ctx)) {
		return s.encode(
			req.ID,
			textResult(workerToolDenied, true),
			nil,
		)
	}

	if sessiontools.IsMCPServiceRead(p.Name) || sessiontools.IsMCPServicePreview(p.Name) {
		if !s.mcpServicesOffered() {
			return s.encode(req.ID, textResult("mcp_feature_off", true), nil)
		}
		return s.encode(req.ID, s.callActionTool(ctx, p.Name, p.Arguments), nil)
	}
	if p.Name == toolDiagnoseDaemon || daemonChecksArguments(p.Name, p.Arguments) {
		normalized, notes, argErr := s.checkLocalArguments(ctx, p)
		if dst, ok := ctx.Value(localArgumentNotesKey{}).(*[]string); ok {
			*dst = notes
		}
		if argErr != nil {
			result := textResult(argErr.Message(), true)
			result.StructuredContent = argErr
			return s.encode(req.ID, result, nil)
		}
		p.Arguments = normalized
	}
	// 行动代号与续接（牵线 J3）：十一件工具原样转给 relay；put_action_doc 的 localPath 在本机先读成 content / 分块上传。
	if method := sessiontools.GroupToolForMethod(p.Name); method != "" {
		if link, ok := s.del.(*RelayLink); !ok || !link.groupsCap.Load() {
			return s.encode(req.ID, textResult("not_offered", true), nil)
		}
		return s.encode(req.ID, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if method := sessiontools.BotToolForMethod(p.Name); method != "" {
		if link, ok := s.del.(*RelayLink); !ok || !link.botsCap.Load() || method == sessiontools.BotPost || s.actionRoleForSession(ctx) != "" {
			return s.encode(req.ID, textResult("not_offered", true), nil)
		}
		return s.encode(req.ID, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if method := sessiontools.AgentInstallToolForMethod(p.Name); method != "" {
		if !s.localSessionCaps(ctx).canInstall {
			return s.encode(req.ID, textResult(localSessionOnlyText(), true), nil)
		}
		return s.encode(req.ID, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if method := sessiontools.AdminRunToolForMethod(p.Name); method != "" {
		if !s.localSessionCaps(ctx).canInstall {
			return s.encode(req.ID, textResult("scope_denied", true), nil)
		}
		return s.encode(req.ID, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if method := sessiontools.CustomAgentToolForMethod(p.Name); method != "" {
		if !s.localSessionCaps(ctx).canEnroll {
			return s.encode(req.ID, textResult(localSessionOnlyText(), true), nil)
		}
		return s.encode(req.ID, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if method := sessiontools.MachineEnrollToolForMethod(p.Name); method != "" {
		if !s.localSessionCaps(ctx).canEnroll {
			return s.encode(req.ID, textResult(localSessionOnlyText(), true), nil)
		}
		return s.encode(req.ID, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if method := sessiontools.MachineUpdateMethod(p.Name); method != "" {
		if !s.localRestartToolsAllowed(ctx) {
			return s.encode(req.ID, textResult(localSessionOnlyText(), true), nil)
		}
		return s.encode(req.ID, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if sessiontools.IsSSHServerTool(p.Name) {
		return s.encode(req.ID, s.callActionTool(ctx, p.Name, p.Arguments), nil)
	}
	if sessiontools.IsAgentKey(p.Name) {
		return s.encode(req.ID, s.callActionTool(ctx, sessiontools.LoopMethod(p.Name), p.Arguments), nil)
	}
	if result, ok := s.plugins.callLocalTool(s, ctx, p.Name, p.Arguments); ok {
		return s.encode(req.ID, result, nil)
	}
	if sessiontools.IsDossier(p.Name) {
		return s.encode(req.ID, s.callDossierTool(ctx, p.Name, p.Arguments), nil)
	}
	switch p.Name {
	case sessiontools.ATStageAttachment, sessiontools.ATUploadAttachment:
		return s.encode(req.ID, s.callATAttachment(ctx, p.Name, p.Arguments), nil)
	case toolDSHAskUser:
		return s.encode(req.ID, s.callDSHAsk(ctx, p.Arguments), nil)
	case sessiontools.List, sessiontools.Get, sessiontools.Content, sessiontools.Pending, sessiontools.Screen,
		sessiontools.CheckAgentReadiness,
		sessiontools.Changes, sessiontools.FileDiff, sessiontools.RunCommand, sessiontools.ListStaged,
		sessiontools.EditStaged, sessiontools.DeleteStaged, sessiontools.SendStagedNow, sessiontools.MergeStaged, sessiontools.UndoStagedMerge, sessiontools.ResumeStaged, sessiontools.OpenDeviceShell,
		sessiontools.Send, sessiontools.SendQueuedNow, sessiontools.Reply, sessiontools.Start, sessiontools.Input, sessiontools.Interrupt, sessiontools.Withdraw,
		sessiontools.Menu, sessiontools.Close, sessiontools.Remove, sessiontools.Resume, sessiontools.Rename,
		sessiontools.SwitchModel, sessiontools.CancelSwitch,
		sessiontools.ListHistory, sessiontools.SearchHistory, sessiontools.ReadConversation, sessiontools.ReadConversationFile, sessiontools.ListConversationUtterances:
		return s.encode(req.ID, s.callActionTool(ctx, p.Name, p.Arguments), nil)
	case sessiontools.ReadReviewImage, sessiontools.GetDecision, sessiontools.ListDecisions, sessiontools.WithdrawDecision, sessiontools.RetryDecision,
		sessiontools.NotifyUser, sessiontools.WaitEvents, sessiontools.HandoffTask, sessiontools.EndAction, sessiontools.ListMemberEvents, sessiontools.SetMemberEvents, sessiontools.SetDispatchNotify, sessiontools.ReportStatus,
		sessiontools.ListActionOptions, sessiontools.StartCompanion, sessiontools.RefreshModelOptions,
		sessiontools.GetDispatchPolicy, sessiontools.UpdateDispatchPolicy,
		sessiontools.GrantActionDispatch, sessiontools.RevokeActionGrant, sessiontools.SetActionConcurrency,
		sessiontools.ListAccountDeletionFailures, sessiontools.RedeliverAccountDeletion,
		sessiontools.GetActionDefaults, sessiontools.SetActionDefaults,
		sessiontools.ListActionDevices, sessiontools.PreviewMachineRestart, sessiontools.RestartMachine, sessiontools.GetMachineRestartResult,
		sessiontools.ListCreatorComputers, sessiontools.GetUIPreferences, sessiontools.SetUIPreferences,
		sessiontools.ListRules, sessiontools.WriteRule, sessiontools.UpdateRule, sessiontools.MergeRules, sessiontools.RetireRule, sessiontools.RestoreRule, sessiontools.RecordRuleRecurrence,
		sessiontools.ReleaseList, sessiontools.ReleaseGates, sessiontools.ReleaseRehearse, sessiontools.ReleaseQuote,
		sessiontools.ReleaseRequest, sessiontools.ReleaseStatus, sessiontools.ReleasePause, sessiontools.ReleaseRollbackRequest:
		// 原样转给 relay（守门、限频、审计都在那边），方法名去掉 kite_ 前缀。
		return s.encode(req.ID, s.callActionTool(ctx, sessiontools.LoopMethod(p.Name), p.Arguments), nil)
	case toolListActions:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodListActions, p.Arguments), nil)
	case toolGetAction:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodGetAction, p.Arguments), nil)
	case toolListMachines:
		return s.encode(req.ID, s.callListMachines(ctx, p.Arguments), nil)
	case toolRemoteShell:
		return s.encode(req.ID, s.callRemoteShell(ctx, p.Arguments), nil)
	case toolRemoteAgent:
		return s.encode(req.ID, s.callRemoteAgent(ctx, p.Arguments), nil)
	case toolRemotePutFile:
		return s.encode(req.ID, s.callRemotePutFile(ctx, p.Arguments), nil)
	case toolRemoteReadFile:
		return s.encode(req.ID, s.callRemoteReadFile(ctx, p.Arguments), nil)
	case toolRequestAttach:
		return s.encode(req.ID, s.callRequestAttach(ctx, p.Arguments), nil)
	case toolRequestReview:
		return s.encode(req.ID, s.callRequestReview(ctx, p.Arguments), nil)
	case toolActionContext:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodGetContext, p.Arguments), nil)
	case toolActionWorkReport:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodGetWorkReport, p.Arguments), nil)
	case toolActionSnapshot:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodGetResourceSnapshot, p.Arguments), nil)
	case toolActionList:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodListWorkOrders, p.Arguments), nil)
	case toolActionUpdatePlan:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodUpdatePlan, p.Arguments), nil)
	case toolActionSpawn:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodSpawnWorker, p.Arguments), nil)
	case toolActionCancel:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodCancelWorker, p.Arguments), nil)
	case toolActionReadInbox:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodReadInbox, p.Arguments), nil)
	case toolActionWaitInbox:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodWaitInbox, p.Arguments), nil)
	case toolActionAckInbox:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodAckInbox, p.Arguments), nil)
	case toolActionAcceptReport:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodAcceptWorkReport, p.Arguments), nil)
	case toolActionRequestUserDecision:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodRequestUserDecision, p.Arguments), nil)
	case toolActionSubmitReport:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodSubmitWorkReport, p.Arguments), nil)
	case toolActionRequestDecision:
		return s.encode(req.ID, s.callActionTool(ctx, actionMethodRequestDecision, p.Arguments), nil)
	case toolCheckWorkspace:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodCheckWorkspace, p.Arguments), nil)
	case toolCheckHost:
		return s.encode(req.ID, s.callCheckHost(ctx, p.Arguments), nil)
	case toolDiagnoseDaemon:
		return s.encode(req.ID, callDiagnoseDaemon(), nil)
	case toolAskToShow:
		if !s.debugPagesOffered() {
			return s.encode(req.ID, textResult("tunnel.unconfigured", true), nil)
		}
		return s.encode(req.ID, s.callAskToShow(ctx, p.Arguments), nil)
	case toolLookupWorkspace:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodLookupWorkspace, p.Arguments), nil)
	case toolListWorkspaces:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodListWorkspaces, p.Arguments), nil)
	case toolRememberWorkspace:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodRememberWorkspace, p.Arguments), nil)
	case toolMemorySearch:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodSearch, p.Arguments), nil)
	case sessiontools.TeamProposeMemory:
		if !s.plugins.localToolOffered(sessiontools.TeamProposeMemory) {
			return s.encode(req.ID, textResult("not_offered", true), nil)
		}
		return s.encode(req.ID, s.callActionTool(ctx, sessiontools.TeamProposeMemory, p.Arguments), nil)
	case toolMemoryWrite:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodWrite, p.Arguments), nil)
	case toolMemoryForget:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodForget, p.Arguments), nil)
	case toolMemoryUpdate:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodUpdate, p.Arguments), nil)
	case toolMemoryOverview:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodOverview, p.Arguments), nil)
	case toolArchiveList:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodArchiveList, p.Arguments), nil)
	case toolArchiveSearch:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodArchiveSearch, p.Arguments), nil)
	case toolArchiveRead:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodArchiveRead, p.Arguments), nil)
	case toolArchiveMarkDigested:
		return s.encode(req.ID, s.callActionTool(ctx, memoryMethodArchiveMarkDigested, p.Arguments), nil)
	default:
		// 本地工具已先行分派。适用的对话清单按需刷新后，才确认剩余工具名是否未知。
		found, listUnavailable := s.conversationToolForCall(ctx, p.Name)
		if listUnavailable {
			message := agenttext.T(s.agentLocale(ctx), "mcp.conversation.tools_unavailable", nil)
			return s.encode(req.ID, textResult(message, true), nil)
		}
		if found {
			return s.encode(req.ID, s.callActionTool(ctx, p.Name, p.Arguments, true), nil)
		}
		return s.encode(req.ID, textResult("kite: 未知工具 "+p.Name, true), nil)
	}
}

func (s *mcpServer) callActionTool(
	ctx context.Context,
	method string,
	arguments json.RawMessage,
	contributed ...bool,
) toolResult {
	sessionID := mcpSessionIDFrom(ctx)
	if sessionID == "" {
		return textResult("会话工具需要对话上下文", true)
	}
	if method == actionMethodSubmitWorkReport {
		prepared, err := s.prepareStructuredResult(ctx, sessionID, arguments)
		if err != nil {
			return textResult("会话工具调用失败："+humanTransportErr(err), true)
		}
		arguments = prepared
	}
	response, err := s.del.ActionCall(ctx, sessionID, method, arguments)
	if err != nil {
		return textResult("会话工具调用失败："+humanTransportErr(err), true)
	}
	if response.Status != wire.ActionToolStatusOK {
		message := response.Message
		if message == "" {
			message = response.ErrorCode
		}
		result := textResult("会话工具调用失败："+message, true)
		detail := response.Detail
		if len(contributed) > 0 && contributed[0] && response.ErrorCode != "" {
			fields := map[string]json.RawMessage{}
			if len(detail) == 0 || (json.Unmarshal(detail, &fields) == nil && fields != nil) {
				if _, exists := fields["error"]; !exists {
					fields["error"], _ = json.Marshal(response.ErrorCode)
					detail, _ = json.Marshal(fields)
				}
			}
		}
		if len(detail) > 0 {
			result.StructuredContent = detail
		}
		result.Meta = response.Meta
		return result
	}
	if len(response.Data) == 0 {
		result := textResult("{}"+actionToolMessageSuffix(response.Message), false)
		result.Meta = response.Meta
		return result
	}
	if method == sessiontools.MethodReadReviewImage {
		var imageResult toolResult
		if json.Unmarshal(response.Data, &imageResult) != nil {
			return textResult(agenttext.T(agenttext.ZH, "review.mcp_server.1", nil), true)
		}
		imageResult.Meta = response.Meta
		return imageResult
	}
	var pretty any
	if json.Unmarshal(response.Data, &pretty) != nil {
		return textResult("会话工具响应格式异常", true)
	}
	formatted, err := json.MarshalIndent(pretty, "", "  ")
	if err != nil {
		return textResult("会话工具响应格式异常", true)
	}
	result := textResult(string(formatted)+actionToolMessageSuffix(response.Message), false)
	result.Meta = response.Meta
	return result
}

// Success Message carries relay-owned notices outside the journaled JSON data.
func actionToolMessageSuffix(message string) string {
	if message == "" {
		return ""
	}
	return "\n" + message
}

func (s *mcpServer) prepareStructuredResult(
	ctx context.Context,
	sessionID string,
	arguments json.RawMessage,
) (json.RawMessage, error) {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(arguments, &envelope) != nil {
		return nil, errors.New("报告参数必须是 JSON 对象")
	}
	result, hasResult := envelope["result"]
	if !hasResult {
		return arguments, nil
	}
	var schema, workOrderID string
	if json.Unmarshal(envelope["schema"], &schema) != nil ||
		json.Unmarshal(envelope["work_order_id"], &workOrderID) != nil {
		return nil, errors.New("报告 schema/work_order_id 无效")
	}
	// Legacy report contracts without the generic envelope remain inline until their own
	// retirement plan. A caller-defined structured report always has completion_state.
	if len(envelope["completion_state"]) == 0 {
		return arguments, nil
	}
	trimmed := bytes.TrimSpace(result)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, errors.New("结构化 result 必须是合法 JSON 对象")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return nil, err
	}
	body := compact.Bytes()
	if int64(len(body)) > wire.DefaultActionResultMaxBytes {
		return nil, errors.New("result_too_large: 结构化结果超过默认 64 MiB 防御上限，请改走工件")
	}
	digest := sha256.Sum256(body)
	sha := hex.EncodeToString(digest[:])
	uploader, ok := s.del.(actionResultUploader)
	if !ok {
		return nil, errors.New("当前 daemon 未提供结构化结果上传通道")
	}
	prepareArgs, _ := json.Marshal(map[string]any{
		"work_order_id": workOrderID, "schema": schema,
		"sha256": sha, "size_bytes": len(body),
	})
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		response, err := s.del.ActionCall(
			ctx, sessionID, actionMethodPrepareResultUpload, prepareArgs,
		)
		if err != nil {
			lastErr = err
			continue
		}
		if response.Status != wire.ActionToolStatusOK {
			message := strings.TrimSpace(response.Message)
			code := strings.TrimSpace(response.ErrorCode)
			if code != "" && message != "" {
				message = code + ": " + message
			} else if code != "" {
				message = code
			}
			if message == "" {
				message = "result_upload_failed"
			}
			return nil, errors.New(message)
		}
		var coordinates struct {
			PutURL string `json:"putUrl"`
		}
		if json.Unmarshal(response.Data, &coordinates) != nil {
			return nil, errors.New("结构化结果上传坐标格式异常")
		}
		lastErr = uploader.UploadActionResult(
			ctx, sessionID, workOrderID, schema, sha,
			int64(len(body)), coordinates.PutURL, body,
		)
		if lastErr != nil {
			lastErr = safePresignedPutError(lastErr)
		}
		if lastErr == nil {
			delete(envelope, "result")
			envelope["result_ref"], _ = json.Marshal(map[string]any{
				"sha256": sha, "size_bytes": len(body),
			})
			return json.Marshal(envelope)
		}
	}
	if lastErr != nil {
		// Presigned PUT errors have crossed the credential boundary above and retain
		// only a stable class plus actionable guidance, never the signed URL/cause.
		return nil, lastErr
	}
	return nil, errors.New("result_upload_failed: 结构化结果上传失败，请稍后重试")
}

func (s *mcpServer) callListMachines(ctx context.Context, args json.RawMessage) toolResult {
	var q struct {
		Purpose string `json:"purpose"`
	}
	if len(args) > 0 && json.Unmarshal(args, &q) != nil {
		return textResult("list_machines 参数无效", true)
	}
	q.Purpose = strings.TrimSpace(q.Purpose)
	if len(q.Purpose) > 64 {
		return textResult("list_machines 的 purpose 太长", true)
	}
	if mcpToolProfileFrom(ctx) == wire.ToolProfileLead {
		return s.callEffectiveActionMachines(ctx)
	}
	resp, err := s.del.RemoteList(ctx)
	if err != nil {
		return textResult("list_machines 失败："+humanTransportErr(err), true)
	}
	if resp.Error != "" {
		return textResult("list_machines 失败："+resp.Error, true)
	}
	machines := resp.Machines
	if q.Purpose != "" {
		filtered := make([]wire.RemoteMachineInfo, 0, len(machines))
		for _, m := range machines {
			if machineHasPurpose(m, q.Purpose) {
				filtered = append(filtered, m)
			}
		}
		machines = filtered
	}
	return textResult(formatMachines(machines), false)
}

// callEffectiveActionMachines 让一次性领队的发现工具与计划提示、派发使用同一份 relay 投影。
// 这里绝不在失败时回落 RemoteList：回落会把刚被排班/额度/claims 排除的目标重新泄给模型。
func (s *mcpServer) callEffectiveActionMachines(ctx context.Context) toolResult {
	if s.del == nil || mcpSessionIDFrom(ctx) == "" {
		return textResult("list_machines 失败：当前会话身份不可用", true)
	}
	response, err := s.del.ActionCall(
		ctx, mcpSessionIDFrom(ctx), actionMethodGetResourceSnapshot, json.RawMessage(`{}`),
	)
	if err != nil {
		return textResult("list_machines 失败："+humanTransportErr(err), true)
	}
	if response.Status != wire.ActionToolStatusOK {
		return textResult("list_machines 失败：当前有效会话范围不可用", true)
	}
	var snapshot struct {
		Targets []struct {
			MachineID string `json:"machineId"`
			Agent     string `json:"agent"`
			Online    bool   `json:"online"`
		} `json:"targets"`
	}
	if json.Unmarshal(response.Data, &snapshot) != nil {
		return textResult("list_machines 失败：有效会话范围格式无效", true)
	}
	machines := make([]wire.RemoteMachineInfo, 0, len(snapshot.Targets))
	byID := make(map[string]int, len(snapshot.Targets))
	for _, target := range snapshot.Targets {
		if target.MachineID == "" || target.Agent == "" || !target.Online {
			continue
		}
		index, found := byID[target.MachineID]
		if !found {
			byID[target.MachineID] = len(machines)
			machines = append(machines, wire.RemoteMachineInfo{
				MachineID: target.MachineID, Online: true, Agents: []string{target.Agent},
			})
			continue
		}
		seen := false
		for _, agent := range machines[index].Agents {
			if agent == target.Agent {
				seen = true
				break
			}
		}
		if !seen {
			machines[index].Agents = append(machines[index].Agents, target.Agent)
		}
	}
	return textResult(formatMachines(machines), false)
}

func (s *mcpServer) callRemoteShell(ctx context.Context, args json.RawMessage) toolResult {
	var a struct {
		Machine        string  `json:"machine"`
		Command        string  `json:"command"`
		Workdir        string  `json:"workdir"`
		TimeoutSeconds float64 `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return textResult("run_remote_shell 参数无效："+err.Error(), true)
	}
	if strings.TrimSpace(a.Machine) == "" || strings.TrimSpace(a.Command) == "" {
		return textResult("run_remote_shell 需要 machine 与 command 两个必填参数", true)
	}
	if a.TimeoutSeconds > 3600 || (a.TimeoutSeconds > 0 && a.TimeoutSeconds < 0.001) {
		return textResult("执行时限正值须为 0.001 到 3600 秒；省略或不大于零时为 60 秒", true)
	}
	var timeout time.Duration
	if a.TimeoutSeconds > 0 {
		timeout = time.Duration(a.TimeoutSeconds * float64(time.Second))
	}
	resp, err := s.del.RemoteExec(ctx, a.Machine, a.Command, strings.TrimSpace(a.Workdir), timeout)
	if err != nil {
		return textResult("run_remote_shell 失败："+humanTransportErr(err), true)
	}
	switch resp.Status {
	case wire.RemoteStatusOK:
		var b strings.Builder
		fmt.Fprintf(&b, "跨机命令已在 %s 执行完成，退出码 %d。\n", a.Machine, resp.ExitCode)
		if resp.EffectiveTimeoutMs > 0 {
			fmt.Fprintf(&b, "本次执行时限 %g 秒。\n", float64(resp.EffectiveTimeoutMs)/1000)
		}
		if resp.OutputIncomplete {
			b.WriteString("父进程已结束，子进程仍占用输出通道；已停止等待，输出可能不完整。\n")
		}
		if resp.Stdout != "" {
			b.WriteString("stdout:\n" + resp.Stdout + "\n")
		}
		if resp.Stderr != "" {
			b.WriteString("stderr:\n" + resp.Stderr + "\n")
		}
		return appendShellSizeHint(textResult(strings.TrimRight(b.String(), "\n"), resp.ExitCode != 0), len(a.Command))
	default:
		detail := resp.Error
		switch resp.Error {
		case "shell_owner_only":
			detail += "：" + agenttext.T(agenttext.ZH, "relay.shell.owner_only", nil)
		case "shell_disabled":
			detail += "：" + agenttext.T(agenttext.ZH, "relay.shell.disabled", nil)
		case "agent_shell_not_allowed":
			detail += "：" + agenttext.T(agenttext.ZH, "relay.shell.agent_not_allowed", nil)
		}
		res := remoteNonOKResult("跨机 shell", a.Machine, resp.Status, detail)
		if len(res.Content) > 0 {
			if resp.EffectiveTimeoutMs > 0 {
				res.Content[0].Text += fmt.Sprintf("\n本次执行时限 %g 秒；退出码 %d（-1 表示未取得正常退出码）。", float64(resp.EffectiveTimeoutMs)/1000, resp.ExitCode)
			}
			if resp.OutputIncomplete {
				res.Content[0].Text += "\n输出可能不完整。"
			}
			if resp.Stdout != "" {
				res.Content[0].Text += "\nstdout:\n" + resp.Stdout
			}
			if resp.Stderr != "" {
				res.Content[0].Text += "\nstderr:\n" + resp.Stderr
			}
		}
		return appendShellSizeHint(res, len(a.Command))
	}
}

// appendShellSizeHint 为超过软上限的 run_remote_shell 命令追加提示。
// 内联大文件会拖慢终端渲染，因此提示使用文件传输入口。
// **只提示不硬拒**（免误伤合法长命令），isError 不动。
func appendShellSizeHint(res toolResult, cmdLen int) toolResult {
	if cmdLen <= remoteShellCommandSoftLimit || len(res.Content) == 0 {
		return res
	}
	hint := fmt.Sprintf(
		"\n\n〔kite 提示〕本次 command 长达 %d 字节（超 %dKB 软上限）——若你是在把文件内容内联进命令"+
			"（base64 / heredoc）跨机重建或回读文件，请改用 put_remote_file / read_remote_file 走文件通道："+
			"内联巨块会灌爆终端渲染与传输链路。", cmdLen, remoteShellCommandSoftLimit>>10)
	res.Content[len(res.Content)-1].Text += hint
	return res
}

// callRemotePutFile 处理 put_remote_file：内容经会话作用域
// OSS 通道上行 → relay 授权 → 目标机沙箱落盘。发起会话 id 从连接 ctx 取（MCP 桥 hello 绑定）。
//
// 两个内容入口互斥：source_path 由 daemon 自己开盘读本机文件（字节不经模型输出，二进制与大产物只有
// 这条走得通），content 收调用方现写的短文本。都给不知道以谁为准，都不给没有内容可传——两种都诚实拒
// 并说清该怎么改，不猜一个默认。
func (s *mcpServer) callRemotePutFile(ctx context.Context, args json.RawMessage) toolResult {
	var a struct {
		Machine    string  `json:"machine"`
		Path       string  `json:"path"`
		Content    *string `json:"content"` // 指针：显式给空串是合法的「写一个空文件」，与「没给」不同
		SourcePath string  `json:"source_path"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return textResult("put_remote_file 参数无效："+err.Error(), true)
	}
	if strings.TrimSpace(a.Machine) == "" || strings.TrimSpace(a.Path) == "" {
		return textResult("put_remote_file 需要 machine 与 path 两个必填参数", true)
	}
	src := strings.TrimSpace(a.SourcePath)
	if a.Content != nil && src != "" {
		return textResult("put_remote_file 的 content 与 source_path 只能给一个："+
			"内容要么由你现写（content），要么由云鸢从本机读盘（source_path）", true)
	}
	if a.Content == nil && src == "" {
		return textResult("put_remote_file 需要内容来源："+
			"送本机已有的文件用 source_path（二进制 / 大文件走这条），现写短文本用 content", true)
	}
	sid := mcpSessionIDFrom(ctx)
	if sid == "" {
		return textResult("put_remote_file 需要对话上下文（本连接未绑定云鸢对话），无法建立对话作用域传输通道", true)
	}
	if src != "" {
		resp, n, err := s.del.RemotePutFileFrom(ctx, sid, a.Machine, a.Path, src)
		if err != nil {
			return textResult("put_remote_file 失败："+humanTransportErr(err), true)
		}
		if resp.Status != wire.RemoteStatusOK {
			return remoteNonOKResult("跨机写文件", a.Machine, resp.Status, resp.Error)
		}
		p := resp.Path
		if p == "" {
			p = a.Path
		}
		return textResult(fmt.Sprintf("已把本机 %s（%d 字节）送到 %s:%s；字节由云鸢直接读盘传输，未经过这次对话。",
			src, n, a.Machine, p), false)
	}
	resp, err := s.del.RemotePutFile(ctx, sid, a.Machine, a.Path, []byte(*a.Content))
	if err != nil {
		return textResult("put_remote_file 失败："+humanTransportErr(err), true)
	}
	switch resp.Status {
	case wire.RemoteStatusOK:
		p := resp.Path
		if p == "" {
			p = a.Path
		}
		return textResult(fmt.Sprintf("已写入 %s:%s（%d 字节，经对话文件通道传输，未占用终端）。", a.Machine, p, len(*a.Content)), false)
	default:
		return remoteNonOKResult("跨机写文件", a.Machine, resp.Status, resp.Error)
	}
}

// callRemoteReadFile 处理 read_remote_file：目标机沙箱读 →
// OSS 中转 → 本机拉回。内容去哪有两条：给了 dest_path 就原样落本机盘、结果里只报路径与摘要（大文件与
// 二进制这样才拿得全）；不给则内联展示——超 remoteReadInlineLimit 截断并标注全文字节数，二进制只回摘要
// 不内联（不给模型灌乱码）。
func (s *mcpServer) callRemoteReadFile(ctx context.Context, args json.RawMessage) toolResult {
	var a struct {
		Machine  string `json:"machine"`
		Path     string `json:"path"`
		DestPath string `json:"dest_path"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return textResult("read_remote_file 参数无效："+err.Error(), true)
	}
	if strings.TrimSpace(a.Machine) == "" || strings.TrimSpace(a.Path) == "" {
		return textResult("read_remote_file 需要 machine 与 path 两个必填参数", true)
	}
	sid := mcpSessionIDFrom(ctx)
	if sid == "" {
		return textResult("read_remote_file 需要对话上下文（本连接未绑定云鸢对话），无法建立对话作用域传输通道", true)
	}
	if dest := strings.TrimSpace(a.DestPath); dest != "" {
		resp, abs, n, err := s.del.RemoteReadFileTo(ctx, sid, a.Machine, a.Path, dest)
		if err != nil {
			return textResult("read_remote_file 失败："+humanTransportErr(err), true)
		}
		if resp.Status != wire.RemoteStatusOK {
			return remoteNonOKResult("跨机读文件", a.Machine, resp.Status, resp.Error)
		}
		name := resp.Name
		if name == "" {
			name = a.Path
		}
		return textResult(fmt.Sprintf("已把 %s:%s（%d 字节，sha256=%s）落到本机 %s；内容未进入这次对话，按需用本地文件工具读它。",
			a.Machine, name, n, resp.Digest, abs), false)
	}
	content, resp, err := s.del.RemoteReadFile(ctx, sid, a.Machine, a.Path)
	if err != nil {
		return textResult("read_remote_file 失败："+humanTransportErr(err), true)
	}
	if resp.Status != wire.RemoteStatusOK {
		return remoteNonOKResult("跨机读文件", a.Machine, resp.Status, resp.Error)
	}
	name := resp.Name
	if name == "" {
		name = a.Path
	}
	if looksBinary(content) {
		return textResult(fmt.Sprintf("%s:%s 是二进制文件（%d 字节，sha256=%s），不内联展示；"+
			"如需给用户查看，可提示其在网页控制台该对话的临时文件面板 / 文件抽屉查看。",
			a.Machine, name, len(content), resp.Digest), false)
	}
	text := string(content)
	truncated := false
	if len(text) > remoteReadInlineLimit {
		cut := remoteReadInlineLimit
		for cut > 0 && !utf8ByteIsRuneStart(text[cut]) {
			cut-- // 不切断多字节字符
		}
		text = text[:cut]
		truncated = true
	}
	var b strings.Builder
	fmt.Fprintf(&b, "已读取 %s:%s（%d 字节）：\n%s", a.Machine, name, len(content), text)
	if truncated {
		fmt.Fprintf(&b, "\n…[展示已截断：全文 %d 字节，仅内联前 %dKB。如需其余内容可分段处理，或提示用户在网页控制台查看]",
			len(content), remoteReadInlineLimit>>10)
	}
	return textResult(b.String(), false)
}

// utf8ByteIsRuneStart 报告该字节是否 UTF-8 rune 首字节（截断展示时避免切出半个字符）。
func utf8ByteIsRuneStart(b byte) bool {
	return b&0xC0 != 0x80
}

func (s *mcpServer) callRemoteAgent(ctx context.Context, args json.RawMessage) toolResult {
	var a struct {
		Machine string `json:"machine"`
		Prompt  string `json:"prompt"`
		Agent   string `json:"agent"`
		Workdir string `json:"workdir"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return textResult("run_remote_agent 参数无效："+err.Error(), true)
	}
	if strings.TrimSpace(a.Machine) == "" || strings.TrimSpace(a.Prompt) == "" {
		return textResult("run_remote_agent 需要 machine 与 prompt 两个必填参数", true)
	}
	resp, err := s.del.RemoteAgent(ctx, a.Machine, a.Prompt, strings.TrimSpace(a.Agent), strings.TrimSpace(a.Workdir))
	if err != nil {
		return textResult("run_remote_agent 失败："+humanTransportErr(err), true)
	}
	switch resp.Status {
	case wire.RemoteStatusOK:
		text := resp.Result
		if strings.TrimSpace(text) == "" {
			text = fmt.Sprintf("目标机 %s 的 agent 任务已完成（无文本结果）。", a.Machine)
		}
		return textResult(text, false)
	default:
		return remoteNonOKResult("跨机 agent 委派", a.Machine, resp.Status, resp.Error)
	}
}

// remoteNonOKResult 把非 ok 的跨机响应状态映射成 MCP 结果（park-等审批）：
//   - op_password_required（park 等审批**超时 / 仍待批**）→ **isError=false**：这不是失败、是可重试的待批准态，
//     别让调用 agent 当硬失败放弃/改路——按文案稍后重试完全相同的调用即可（用户批准后即命中放行）。
//   - rejected（用户**明确拒绝**）→ isError=true：终态，别重试。
//   - denied（越权）/ error（离线·超时·执行错）/ 未知 → isError=true。
func remoteNonOKResult(action, machine, status, errMsg string) toolResult {
	return textResult(humanRemoteStatus(action, machine, status, errMsg), status != wire.RemoteStatusOpPasswordRequired)
}

func (s *mcpServer) callRequestAttach(ctx context.Context, args json.RawMessage) toolResult {
	var a struct {
		Machine string `json:"machine"`
		Kind    string `json:"kind"`
		Root    string `json:"root"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return textResult("request_attach 参数无效："+err.Error(), true)
	}
	if strings.TrimSpace(a.Machine) == "" {
		return textResult("request_attach 需要 machine 参数", true)
	}
	kind := strings.TrimSpace(a.Kind)
	if kind == "" {
		kind = wire.AttachKindShell
	}
	if kind != wire.AttachKindShell && kind != wire.AttachKindAgent {
		return textResult("request_attach 的 kind 只能是 shell 或 agent", true)
	}
	// 主动请求接入总是「一次性拿授权 + 后续自动放行」= tool 模式（观察 PiP 属人类控制台面，不由 agent 发起）。
	resp, err := s.del.RequestAttach(ctx, a.Machine, wire.AttachModeTool, kind, strings.TrimSpace(a.Root), "", strings.TrimSpace(a.Reason))
	if err != nil {
		return textResult("request_attach 失败："+humanTransportErr(err), true)
	}
	switch resp.Status {
	case wire.AttachStatusAlreadyAuthorized:
		return textResult(fmt.Sprintf("%s 已有有效的跨机授权，无需再次申请。请直接调用 run_remote_shell / run_remote_agent 执行目标操作。", a.Machine), false)
	case wire.AttachStatusPending:
		return textResult(fmt.Sprintf("已向 %s 发起接入请求（%s），并在控制台的『等你决定』里生成一条等用户处理的请求。"+
			"请转达用户前往云鸢控制台批准；批准后，你对 %s 的 run_remote_shell / run_remote_agent 调用即自动放行——"+
			"届时重试你的跨机验证即可。", a.Machine, kind, a.Machine), false)
	default:
		return textResult(humanRemoteStatus("请求接入", a.Machine, resp.Status, resp.Error), true)
	}
}

// 持久待决项的期限范围：0 = 不过期；给了就钳在 [1 分钟, 30 天]。
const (
	reviewExpireMin = time.Minute
	reviewExpireMax = 30 * 24 * time.Hour
)

// callRequestReview 处理 request_review：发起评审并同步等待用户答复。
// 发起会话 id 从连接 ctx 取（桥 hello 绑定）；未获答复一律不冒充同意（红线 G1）。
//
// F13：有人在看的会话发的是**持久待决项**——单次同步等待 ≤ 9 分钟（必须低于 MCP 客户端自己的
// 单次调用上限），到点返回「还没有答复」（不是错误、不是拒绝），待决项不撤销。
// 执行体在调用闸已拒绝这条入口，提问统一走领队决策通道。
func (s *mcpServer) callRequestReview(ctx context.Context, args json.RawMessage) toolResult {
	var a struct {
		Question           string   `json:"question"`
		Options            []string `json:"options"`
		Context            string   `json:"context"`
		WaitSeconds        float64  `json:"wait_seconds"`
		TimeoutSeconds     float64  `json:"timeout_seconds"`
		ExpireAfterSeconds float64  `json:"expire_after_seconds"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return textResult("request_review 参数无效："+err.Error(), true)
	}
	waitSeconds := a.WaitSeconds
	if waitSeconds <= 0 {
		waitSeconds = a.TimeoutSeconds // 旧名照认
	}
	timeout := wire.ReviewDefaultSyncWait
	if waitSeconds > 0 {
		if waitSeconds >= wire.ReviewSyncWaitMax.Seconds() {
			timeout = wire.ReviewSyncWaitMax
		} else {
			timeout = time.Duration(waitSeconds * float64(time.Second))
		}
	}
	if timeout > wire.ReviewSyncWaitMax {
		timeout = wire.ReviewSyncWaitMax
	}
	req := wire.ReviewRequest{
		SessionID:     mcpSessionIDFrom(ctx), // 桥 hello 绑定的发起会话（空=未知会话，卡片退化为机器级）
		Question:      strings.TrimSpace(a.Question),
		Options:       a.Options,
		Context:       strings.TrimSpace(a.Context),
		TimeoutMs:     timeout.Milliseconds(),
		Persistent:    true,
		ExpireAfterMs: reviewExpireAfter(a.ExpireAfterSeconds).Milliseconds(),
	}
	ans, err := s.del.RequestReview(ctx, req)
	if err != nil {
		// 超时 / 取消 / 未连 relay：**诚实报未获答复，绝不默认放行**（红线 G1）。文案引导 agent 把
		// 超时当「未批准」处理（保守路径 + 如实告知），而非当同意。
		if errors.Is(err, context.DeadlineExceeded) {
			return textResult(fmt.Sprintf(
				"request_review 等待超时（%s 内未获用户答复）。**这不代表同意**——请视为未获批准："+
					"选择最保守的路径继续（或就地停下），并把「已请求评审但超时未答」如实告知用户；稍后可重新发起评审。",
				timeout), true)
		}
		return textResult("request_review 失败："+humanTransportErr(err), true)
	}
	return reviewAnswerResult(s.agentLocale(ctx), ans, timeout)
}

// reviewExpireAfter 把 expire_after_seconds 钳进 [1 分钟, 30 天]；≤0 = 不过期。
func reviewExpireAfter(seconds float64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	if seconds >= reviewExpireMax.Seconds() { // 先比秒数：离谱的大数乘出纳秒会溢出
		return reviewExpireMax
	}
	d := time.Duration(seconds * float64(time.Second))
	if d < reviewExpireMin {
		return reviewExpireMin
	}
	return d
}

// reviewAnswerResult 把一次评审的结果写成给智能体看的话（这些文字给智能体看，不是界面文案）。
func reviewAnswerResult(loc agenttext.Locale, ans wire.ReviewAnswer, waited time.Duration) toolResult {
	id := ans.ReqID
	switch ans.Status {
	case wire.ReviewStatusRoutedToHost:
		return withStructured(textResult(agenttext.T(loc, "answer.review.routed_to_host", agenttext.P{"id": ans.SubmissionID}), false), map[string]any{"status": wire.ReviewStatusRoutedToHost, "submissionId": ans.SubmissionID})
	case wire.ReviewStatusPending:
		return textResult(agenttext.T(loc, "answer.review.pending", agenttext.P{
			"waited": waited.Round(time.Second), "id": id,
		}), false)
	case wire.ReviewStatusExpired:
		return textResult(agenttext.T(loc, "answer.review.expired", agenttext.P{"id": id}), false)
	case wire.ReviewStatusWithdrawn:
		return textResult(agenttext.T(loc, "answer.review.withdrawn", agenttext.P{"id": id}), false)
	}
	answer := strings.TrimSpace(ans.Answer)
	if answer == "" {
		// 防御：answered 状态但答案为空（不应发生）——同样不冒充同意。
		return textResult(agenttext.T(loc, "answer.review.empty", nil), true)
	}
	if id == "" {
		return textResult(agenttext.T(loc, "answer.review.answered", agenttext.P{"answer": answer}), false)
	}
	return textResult(agenttext.T(loc, "answer.review.answered_with_id", agenttext.P{"answer": answer, "id": id}), false)
}

// formatMachines 把机群列表格式化成人读文本（供 agent 直接展示 / 择机委派）。
func formatMachines(machines []wire.RemoteMachineInfo) string {
	if len(machines) == 0 {
		return "当前账号名下没有其他可委派的已接入机器。"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "可委派的机器（%d 台）：\n", len(machines))
	for _, m := range machines {
		state := "离线"
		if m.Online {
			state = "在线"
		}
		agents := "无"
		if len(m.Agents) > 0 {
			agents = strings.Join(m.Agents, ", ")
		}
		host := m.Hostname
		if host == "" {
			host = "(未知主机名)"
		}
		// 带上「@名」（用户在控制台会这么引用它），并明确 machine 参数用 machineId。
		fmt.Fprintf(&b, "- @%s（machineId=%s）主机=%s 状态=%s agent=[%s]",
			manifestLabel(m), m.MachineID, host, state, agents)
		if m.CustomAgentsRev != nil {
			fmt.Fprintf(&b, " customAgentsRev=%d", *m.CustomAgentsRev)
		}
		if len(m.AgentDetails) != 0 {
			if details, err := json.Marshal(m.AgentDetails); err == nil {
				fmt.Fprintf(&b, " agentDetails=%s", details)
			}
		}
		// 设备用途：用户标的多个用途 + 能不能派活；旧 relay 不下发则不写这一项。
		if label := machinePurposeLabelZh(m); label != "" {
			fmt.Fprintf(&b, " 用途=%s", label)
		}
		// 有更新在等：说清在等什么。
		if m.UpgradePendingTarget != "" {
			b.WriteString(" 待更新=" + upgradePendingText(m))
		}
		if m.Online && m.FileDescriptors != nil {
			fmt.Fprintf(&b, " 打开文件=%d/%d", m.FileDescriptors.Count, m.FileDescriptors.SoftLimit)
			if m.FileDescriptors.NearLimit {
				b.WriteString("（这台电脑打开的文件太多，可能开不了新对话）")
			}
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// upgradePendingText 写「待更新」这一项：个数只在 relay 说这是电脑自己报的清单长度（UpgradeWaitingKnown）时才写，
// 缺省的 0 是「还不知道」——旧版本电脑从不上报，写成「0 个」会被读成没有会话拦着。
func upgradePendingText(m wire.RemoteMachineInfo) string {
	const hint = "用户可在网页上选「现在更新，完成后接着恢复」"
	switch {
	case !m.UpgradeWaitingKnown:
		return fmt.Sprintf("%s（等这台电脑上的对话结束；%s）", m.UpgradePendingTarget, hint)
	case m.UpgradeWaitingSessions == 0:
		return fmt.Sprintf("%s（这台电脑上现在没有在跑的对话）", m.UpgradePendingTarget)
	default:
		return fmt.Sprintf("%s（等这台电脑上 %d 个在跑的对话结束；%s）", m.UpgradePendingTarget, m.UpgradeWaitingSessions, hint)
	}
}

// machineHasPurpose 判断一台电脑是否带某个用途；none 表示没有任何用途。
func machineHasPurpose(m wire.RemoteMachineInfo, want string) bool {
	if want == "none" {
		return len(m.Purposes) == 0
	}
	for _, p := range m.Purposes {
		if p.Name == want {
			return true
		}
	}
	return false
}

// machinePurposeLabelZh 把 relay 下发的用途翻成给 agent 看的中文；旧 relay 未下发（Dispatchable 为空）返回空串。
func machinePurposeLabelZh(m wire.RemoteMachineInfo) string {
	if m.Dispatchable == nil {
		return ""
	}
	names := make([]string, 0, len(m.Purposes))
	for _, p := range m.Purposes {
		names = append(names, p.Name)
	}
	label := "未设置"
	if len(names) > 0 {
		label = strings.Join(names, "、")
	}
	if *m.Dispatchable {
		return label + "（可派活）"
	}
	return label + "（不派活，不开新对话）"
}

// humanRemoteStatus 把非 ok 的跨机响应状态翻成给 agent 看的人读提示——尤其把 op_password_required 转成
// 「去「等你决定」里放行」的明确引导，让 agent 能正确转达用户。
func humanRemoteStatus(action, machine, status, errMsg string) string {
	switch status {
	case wire.RemoteStatusTargetNotFound:
		return fmt.Sprintf("%s：找不到这台电脑，请先查看设备列表并选择当前设备。", action)
	case wire.RemoteStatusMachineOnline:
		return fmt.Sprintf("%s：这台电脑仍在线，请先停止其连接后再试。", action)
	case wire.RemoteStatusOpPasswordRequired:
		// park-等审批语义：本次调用**已同步挂起等审批**、直到超时/仍待批才回此——这**不是失败**，
		// 这是可重试的待批准态。一次性 grant 只匹配本次命令，获批后必须以原参数重试；
		// 且引导「多步操作用 request_attach 一次拿授权」——否则一串诊断命令逐条撞门、用户逐条放行，体验极差。
		return fmt.Sprintf(
			"%s（目标机 %s）仍待用户授权：本次调用已挂起等待用户在控制台的『等你决定』里放行，直到等待窗超时（或仍未批）——"+
				"**这不是失败，是待批准**。云鸢已生成待放行事件。\n"+
				"请转告用户到控制台的「等你决定」里放行；放行后**重试完全相同的本次调用**（machine/命令/参数一字不差）即会挂起等审批、"+
				"批准后自动返回结果——改动任何参数都会被当作新操作、再次撞门。\n"+
				"若你接下来要在该机**连发多条**命令/任务：先调用 request_attach 请求接管该机（用户批准一次后，你对该机的 "+
				"run_remote_shell / run_remote_agent 调用全部自动放行、不再逐条撞门）——避免逐条撞门逐条放行。"+
				"不要为了省事劝用户去开「全部设备解锁」。",
			action, machine)
	case wire.RemoteStatusRejected:
		// 用户在 park 等审批期间**明确拒绝**：终态，别重试（区别于超时/仍待批的可重试）。
		msg := fmt.Sprintf("%s（目标机 %s）已被用户拒绝：请**勿重试**本次调用；如仍需执行，请先与用户沟通清楚后再重新发起。", action, machine)
		if errMsg != "" {
			msg += " 详情：" + errMsg
		}
		return msg
	case wire.RemoteStatusDenied:
		if errMsg == "daemon_control_refused" {
			return agenttext.T(agenttext.ZH, "d1.remote.daemon_control_refused", agenttext.P{"action": action, "machine": machine})
		}
		msg := fmt.Sprintf("%s（目标机 %s）被拒绝：目标机不属于同一账号 / 越权，云鸢已挡下。", action, machine)
		if errMsg != "" {
			msg += " 详情：" + errMsg
		}
		return msg
	case wire.RemoteStatusError:
		msg := fmt.Sprintf("%s（目标机 %s）执行出错（可能目标离线 / 超时 / 命令失败）。", action, machine)
		if errMsg != "" {
			msg += " 详情：" + errMsg
		}
		return msg
	default:
		msg := fmt.Sprintf("%s（目标机 %s）返回未知状态 %q。", action, machine, status)
		if errMsg != "" {
			msg += " 详情：" + errMsg
		}
		return msg
	}
}

// humanTransportErr 把发起方传输层 error（未连 relay / ctx 取消 / 本地安全网超时）翻成人读提示。
func humanTransportErr(err error) string {
	if err == nil {
		return "未知错误"
	}
	return err.Error()
}

// memoryLayerTools 是记忆三层的工具：
// 事实层（这个项目在哪台机的哪个目录）、上下文层（读出来的四类结论）、
// 归档层（上下文层的原始来源）。
//
// 🔴 它们**不按角色分权**——领队、执行体、用户自己开的会话拿到的是同一套。
// 若只把这组工具分配给无人值守执行体，
// 用户自己开的会话（包括「让智能体整理一下」开出来的那一个）**根本看不到它们**。
// 2026-08-24 实验场实拍：会话里问它调 get_memory_overview，它回「这个工具还没在
// 本会话的 MCP 服务端注册」，然后列出手上仅有的七个跨机工具。
//
// 同一个工具在不同会话里行为不同，既难解释也难调试；写入的风险改用
// 「可追溯 + 可撤销」兜底（每条记忆都存得住来历，一键可撤）。
func memoryLayerTools() []mcpTool {
	workspaceTools := make([]mcpTool, 0, 2)
	for _, tool := range sessiontools.WorkspaceTools() {
		workspaceTools = append(workspaceTools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
	}
	// 记忆的写 / 改 / 忘三件与远程凭据面共用 sessiontools 里的定义，不在这里再写一份。
	for _, tool := range sessiontools.MemoryTools(true) {
		workspaceTools = append(workspaceTools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
	}
	tools := append(workspaceTools, []mcpTool{
		{
			Name:        toolRememberWorkspace,
			Annotations: sessiontools.Mutating(),
			Description: "把「这个项目在这台机器的这个目录」记一笔，下次不必再问。" +
				"用户确认之后再记，不要替用户拍板。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"machineId":   map[string]any{"type": "string"},
					"path":        map[string]any{"type": "string", "description": "绝对路径"},
					"remote":      map[string]any{"type": "string", "description": "git remote 地址，可不填"},
					"displayName": map[string]any{"type": "string", "description": "项目显示名，可不填"},
					"projectId":   map[string]any{"type": "string", "description": "挂到已有项目上时给"},
				},
				"required":             []string{"machineId", "path"},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolMemorySearch,
			Annotations: sessiontools.ReadOnly(),
			Description: "查这个账号记下来的上下文记忆（称呼 / 项目与智能体的搭配 / 习惯与偏好 / 画像）。" +
				"用户把这一层关掉时会如实回空，那不是故障。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"ids": map[string]any{"type": "array", "maxItems": 100, "items": map[string]any{"type": "string"}}, "folder": map[string]any{"type": "string"}, "scene": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string"}, "includeGlobal": map[string]any{"type": "boolean"}, "depth": map[string]any{"type": "integer", "minimum": 1, "maximum": 8}, "indexOnly": map[string]any{"type": "boolean"},
					"category": map[string]any{
						"type": "string", "enum": []string{"alias", "pairing", "habit", "portrait"},
					},
					"query": map[string]any{"type": "string"},
					"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolMemoryOverview,
			Annotations: sessiontools.ReadOnly(),
			Description: "先看这里：云鸢替这个账号记着的东西现在都有什么。" +
				"记忆分三层——**做过的事**（哪个项目在哪台机器的哪个目录，数出来的，一直都在）、" +
				"**读出来的结论**（称呼、项目与智能体的搭配、习惯与偏好、画像；要过一次提炼、可能错，用户可以整层关掉）、" +
				"**对话归档**（前一层的原始来源，对话记录本身）。" +
				"这一条一次讲清：结论层开没开、四类各几条、上次整理是什么时候、还有多少条归档没被读进记忆。" +
				"不确定该用哪个工具时先调它，再决定往哪走。",
			InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{}, "additionalProperties": false,
			},
		},
		{
			Name:        toolArchiveList,
			Annotations: sessiontools.ReadOnly(),
			Description: "列这个账号的对话归档——它是记忆最原始的来源。" +
				"每条回：编号、标题、哪台机器、哪个目录、哪个工具、什么时候归档的、多大、**有没有被读进记忆**。" +
				"想补记忆时先用它挑出还没读过的（onlyPending=true），再用 read_archive 读正文。" +
				"读几条、先读哪条、什么时候算读完，都由你自己定——云鸢只负责列得出、读得到、记得住你读到哪儿了。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"onlyPending": map[string]any{
						"type": "boolean", "description": "只看还没被读进记忆的那些。",
					},
					"query": map[string]any{
						"type": "string", "description": "在标题 / 机器 / 目录 / 工具上找关键词（正文里找请用 search_archives）。",
					},
					"machineId": map[string]any{"type": "string", "description": "只看某台机器上的。"},
					"vendor":    map[string]any{"type": "string", "description": "只看某个工具的（如 claude-code、codex），与知识页「按智能体」分组同一口径。"},
					"withGroups": map[string]any{
						"type": "boolean", "description": "一并回按工具（vendors）与机器（machines）分组的条数，与知识页对话归档的左栏同一份；同时给了 timeEdges 时再回按时间分组的条数（time）。",
					},
					"timeEdges": map[string]any{
						"type": "array", "items": map[string]any{"type": "string"}, "maxItems": 8,
						"description": "按时间分组的界，从新到旧，如 [今天零点, 昨天零点, 七天前零点]（RFC3339，按用户所在时区算好）。time[i] 是落在第 i 个界与上一个界之间的条数，最后一项是早于最后一个界的。",
					},
					"since": map[string]any{"type": "string", "description": "归档时间下界，如 2026-08-01T00:00:00Z。"},
					"until": map[string]any{"type": "string", "description": "归档时间上界，同上格式。"},
					"sort": map[string]any{
						"type": "string", "enum": []string{"recent", "oldest"},
						"description": "recent（默认，新的在前）或 oldest。",
					},
					"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
					"offset": map[string]any{"type": "integer", "minimum": 0},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolArchiveSearch,
			Annotations: sessiontools.ReadOnly(),
			Description: "在归档**正文里**找关键词：回哪几条命中、命中在正文的第几个字节、以及前后各一段原文。" +
				"随后把那个位置交给 read_archive，就能精确取到那一段，不必从头读。" +
				"「他把这个项目叫什么」「他说过不喜欢什么」这类要回原话的问题，用它比一条条读快得多。" +
				"它按条拉正文，比列表贵，所以一次只扫最近的一批——没扫完会如实告诉你扫了多少条。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":       map[string]any{"type": "string", "description": "要找的词或短语。"},
					"onlyPending": map[string]any{"type": "boolean", "description": "只在还没读进记忆的归档里找。"},
					"machineId":   map[string]any{"type": "string"},
					"since":       map[string]any{"type": "string"},
					"until":       map[string]any{"type": "string"},
					"limit":       map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
					"context": map[string]any{
						"type": "integer", "minimum": 20, "maximum": 600,
						"description": "命中前后各留多少字符，默认 200。",
					},
				},
				"required":             []string{"query"},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolArchiveRead,
			Annotations: sessiontools.ReadOnly(),
			Description: "按编号读一条归档的正文。**默认给的是清洗过的转录**：只有用户说的话、" +
				"智能体说的话和附件占位，工具调用过程与它们的输出一概不在里面——那些占满上下文却帮不上提炼。" +
				"一次读一段（默认 16KB、最多 64KB），读完回下一段的起点，接着传 offset 就能续。" +
				"要看完整过程（含工具调用）时传 format=raw。读多少烧多少额度，烧的是用户自己的，按需读。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":     map[string]any{"type": "string", "description": "归档编号（取自 list_archives / search_archives）。"},
					"offset": map[string]any{"type": "integer", "minimum": 0, "description": "从正文第几个字节开始读。续读时传上一次回的 nextOffset。"},
					"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 65536, "description": "这一段最多读多少字节。"},
					"format": map[string]any{
						"type": "string", "enum": []string{"clean", "raw"},
						"description": "clean（默认）只留人与智能体的话；raw 是完整转录，含工具调用过程。",
					},
				},
				"required":             []string{"id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        toolArchiveMarkDigested,
			Annotations: sessiontools.Mutating(),
			Description: "记下「这几条我读过了、该提的都提了」。下次用 list_archives 的 onlyPending 就不会再列出它们。" +
				"**什么时候算读完由你判断**，云鸢只保管这个事实、不替你下结论。" +
				"归档已经不在了的会如实回报，不当成标记成功。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":  map[string]any{"type": "string", "description": "标一条。"},
					"ids": map[string]any{"type": "array", "maxItems": 100, "items": map[string]any{"type": "string"}, "description": "一批一起标。"},
				},
				"additionalProperties": false,
			},
		},
	}...)
	return tools
}

// localSessionOnlyText 是「这两件只给有人在看的交互对话」的回绝文案（走 agenttext，G-L1）。
func localSessionOnlyText() string {
	return agenttext.T(agenttext.ZH, "mcp.local.session_only", nil)
}

type localSessionCapabilities struct{ canRestart, canInstall, canEnroll bool }

func (s *mcpServer) localSessionCaps(ctx context.Context) localSessionCapabilities {
	if mcpIdentityFrom(ctx).localActionRole() != "" {
		return localSessionCapabilities{}
	}
	return s.sessionIdentity(ctx).caps
}
func (s *mcpServer) localRestartToolsAllowed(ctx context.Context) bool {
	return s.localSessionCaps(ctx).canRestart
}
