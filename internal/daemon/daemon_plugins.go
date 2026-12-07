package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// daemonPluginSet 是装配好的插件：帧表、本地工具与各挂点在装配时算好，之后只读。
// 没装任何插件（nil）与空集合等价，所有方法都能在 nil 上调用。
type daemonPluginSet struct {
	toolRenames     sessiontools.ToolRenames
	plugins         []daemonext.DaemonPlugin
	frames          map[wire.Type]daemonext.FrameHandler
	tools           []sessiontools.Tool // 没有 ToolLister 的插件的本地工具：跟在记忆层工具后面
	listed          []listedPluginTools // 有 ToolLister 的插件：每条连接各自判列不列
	policy          daemonext.Policy
	probes          []daemonext.AgentProbeContributor
	hello           []daemonext.HelloContributor
	helloAcks       []daemonext.HelloAckObserver
	sessions        []daemonext.SessionObserver
	hubs            []daemonext.SessionToolHubProvider
	instructions    []daemonext.InstructionContributor
	amenders        []daemonext.ToolSchemaAmender
	describers      []daemonext.ToolDescriptionAmender
	overlay         *sessiontools.TextOverlay
	gatewayObserver daemonext.GatewayObserverProvider
	channels        map[string]func(daemonext.ModelGateway) daemonext.GatewayChannel
	callers         []daemonext.LocalToolCaller
	asks            []daemonext.SocketAskHandler
	identities      []daemonext.IdentityObserver
	eligibility     []daemonext.SessionEligibility
}

type listedPluginTools struct {
	lister daemonext.ToolLister
	tools  []sessiontools.Tool
}

func newDaemonPluginSet(plugins []daemonext.DaemonPlugin) (*daemonPluginSet, error) {
	set := &daemonPluginSet{plugins: plugins, frames: make(map[wire.Type]daemonext.FrameHandler),
		channels: make(map[string]func(daemonext.ModelGateway) daemonext.GatewayChannel)}
	owner := make(map[string]string)
	tools := make(map[string]string)
	for _, tool := range memoryLayerTools() {
		tools[tool.Name] = "core"
	}
	amended := make(map[string]string)
	for _, plugin := range plugins {
		name := plugin.Name()
		if provider, ok := plugin.(sessiontools.RenameProvider); ok {
			if set.toolRenames == nil {
				set.toolRenames = make(sessiontools.ToolRenames)
			}
			for old, replacement := range provider.ToolRenames() {
				if set.toolRenames[old] != "" {
					panic("duplicate MCP rename: " + old)
				}
				set.toolRenames[old] = replacement
			}
		}
		if owner[name] != "" {
			return nil, fmt.Errorf("daemon plugin %q assembled twice", name)
		}
		owner[name] = name
		for kind, handler := range plugin.Frames() {
			if _, taken := set.frames[kind]; taken {
				return nil, fmt.Errorf("daemon plugin %q registers frame %q twice", name, kind)
			}
			set.frames[kind] = handler
		}
		local := plugin.LocalTools()
		for _, tool := range local {
			if tools[tool.Name] != "" {
				return nil, fmt.Errorf("daemon plugin %q registers tool %q already offered by %q", name, tool.Name, tools[tool.Name])
			}
			tools[tool.Name] = name
		}
		if p, ok := plugin.(daemonext.ToolLister); ok {
			set.listed = append(set.listed, listedPluginTools{lister: p, tools: local})
		} else {
			set.tools = append(set.tools, local...)
		}
		if p, ok := plugin.(daemonext.PolicyProvider); ok {
			policy := p.Policy()
			set.policy.PinnedRuntimes = set.policy.PinnedRuntimes || policy.PinnedRuntimes
			set.policy.DebugPagesNeedOffer = set.policy.DebugPagesNeedOffer || policy.DebugPagesNeedOffer
		}
		if p, ok := plugin.(daemonext.AgentProbeContributor); ok {
			set.probes = append(set.probes, p)
		}
		if p, ok := plugin.(daemonext.HelloContributor); ok {
			set.hello = append(set.hello, p)
		}
		if p, ok := plugin.(daemonext.HelloAckObserver); ok {
			set.helloAcks = append(set.helloAcks, p)
		}
		if p, ok := plugin.(daemonext.SessionObserver); ok {
			set.sessions = append(set.sessions, p)
		}
		if p, ok := plugin.(daemonext.SessionToolHubProvider); ok {
			set.hubs = append(set.hubs, p)
		}
		if p, ok := plugin.(daemonext.InstructionContributor); ok {
			set.instructions = append(set.instructions, p)
		}
		if p, ok := plugin.(daemonext.ToolDescriptionAmender); ok {
			set.describers = append(set.describers, p)
		}
		if p, ok := plugin.(daemonext.TextOverlayProvider); ok {
			if set.overlay != nil {
				return nil, fmt.Errorf("daemon plugin %q registers a second text overlay", name)
			}
			overlay := p.TextOverlay()
			set.overlay = &overlay
		}
		if p, ok := plugin.(daemonext.ToolSchemaAmender); ok {
			// 补丁只回新结构、不改传入的那份（同 sessiontools.WithTeamMemorySearch），所以拿同一份比就能知道它改了哪件。
			baseTools := memoryLayerTools()
			for _, tool := range localLoopTools() {
				baseTools = append(baseTools, mcpTool{Name: tool.Name, InputSchema: tool.InputSchema})
			}
			for _, tool := range sessiontools.MCPServiceTools() {
				baseTools = append(baseTools, mcpTool{Name: tool.Name, InputSchema: tool.InputSchema})
			}
			for _, tool := range baseTools {
				if reflect.DeepEqual(p.AmendToolSchema(tool.Name, tool.InputSchema), tool.InputSchema) {
					continue
				}
				if amended[tool.Name] != "" {
					return nil, fmt.Errorf("daemon plugins %q and %q both amend tool %q", amended[tool.Name], name, tool.Name)
				}
				amended[tool.Name] = name
			}
			set.amenders = append(set.amenders, p)
		}
		if p, ok := plugin.(daemonext.GatewayObserverProvider); ok {
			if set.gatewayObserver != nil {
				return nil, fmt.Errorf("daemon plugin %q registers a second gateway response observer", name)
			}
			set.gatewayObserver = p
		}
		if p, ok := plugin.(daemonext.GatewayChannelProvider); ok {
			for channel, open := range p.GatewayChannels() {
				if set.channels[channel] != nil {
					return nil, fmt.Errorf("daemon plugin %q registers gateway channel %q twice", name, channel)
				}
				set.channels[channel] = open
			}
		}
		if p, ok := plugin.(daemonext.LocalToolCaller); ok {
			set.callers = append(set.callers, p)
		}
		if p, ok := plugin.(daemonext.SocketAskHandler); ok {
			set.asks = append(set.asks, p)
		}
		if p, ok := plugin.(daemonext.IdentityObserver); ok {
			set.identities = append(set.identities, p)
		}
		if p, ok := plugin.(daemonext.SessionEligibility); ok {
			set.eligibility = append(set.eligibility, p)
		}
	}
	return set, nil
}

// assembleDaemonPlugins 装配插件；冲突让 daemon 起不来。
func assembleDaemonPlugins(plugins []daemonext.DaemonPlugin) *daemonPluginSet {
	set, err := newDaemonPluginSet(plugins)
	if err != nil {
		panic(err)
	}
	return set
}

// start 按装配顺序启动插件。启动失败让 daemon 起不来。
func (set *daemonPluginSet) start(ctx context.Context, host daemonext.DaemonHost) {
	if set == nil {
		return
	}
	for _, plugin := range set.plugins {
		if err := plugin.Start(ctx, host); err != nil {
			panic(fmt.Errorf("daemon plugin %q failed to start: %w", plugin.Name(), err))
		}
	}
}

// daemonPluginHost 是核心交给插件的宿主（daemonext.DaemonHost）：读写的都是这条链接本身。
// 插件构造时拿到它（见 composeDaemonPlugins），启动时再收到同一个；核心的诊断上报也经它取用链接。
type daemonPluginHost struct{ l *RelayLink }

func (h daemonPluginHost) Logger() *zap.Logger { return h.l.log }

func (h daemonPluginHost) Context() context.Context { return h.l.ctx }

func (h daemonPluginHost) Facts() daemonext.DaemonFacts { return h.l.daemonFacts() }

func (h daemonPluginHost) MachineID() string {
	if h.l.cfg == nil {
		return ""
	}
	h.l.mu.Lock()
	defer h.l.mu.Unlock()
	return h.l.cfg.MachineID
}

func (h daemonPluginHost) StateDir() string { return filepath.Dir(daemonEventOutboxPath()) }

func (h daemonPluginHost) LogOutboxError(message string, err error, typ wire.Type) {
	h.l.logEventOutboxError(message, err, typ)
}

func (h daemonPluginHost) Emit(f wire.Frame) { h.l.emit(f) }

func (h daemonPluginHost) EnqueueOrdinary(f wire.Frame) bool { return h.l.enqueueOrdinaryJSON(f) == 1 }

func (h daemonPluginHost) ContainerFiles() sync.Locker {
	if h.l.containerFiles == nil {
		return nil
	}
	return &h.l.containerFiles.mu
}

func (h daemonPluginHost) RelayHTTPBase() string { return h.l.httpBase }

func (h daemonPluginHost) TransferClient() *http.Client { return h.l.xferHTTP }

func (h daemonPluginHost) ModelGateway() (daemonext.ModelGateway, bool) {
	if h.l.runtimeKeys == nil {
		return nil, false
	}
	if gateway := h.l.runtimeKeys.gateway.Load(); gateway != nil {
		return gateway, true
	}
	return nil, true
}

// daemonFacts 是插件可据以判断的配置事实，每次现读链接配置。
func (l *RelayLink) daemonFacts() daemonext.DaemonFacts {
	return daemonext.DaemonFacts{ContainerMode: l.cfg.ContainerMode, ContainerChannel: l.cfg.ContainerChannel,
		ContainerID: l.cfg.ContainerID, Workspace: l.cfg.Workspace, Version: buildOptions.Version}
}

// daemonPluginsRef 让本机 MCP 服务拿到这条链接装配的插件。
func (l *RelayLink) daemonPluginsRef() *daemonPluginSet { return l.plugins }

// commands 是这个版本的插件提供的子命令。进程启动时用，那时还没有链接。
func (edition daemonEdition) commands() map[string]daemonext.Command {
	commands := make(map[string]daemonext.Command)
	owner := make(map[string]string)
	for _, plugin := range editionPlugins(nil, edition) {
		p, ok := plugin.(daemonext.CommandProvider)
		if !ok {
			continue
		}
		for name, command := range p.Commands() {
			if owner[name] != "" {
				panic(fmt.Errorf("daemon plugins %q and %q both provide subcommand %q", owner[name], plugin.Name(), name))
			}
			owner[name] = plugin.Name()
			commands[name] = command
		}
	}
	return commands
}

func (set *daemonPluginSet) frame(kind wire.Type) daemonext.FrameHandler {
	if set == nil {
		return nil
	}
	return set.frames[kind]
}

func (set *daemonPluginSet) pinnedRuntimes() bool {
	return set != nil && set.policy.PinnedRuntimes
}

func (set *daemonPluginSet) debugPagesNeedOffer() bool {
	return set != nil && set.policy.DebugPagesNeedOffer
}

// probeAgent completes one discovery before the scanner advances to the next vendor.
func (l *RelayLink) probeAgent(ctx context.Context, vendor string, bins []string, discover agentDiscoveryFunc) wire.AgentInfo {
	info := discover(ctx, vendor, bins)
	// Probe contributors need the registered capabilities before adding account facts.
	projectAgentCaps(vendor, &info)
	if info.Installed && l.plugins != nil {
		for _, contributor := range l.plugins.probes {
			contributor.ProbeAgent(ctx, &info)
		}
	}
	return info
}

func (set *daemonPluginSet) helloCaps(stage daemonext.HelloStage, facts daemonext.DaemonFacts) []string {
	if set == nil {
		return nil
	}
	var caps []string
	for _, p := range set.hello {
		caps = append(caps, p.HelloCaps(stage, facts)...)
	}
	return caps
}

// helloSecretUnavailable 取第一个非空的不可用原因。
func (set *daemonPluginSet) helloSecretUnavailable() string {
	if set == nil {
		return ""
	}
	for _, p := range set.hello {
		if reason := p.HelloSecretUnavailable(); reason != "" {
			return reason
		}
	}
	return ""
}

func (set *daemonPluginSet) onHelloAck(ack wire.HelloAck) {
	if set == nil {
		return
	}
	for _, p := range set.helloAcks {
		p.OnHelloAck(ack)
	}
}

func (set *daemonPluginSet) onSessionRemoved(sessionID string) {
	if set == nil {
		return
	}
	for _, p := range set.sessions {
		p.OnSessionRemoved(sessionID)
	}
}

// registerSessionHub 在会话或一次性调用起来时登记它的生态工具入口；没有插件提供时不登记。返回这次登记的注销，
// 调用方在会话或调用结束时调它（与凭据注销同一处）；从不为 nil，可重复调用。
func (set *daemonPluginSet) registerSessionHub(ctx context.Context, callID string, access *wire.AppMCPAccess, env map[string]string, vendor string) func() {
	if set == nil {
		return func() {}
	}
	releases := make([]func(), 0, len(set.hubs))
	for _, p := range set.hubs {
		releases = append(releases, p.RegisterSessionHub(ctx, callID, access, env, vendor))
	}
	return func() {
		for _, release := range releases {
			release()
		}
	}
}

// sessionHub 按调用身份取生态工具入口；取第一个有的。
func (set *daemonPluginSet) sessionHub(callID string) (daemonext.SessionToolHub, bool) {
	if set == nil {
		return nil, false
	}
	for _, p := range set.hubs {
		if hub, ok := p.SessionHub(callID); ok {
			return hub, true
		}
	}
	return nil, false
}

// appendInstructions 在核心指引之后追加插件的指引。
func (set *daemonPluginSet) appendInstructions(out, profile string, locale agenttext.Locale) string {
	return set.appendStageInstructions(daemonext.InstructionsAfterCore, out, profile, locale)
}

// appendContractInstructions 在有人在看的连接的行动约定之后追加插件的指引。
func (set *daemonPluginSet) appendContractInstructions(out, profile string, locale agenttext.Locale) string {
	return set.appendStageInstructions(daemonext.InstructionsAfterContract, out, profile, locale)
}

func (set *daemonPluginSet) appendStageInstructions(stage daemonext.InstructionStage, out, profile string, locale agenttext.Locale) string {
	if set == nil {
		return out
	}
	for _, p := range set.instructions {
		out = p.AppendInstructions(stage, out, profile, locale)
	}
	return out
}

func (set *daemonPluginSet) amendToolSchema(name string, schema map[string]any) map[string]any {
	if set != nil {
		for _, amender := range set.amenders {
			schema = amender.AmendToolSchema(name, schema)
		}
	}
	return schema
}

func (set *daemonPluginSet) textOverlay() sessiontools.TextOverlay {
	if set == nil || set.overlay == nil {
		return sessiontools.TextOverlay{}
	}
	return *set.overlay
}

// amendToolDescriptions 在列出的工具上叠插件改写的说明，返回新切片，不改传入的那份。
func (set *daemonPluginSet) amendToolDescriptions(tools []mcpTool) []mcpTool {
	if set == nil || set.overlay == nil && len(set.describers) == 0 {
		return tools
	}
	overlay := set.textOverlay()
	out := slices.Clone(tools)
	for i := range out {
		tool := overlay.Tool(sessiontools.Tool{
			Description: out[i].Description,
			InputSchema: out[i].InputSchema,
		})
		out[i].Description = tool.Description
		out[i].InputSchema = tool.InputSchema
		for _, describer := range set.describers {
			out[i].Description = describer.AmendToolDescription(out[i].Name, out[i].Description)
		}
	}
	return out
}

// memoryTools 在记忆层工具上叠插件的入参补丁，再在末尾追加没有 ToolLister 的插件的本地工具。
func (set *daemonPluginSet) memoryTools(tools []mcpTool) []mcpTool {
	if set == nil {
		return tools
	}
	for i := range tools {
		tools[i].InputSchema = set.amendToolSchema(tools[i].Name, tools[i].InputSchema)
	}
	return appendPluginTools(tools, set.tools)
}

// listedTools 是有 ToolLister 的插件在这条连接上列出的本地工具。
func (set *daemonPluginSet) listedTools(ctx context.Context, profile string, role wire.ActionRole) []mcpTool {
	if set == nil {
		return nil
	}
	var out []mcpTool
	for _, entry := range set.listed {
		if entry.lister.LocalToolsListed(ctx, profile, role) {
			out = appendPluginTools(out, entry.tools)
		}
	}
	return out
}

// listerToolCatalog 是有 ToolLister 的插件的全部本地工具，参数核对用（列不列都核对）。
func (set *daemonPluginSet) listerToolCatalog() []mcpTool {
	if set == nil {
		return nil
	}
	var out []mcpTool
	for _, entry := range set.listed {
		out = appendPluginTools(out, entry.tools)
	}
	return out
}

func appendPluginTools(out []mcpTool, tools []sessiontools.Tool) []mcpTool {
	for _, tool := range tools {
		out = append(out, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
	}
	return out
}

// localToolOffered 判这个本地工具有没有（没有 ToolLister 的）插件提供。
func (set *daemonPluginSet) localToolOffered(name string) bool {
	if set == nil {
		return false
	}
	for _, tool := range set.tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

func (set *daemonPluginSet) callLocalTool(s *mcpServer, ctx context.Context, name string, raw json.RawMessage) (toolResult, bool) {
	if set == nil {
		return toolResult{}, false
	}
	for _, p := range set.callers {
		if result, ok := p.CallLocalTool(s, ctx, name, raw); ok {
			return textResult(result.Text, result.IsError), true
		}
	}
	return toolResult{}, false
}

func (set *daemonPluginSet) serveSocketAsk(srv *mcpServer, conn net.Conn, r *bufio.Reader, line []byte, acceptedAt time.Time) bool {
	if set == nil {
		return false
	}
	for _, p := range set.asks {
		if p.ServeSocketAsk(srv, conn, r, line, acceptedAt) {
			return true
		}
	}
	return false
}

// identityReleased 是会话凭据作废时的回调；没有插件要听时为 nil。
func (set *daemonPluginSet) identityReleased() func(*mcpIdentity) {
	if set == nil || len(set.identities) == 0 {
		return nil
	}
	return func(ident *mcpIdentity) {
		for _, p := range set.identities {
			p.IdentityReleased(ident.sessionID, sessionIdentity(ident))
		}
	}
}

// secretEligible 判这个会话能不能用插件的密钥交付；任一插件认可即可。
func (set *daemonPluginSet) secretEligible(vendor, kind, purpose string) bool {
	if set == nil {
		return false
	}
	for _, p := range set.eligibility {
		if p.SessionEligible(vendor, kind, purpose) {
			return true
		}
	}
	return false
}

func (set *daemonPluginSet) gatewayChannel(channel string) func(daemonext.ModelGateway) daemonext.GatewayChannel {
	if set == nil {
		return nil
	}
	return set.channels[channel]
}
