package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

// relayCaps 合并装上的插件声明的能力：任一插件有，这一版就有。
func relayCaps(plugins []ext.RelayPlugin) ext.Caps {
	var caps ext.Caps
	for _, p := range plugins {
		provider, ok := p.(ext.CapsProvider)
		if !ok {
			continue
		}
		c := provider.Caps()
		caps.TeamPolicy = caps.TeamPolicy || c.TeamPolicy
		caps.PlatformPush = caps.PlatformPush || c.PlatformPush
		caps.PortTunnel = caps.PortTunnel || c.PortTunnel
		caps.PlainMigrateOnly = caps.PlainMigrateOnly || c.PlainMigrateOnly
		caps.NotifyChannelsHidden = caps.NotifyChannelsHidden || c.NotifyChannelsHidden
		caps.DisableBots = caps.DisableBots || c.DisableBots
		caps.ObjectStoreOptional = caps.ObjectStoreOptional || c.ObjectStoreOptional
	}
	return caps
}

func (a *App) hasTeamPolicy() bool {
	return a.caps.TeamPolicy
}

// containerToolNames covers the service's catalog on both MCP transports.
var containerToolNames = sync.OnceValue(func() map[string]bool {
	names := make(map[string]bool)
	for _, tool := range sessiontools.ContainerTools() {
		names[tool.Name] = true
	}
	return names
})

// pluginToolUnavailable is used by both tools/list and tools/call. The gateway
// supplies the resolved service when checking a package tool.
func (a *App) pluginToolUnavailable(name string, service ...mcpService) bool {
	if sessiontools.IsNotifyTool(name) && a.notifyToolsUnavailable() {
		return true
	}
	if !a.opsEnabled() {
		prefix, loadErr := a.addonPrefixOf(name)
		if prefix != "" || len(service) != 0 && service[0].AddonInstallID != "" && (loadErr != nil || service[0].CatalogID != "") {
			return true
		}
	}
	if sessiontools.IsSSHServerTool(name) && !a.sshServersOn {
		return true
	}
	switch name {
	case sessiontools.StartMachineEnrollment, sessiontools.GetMachineEnrollment:
		return a.installEnvironment["KITE_DAEMON_ACCOUNT_BASE_URL"] == ""
	case sessiontools.ListAccountDeletionFailures, sessiontools.RedeliverAccountDeletion:
		return a.accountOps == nil
	case sessiontools.ListTeamPOVRequests, sessiontools.UpdateTeamPOVRequest:
		return a.gatedTools[name].call == nil
	}
	if a.contributedTools[name].call != nil {
		return false
	}
	switch name {
	case sessiontools.ListCreatorComputers, sessiontools.ListProjects, sessiontools.GetProject:
		return true
	}
	if sessiontools.CloudServerToolScope(name) != "" {
		return true
	}
	if a.containerProduct.CallTool == nil && containerToolNames()[name] {
		return true
	}
	return sessiontools.IsDesktop(name)
}

// configureRelayPlugins 在打开数据库之前按安装顺序调用插件的 Configure，插件只读自己的环境变量。
func configureRelayPlugins(cfg *Config, plugins []ext.RelayPlugin, getenv func(string) string) error {
	for _, p := range plugins {
		if err := p.Configure(getenv); err != nil {
			return fmt.Errorf("%s: %w", p.Name(), err)
		}
		if defaults, ok := p.(ext.IdentitySettingsProvider); ok && cfg.identityConfig == nil {
			cfg.EnsureIdentityConfiguration(defaults.DefaultIdentityConfiguration())
		}
		if validator, ok := p.(ext.ConfigValidator); ok {
			env := coreEnv(cfg)
			env.IdentityConfig = cfg.IdentityConfiguration()
			env.DatabaseConfigured = cfg.DBDSN != ""
			env.RetentionSweepInterval = cfg.RetentionSweepInterval
			if err := validator.ValidateConfig(env); err != nil {
				return err
			}
		}
		cfg.registerPluginConfigKeys(p)
	}
	return nil
}

func (cfg *Config) registerPluginConfigKeys(plugin ext.RelayPlugin) {
	provider, ok := plugin.(ext.ConfigProvider)
	if !ok {
		return
	}
	keys := slices.Concat(cfg.pluginConfigKeys[plugin.Name()], provider.ConfigKeys())
	slices.Sort(keys)
	if cfg.pluginConfigKeys == nil {
		cfg.pluginConfigKeys = make(map[string][]string)
	}
	cfg.pluginConfigKeys[plugin.Name()] = slices.Compact(keys)
}

// startRelayPlugins binds the selected instances before starting them in installation order.
func (a *App) startRelayPlugins(installed []ext.RelayPlugin) {
	for _, p := range installed {
		if provider, ok := p.(ext.EditionServicePreparer); ok {
			provider.PrepareEditionServices(a)
		}
		if source, ok := p.(ext.WebInterceptorProvider); ok {
			a.mounts.interceptors = append(a.mounts.interceptors, source.WebInterceptor())
		}
		if access, ok := p.(ext.ReleaseAccess); ok {
			if a.releaseAccess != nil {
				panic("multiple release access providers")
			}
			a.releaseAccess = access
		}
	}
	a.pluginLoops = pluginLoopRegistrations(installed)
	for _, p := range installed {
		if provider, ok := p.(sessiontools.RenameProvider); ok {
			if a.toolRenames == nil {
				a.toolRenames = make(sessiontools.ToolRenames)
			}
			for old, replacement := range provider.ToolRenames() {
				if a.toolRenames[old] != "" {
					panic("duplicate MCP rename: " + old)
				}
				a.toolRenames[old] = replacement
			}
		}
		if families, ok := p.(ext.DecisionFamilyProvider); ok {
			a.decisionFamilies = append(a.decisionFamilies, families.DecisionFamilies()...)
		}
		if verifier, ok := p.(ext.DeviceConfirmVerifier); ok {
			a.deviceConfirm = verifier
		}
		if ruler, ok := p.(ext.AppCardRuler); ok {
			a.appCardRuler = ruler
		}
		a.registerPluginTools(p)
		if target, ok := p.(ext.ContainerTargets); ok {
			a.containerTargets = target
			policy, _ := target.(ext.ContainerStartPolicy)
			observer, _ := target.(ext.ContainerStartObserver)
			savedKeys, _ := target.(ext.ContainerSavedKeys)
			a.containerSessions = &containerSessionEngine{host: a, dispatchPolicy: policy, failureObserver: observer, savedKeys: savedKeys}
		}
		a.startRelayPlugin(p)
	}
}

// startRelayPlugin 调用插件的 Start（核心组装已完成），再登记它的帧与路由（host_mounts.go）。只对装上的插件调用，
// 所以公网版的帧与路由只在公网版挂、团队版的只在团队版挂，与拆分前按版本注册相同。启动失败与同一位置的其它装配错误一样直接 panic。
func (a *App) startRelayPlugin(p ext.RelayPlugin) {
	if err := p.Start(a.backgroundParent(), a); err != nil {
		panic(p.Name() + ": " + err.Error())
	}
	a.mountRelayPlugin(p)
}

// pluginLoopRegistrations 把插件登记的后台循环转成核心循环表的登记项。校验与 registerLoop 相同：
// 字段不许空，名字与核心表、插件之间都不许重。
func pluginLoopRegistrations(plugins []ext.RelayPlugin) []loopRegistration {
	loopRegistry.Lock()
	seen := make(map[string]bool, len(loopRegistry.items))
	for _, item := range loopRegistry.items {
		seen[item.name] = true
	}
	loopRegistry.Unlock()
	var out []loopRegistration
	for _, p := range plugins {
		provider, ok := p.(ext.LoopProvider)
		if !ok {
			continue
		}
		for _, loop := range provider.Loops() {
			if loop.Lane == "" || loop.Name == "" || loop.Phase == "" || loop.Run == nil {
				panic("relay: invalid loop registration")
			}
			if seen[loop.Name] {
				panic("relay: duplicate loop " + loop.Name)
			}
			seen[loop.Name] = true
			run := loop.Run
			out = append(out, loopRegistration{loop.Lane, loop.Name, loopPhase(loop.Phase), func(ctx context.Context, _ *App) { run(ctx) }})
		}
	}
	return out
}

func registerPluginTablePolicies(plugin ext.RelayPlugin) {
	if provider, ok := plugin.(ext.TablePolicyProvider); ok {
		for _, table := range provider.TablePolicies() {
			dbpolicy.Register(dbpolicyTable(table))
		}
	}
}

// dbpolicyTable 把插件给的表策略转成核心表策略登记项，字段一一对应。
func dbpolicyTable(t ext.TablePolicy) dbpolicy.Table {
	var cross []dbpolicy.CrossRef
	for _, ref := range t.CrossCut {
		cross = append(cross, dbpolicy.CrossRef{File: ref.File, Kind: dbpolicy.CrossKind(ref.Kind), Note: ref.Note})
	}
	return dbpolicy.Table{
		Name:            t.Name,
		CachePlugin:     t.CachePlugin,
		Class:           dbpolicy.Class(t.Class),
		Freshness:       dbpolicy.Freshness(t.Freshness),
		MaxStale:        t.MaxStale,
		Reason:          dbpolicy.Reason(t.Reason),
		Note:            t.Note,
		Home:            t.Home,
		CrossCut:        cross,
		RuntimeColumns:  t.RuntimeColumns,
		MaxWritesPerMin: t.MaxWritesPerMin,
		Retention:       t.Retention,
		Pending:         t.Pending,
	}
}

// Only installed providers can enforce account deletion admission.
func (a *App) operationHooks() ext.OperationHooks {
	if a.accountOps != nil {
		return a.accountOps
	}
	return openAccountOperations{}
}

// gateProvider selects only the installed edition's operation policy.
func (a *App) gateProvider() ext.GateProvider {
	for _, plugin := range a.plugins {
		if gate, ok := plugin.(ext.GateProvider); ok {
			return gate
		}
	}
	return openGates{}
}

type editionSessionObserver struct {
	ext.TeamSessionObserver
	ext.SessionLifecycleObserver
}

// installedProvider picks a capability from the actual deployment in installation order.
func installedProvider[T any](plugins []ext.RelayPlugin, fallback T) T {
	for _, p := range plugins {
		if provider, ok := p.(T); ok {
			return provider
		}
	}
	return fallback
}

func (a *App) sessionObserver() editionSessionObserver {
	return editionSessionObserver{a.teamSessionObserver(), installedProvider[ext.SessionLifecycleObserver](a.plugins, absentHooks{})}
}

type absentHooks struct{}

func (absentHooks) EmitOps(string, map[string]any)                         {}
func (absentHooks) NoteCloudMachineOnline(context.Context, string, string) {}
func (absentHooks) ScheduleCloudMachineOffline(string)                     {}
func (absentHooks) AppRunMachinePresence(string, bool)                     {}
func (absentHooks) SecretOnDaemonConnected(string)                         {}
func (absentHooks) SecretOnSessionEnded(string, string)                    {}

func (a *App) teamToolFilter() ext.TeamToolFilter {
	return installedProvider[ext.TeamToolFilter](a.plugins, singleUserPolicy{})
}

func (a *App) teamMemoryProposals() ext.TeamMemoryProposalProvider {
	return installedProvider[ext.TeamMemoryProposalProvider](a.plugins, absentHooks{})
}

func (a *App) secretDecisionTools() ext.SecretDecisionTools {
	return installedProvider[ext.SecretDecisionTools](a.plugins, absentHooks{})
}

func (a *App) sessionAppProvider() ext.SessionAppProvider {
	return installedProvider[ext.SessionAppProvider](a.plugins, absentHooks{})
}

func (absentHooks) CallTeamMemoryProposal(context.Context, string, string, json.RawMessage, string) (any, error) {
	return nil, errors.New("unknown_tool")
}

// The shared MCP entry points use these responses when an optional service is absent.
func (absentHooks) SecretDecisionToolPage(context.Context, ext.AgentCaller, bool, int, string) (map[string]any, error) {
	return nil, errors.New(string(wire.SecretErrNotOffered))
}
func (absentHooks) SecretToolGet(context.Context, ext.AgentCaller, string) (any, error) {
	return nil, errors.New("not_found")
}
func (absentHooks) SecretToolList(_ context.Context, _ ext.AgentCaller, _ bool, _ int, explicit bool, _ string) ([]map[string]any, error) {
	if explicit {
		return nil, errors.New(string(wire.SecretErrNotOffered))
	}
	return nil, nil
}
func (absentHooks) AppMCPForSession(context.Context, string, string) (*wire.AppMCPAccess, map[string]string) {
	return nil, nil
}
func (absentHooks) SessionApps(context.Context, string, string) (*wire.AppMCPAccess, map[string]string, bool) {
	return nil, nil, false
}

func (a *App) decisionHooks() hostPluginDecisions {
	for _, plugin := range a.plugins {
		if provider, ok := plugin.(ext.RelayDecisionProvider); ok {
			return hostPluginDecisions{provider.RelayDecisions()}
		}
	}
	return hostPluginDecisions{absentHooks{}}
}

type hostPluginDecisions struct{ ext.RelayDecisions }

func (h hostPluginDecisions) ResolveContainerDecision(ctx context.Context, owner, id, status, answer, by, via string) (AgentDecision, bool, error) {
	decision, changed, err := h.RelayDecisions.ResolveContainerDecision(ctx, owner, id, status, answer, by, via)
	return AgentDecision(decision), changed, err
}

func (h hostPluginDecisions) SettleServerAccessDecision(ctx context.Context, decision AgentDecision) {
	h.RelayDecisions.SettleServerAccessDecision(ctx, ext.AgentDecision(decision))
}

func (h hostPluginDecisions) ListMediaQuotes(ctx context.Context, owner, bearer string) ([]decisionView, error) {
	return decisionViewsFromProjections(h.RelayDecisions.ListMediaQuotes(ctx, owner, bearer))
}

func (h hostPluginDecisions) ListReleaseDecisions(ctx context.Context, owner string, limit int) ([]decisionView, error) {
	return decisionViewsFromProjections(h.RelayDecisions.ListReleaseDecisions(ctx, owner, limit))
}

func (h hostPluginDecisions) ListSecretDecisions(c *gin.Context, owner string, pendingOnly bool, limit int, cursor string) ([]decisionView, error) {
	return decisionViewsFromProjections(h.RelayDecisions.ListSecretDecisions(c, owner, pendingOnly, limit, cursor))
}

func decisionViewsFromProjections(rows []ext.DecisionProjection, err error) ([]decisionView, error) {
	if err != nil || rows == nil {
		return nil, err
	}
	views := make([]decisionView, 0, len(rows))
	for _, row := range rows {
		views = append(views, decisionView{ID: row.ID, CreatedAt: row.CreatedAt, ProjectionJSON: row.Payload})
	}
	return views, nil
}

func (absentHooks) DecisionRoute(id string) string {
	if isAgentKeyDecision(id) {
		return decisionRouteAgentKey
	}
	return ""
}

func (absentHooks) AnswerContainerDecision(c *gin.Context, _, _, _ string)  { missingDecision(c) }
func (absentHooks) AnswerPluginDecision(c *gin.Context, _, _, _ string)     { missingDecision(c) }
func (absentHooks) DismissPluginDecision(c *gin.Context, _, _ string)       { missingDecision(c) }
func (absentHooks) AnswerCreateConfirmDecision(c *gin.Context, _, _ string) { missingDecision(c) }
func (absentHooks) AnswerMediaQuoteDecision(c *gin.Context, _, _ string)    { missingDecision(c) }
func (absentHooks) DismissReleaseDecision(c *gin.Context, _, _ string)      { missingDecision(c) }
func missingDecision(c *gin.Context)                                        { c.JSON(404, gin.H{"error": "not_found"}) }

func (absentHooks) GetSecretDecisionPage(c *gin.Context, _ string, _ bool, _ int) {
	c.Header("Cache-Control", "no-store")
	c.JSON(200, gin.H{"kinds": decisionKinds, "decisions": []decisionView{}})
}
func (absentHooks) ListMediaQuotes(context.Context, string, string) ([]ext.DecisionProjection, error) {
	return nil, nil
}
func (absentHooks) ListReleaseDecisions(context.Context, string, int) ([]ext.DecisionProjection, error) {
	return nil, nil
}
func (absentHooks) ListSecretDecisions(*gin.Context, string, bool, int, string) ([]ext.DecisionProjection, error) {
	return nil, nil
}
func (absentHooks) SettleServerAccessDecision(context.Context, ext.AgentDecision) {}
func (absentHooks) ResolveContainerDecision(context.Context, string, string, string, string, string, string) (ext.AgentDecision, bool, error) {
	return ext.AgentDecision{}, false, errors.New("not_found")
}
func (absentHooks) WithdrawSecretTool() (any, error) { return nil, errors.New("not_found") }

func (a *App) teamPolicy() ext.TeamPolicy {
	for _, plugin := range a.plugins {
		if provider, ok := plugin.(ext.TeamPolicy); ok {
			return provider
		}
	}
	return singleUserPolicy{}
}

func (a *App) teamSessionObserver() ext.TeamSessionObserver {
	for _, plugin := range a.plugins {
		if observer, ok := plugin.(ext.TeamSessionObserver); ok {
			return observer
		}
	}
	return singleUserPolicy{}
}

func (a *App) releaseHooks() ext.ReleaseGate {
	access := a.releaseAccess
	if access == nil {
		access = absentHooks{}
	}
	return fleetReleaseGate{app: a, ReleaseAccess: access}
}

func (absentHooks) OfferedTo(string) bool                            { return false }
func (absentHooks) ReleaseEnabled() bool                             { return false }
func (absentHooks) ReleaseToolsOffered(context.Context, string) bool { return false }

type localMachineSources struct{ machines ext.Machines }

func (localMachineSources) SecretsEnabled() bool { return false }

func (s localMachineSources) CreatorOwnsMachine(owner, id string) bool {
	actual, owned, err := s.machines.Owner(id)
	return err == nil && owned && actual == owner && owner != ""
}

func (a *App) ecoSources() ext.EcoSources {
	return installedProvider[ext.EcoSources](a.plugins, localMachineSources{a.Machines()})
}

type openAccountOperations struct{}

func (openAccountOperations) Admit(ctx context.Context, _ string) (context.Context, func(), error) {
	return ctx, func() {}, nil
}
func (openAccountOperations) Allowed(context.Context, string) error        { return nil }
func (openAccountOperations) Fenced(context.Context, string) (bool, error) { return false, nil }
func (openAccountOperations) Wrap(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}
func (openAccountOperations) FencedTx(context.Context, *sql.Tx, string) (bool, error) {
	return false, nil
}

type installedMCPTool struct {
	ext.ToolScope
	Tool             sessiontools.Tool
	Gate             ext.ToolGate
	MaxArgumentBytes int
	call             func(context.Context, ext.ToolCall) (ext.ToolResult, error)
	policy           ext.ToolPolicy
}

var toolBusinessCode = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)

func isToolBusinessCode(code string) bool {
	return len(code) >= 2 && len(code) <= 64 && toolBusinessCode.MatchString(code)
}

type pluginToolError struct {
	error
	normalized error
}

func (e pluginToolError) Unwrap() []error {
	if e.normalized != nil {
		return []error{e.normalized, e.error}
	}
	return []error{e.error}
}

func (a *App) registerPluginTools(p ext.RelayPlugin) {
	policy, hasPolicy := p.(ext.ToolPolicy)
	if hasPolicy {
		a.toolPolicies = append(a.toolPolicies, policy)
	}
	provider, ok := p.(ext.ToolProvider)
	if !ok {
		return
	}
	for _, tool := range provider.Tools() {
		handle := tool.Handle
		if tool.Gate != ext.ToolGateScope {
			if !hasPolicy {
				panic("relay: plugin registers gated tool " + tool.Def.Name + " without ToolPolicy")
			}
			if tool.Scope.UserSession {
				panic("relay: gated tool " + tool.Def.Name + " sets ToolScope.UserSession")
			}
			if tool.Scope.UnrestrictedMachines {
				panic("relay: gated tool " + tool.Def.Name + " sets ToolScope.UnrestrictedMachines")
			}
		}
		if handle != nil {
			handle = func(ctx context.Context, call ext.ToolCall) (ext.ToolResult, error) {
				if tool.Gate == ext.ToolGateScope && tool.Scope.UnrestrictedMachines &&
					(len(call.Caller.Machines) != 0 || call.Caller.MachineMode == machineModeExhausted) {
					return nil, beforeToolEffect(errors.New("machine_scope_denied"))
				}
				result, err := tool.Handle(ctx, call)
				if err == nil {
					return result, nil
				}
				failure := pluginToolError{error: err}
				var hinted *ext.HintedError
				if !errors.As(err, &hinted) && len(toolArgumentDetail(err)) == 0 && isToolBusinessCode(err.Error()) {
					failure.normalized = ext.NewHintedError(err.Error(), "")
				}
				return result, failure
			}
		}
		a.registerPluginTool(p.Name(), installedMCPTool{
			ToolScope: tool.Scope, Tool: tool.Def, Gate: tool.Gate, MaxArgumentBytes: tool.MaxArgumentBytes, call: handle, policy: policy,
		})
	}
}

var editionOverridableTools = map[string]bool{
	"kite_get_install_command":  true,
	"kite_get_install_progress": true,
}

func (a *App) registerPluginTool(provider string, tool installedMCPTool) {
	name := tool.Tool.Name
	if name == "" || tool.call == nil {
		panic("relay plugin " + provider + " supplied an incomplete MCP tool")
	}
	if a.contributedTools[name].call != nil || a.gatedTools[name].call != nil {
		panic("duplicate contributed MCP tool: " + name)
	}
	if tool.Conversation {
		if tool.Gate == ext.ToolGateOperator || tool.Gate == ext.ToolGateMember &&
			(tool.Tool.Annotations == nil || !tool.Tool.Annotations.ReadOnlyHint) {
			panic("relay: conversation tool must be scope-gated or a read-only member tool: " + name)
		}
		if daemonConversationToolNames()[name] {
			panic("relay: conversation tool collides with a built-in daemon tool: " + name)
		}
	}
	if tool.Gate != ext.ToolGateScope {
		if !editionOverridableTools[name] && slices.Contains(commonDescriptionNames(), name) {
			panic("duplicate contributed MCP tool: " + name)
		}
		if a.gatedTools == nil {
			a.gatedTools = make(map[string]installedMCPTool)
			a.catalog.gatedScope = func(name string) string { return a.gatedTools[name].AgentScope }
		}
		a.gatedTools[name] = tool
		a.gatedOrder = append(a.gatedOrder, name)
		return
	}
	if a.contributedTools == nil {
		a.contributedTools = make(map[string]installedMCPTool)
	}
	a.contributedTools[name] = tool
}

func (a *App) toolGate(name string) ext.ToolGate {
	if tool := a.gatedTools[name]; tool.policy != nil && tool.policy.Claims(name) {
		return tool.Gate
	}
	return ext.ToolGateScope
}

func (a *App) gatedDefs(gate ext.ToolGate) []sessiontools.Tool {
	var defs []sessiontools.Tool
	for _, name := range a.gatedOrder {
		if a.toolGate(name) == gate {
			defs = append(defs, a.gatedTools[name].Tool)
		}
	}
	return defs
}

func (a *App) allowedGated(gate ext.ToolGate, access func(string) bool) []sessiontools.Tool {
	var defs []sessiontools.Tool
	for _, name := range a.gatedOrder {
		if a.toolGate(name) == gate && access(name) {
			defs = append(defs, a.gatedTools[name].Tool)
		}
	}
	return defs
}

func (a *App) toolAccess(ctx context.Context, req ext.ToolRequest) func(string) bool {
	checks := make([]func() func(string) bool, 0, len(a.toolPolicies))
	for _, policy := range a.toolPolicies {
		checks = append(checks, sync.OnceValue(func() func(string) bool { return policy.Access(ctx, req) }))
	}
	return func(name string) bool {
		for _, check := range checks {
			if !check()(name) {
				return false
			}
		}
		return true
	}
}

func (a *App) surfaceTool(tool sessiontools.Tool) sessiontools.Tool {
	if a.hasTeamPolicy() {
		return sessiontools.TeamSurfaceTool(a.policySchema(tool))
	}
	return tool
}

func (a *App) policySchema(tool sessiontools.Tool) sessiontools.Tool {
	for _, policy := range a.toolPolicies {
		tool = policy.ToolSchema(tool)
	}
	return tool
}

func (a *App) policyUserSessionTools(ctx context.Context, req ext.ToolRequest, tools []sessiontools.Tool) []sessiontools.Tool {
	for _, policy := range a.toolPolicies {
		tools = policy.UserSessionTools(ctx, req, tools)
	}
	return tools
}

func reqOf(c agentCredential) ext.ToolRequest {
	return ext.ToolRequest{Principal: ext.Principal{Actor: c.Owner}, Credential: (*ext.AgentCaller)(&c)}
}

func pluginOnlyToolNames() []string {
	names := []string{sessiontools.ListTeamPOVRequests, sessiontools.UpdateTeamPOVRequest}
	for _, tool := range sessiontools.CloudServerTools() {
		names = append(names, tool.Name)
	}
	for _, tool := range sessiontools.NotifyTools() {
		names = append(names, tool.Name)
	}
	return names
}

func (a *App) withContributedAgentTools(tools []sessiontools.Tool, c agentCredential) []sessiontools.Tool {
	tools = a.withoutModernToolDeclarations(tools)
	for _, t := range a.contributedTools {
		if t.UnrestrictedMachines && (len(c.Machines) != 0 || c.MachineMode == machineModeExhausted) {
			continue
		}
		if hasScope(ecosystemAgentScopes(c.Scopes), t.AgentScope) {
			tools = append(tools, t.Tool)
		}
	}
	return tools
}

func (a *App) withoutModernToolDeclarations(tools []sessiontools.Tool) []sessiontools.Tool {
	return slices.DeleteFunc(tools, func(tool sessiontools.Tool) bool {
		return a.contributedTools[tool.Name].call != nil
	})
}

func (a *App) descriptionNames() []string {
	a.toolNamesOnce.Do(func() { a.toolNames = a.catalog.descriptionNames() })
	names := slices.Clone(a.toolNames)
	for name := range a.contributedTools {
		names = append(names, name)
	}
	return append(names, a.gatedOrder...)
}

func (a *App) editionToolContracts(tools []sessiontools.Tool) []sessiontools.Tool {
	for i, tool := range tools {
		tool = a.textOverlay.Tool(tool)
		if a.amendToolContract != nil {
			tool = a.amendToolContract(tool)
		}
		tools[i] = tool
	}
	return tools
}

func (a *App) mcpCredentialVault() ext.MCPCredentialVault {
	return installedProvider[ext.MCPCredentialVault](a.plugins, nil)
}
