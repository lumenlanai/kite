package relay

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// action_effort.go —— 新建行动时的思考深度（合同）。
//
// 🔴 选项只来自那台机器上那个 CLI 自己说的清单（daemon 能力上报的 Efforts，与「刷新可选项」同源），
// 不拿一套通用的档位去冒充各家的能力。清单为空 = 这家给不出清单，只能用「智能体默认」。
// 交互会话这条路另外收窄到真机核实过启动参数写法的厂商（wire.InteractiveEffortSupported）：
// 能列出却拼不进启动参数的深度，给了只会「选了没生效」。

// 对外的能力标识：服务端支持本合同的确定信号（GET /v1/action-templates 顶层 capabilities）。
const (
	capabilityTaskEffort            = "task.effort"
	capabilityWorkflowReplyGuard    = "workflow.replyPendingGuard"
	capabilityTaskHandoffExpectMain = "task.handoffExpectedMain"
)

func actionCapabilities() []string {
	return []string{capabilityTaskEffort, capabilityWorkflowReplyGuard, capabilityTaskHandoffExpectMain, capabilityTaskModel}
}

// 深度不被接受时的码（400）。
const errEffortUnsupported = "effort_unsupported"

// 深度依赖所选模型，但没有给模型：明确拒绝，不悄悄套默认模型。
const errEffortRequiresModel = "effort_requires_model"

// reportedAgentEfforts 取这台机器上这一家自报的深度清单：先看 daemon 能力上报，没有再看用户刷新时落下的那份。
// 两者是同一个探针（probeAgentRunOptions）的产物；都没有就是给不出清单。
func (a *App) reportedAgentEfforts(ctx context.Context, machineID, agent string) []string {
	if isDSHVendor(agent) {
		return a.readinessEffortsForModel(ctx, machineID, agent, "")
	}
	return a.reportedAgentList(ctx, machineID, agent,
		func(info AgentInfo) []string { return info.Efforts },
		func(s agentRunOptionsSnapshot) []string { return s.Efforts },
		normalizeEffortList)
}

// reportedAgentList 是「这台机器上这一家自报的某一类清单」的唯一取法（深度 / 模型共用）：
// 先看 daemon 能力上报（已装且清单非空），没有再看用户刷新时落下的缓存；都没有返回 nil。
func (a *App) reportedAgentList(ctx context.Context, machineID, agent string,
	fromInfo func(AgentInfo) []string, fromSnapshot func(agentRunOptionsSnapshot) []string,
	normalize func([]string) []string) []string {
	agent = strings.TrimSpace(agent)
	if agent == "" {
		return nil
	}
	if machine, ok := a.registry.Get(machineID); ok {
		reported := machine.ReportedAgents
		if len(reported) == 0 {
			reported = machine.Agents
		}
		wanted := wire.VendorOf(agent)
		for _, info := range reported {
			vendor := info.Vendor
			if vendor == "" {
				vendor = info.Name
			}
			if (info.Name == agent || wire.VendorOf(vendor) == wanted) && info.Installed {
				if len(fromInfo(info)) > 0 || (a.hub != nil && a.hub.DaemonOnline(machineID) && info.ModelsRead != nil) {
					return normalize(fromInfo(info))
				}
			}
		}
	}
	if a.agentOptions != nil {
		cached, err := a.runOptionsSnapshots(ctx, machineID)
		if err == nil {
			if snapshot, found := cached[agentRunOptionsKey(machineID, agent)]; found && snapshot.usable() {
				return normalize(fromSnapshot(snapshot))
			}
		}
	}
	return nil
}

func normalizeEffortList(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] || !wire.EffortValueValid(v) {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// modelEffortsOf 取这台机器上这一家「按模型给」的深度表（model → 档位，空数组 = 这个模型不能调深度）。
// OpenCode 2.x 与声明了按模型深度的 ACP 承载都能提供这张表。
func (a *App) modelEffortsOf(ctx context.Context, machineID, agent string) map[string][]string {
	switch {
	case wire.VendorOf(agent) == "opencode":
		if allowed, _ := a.opencodeSelectionAllowed(ctx, machineID, agent); allowed {
			return a.reportedAgentModelEfforts(ctx, machineID, agent)
		}
	case isDSHVendor(agent):
		if a.machineDeclaresDSHACP(machineID) {
			return a.reportedAgentModelEfforts(ctx, machineID, agent)
		}
	default:
		if info, ok := a.reportedAgentInfo(machineID, agent); ok && info.Caps != nil && info.Caps.ACP && info.Caps.PerModelEfforts {
			return a.reportedAgentModelEfforts(ctx, machineID, agent)
		}
	}
	return nil
}

// dshEffortsForModel：DeepSeek 在所选模型上自己声明的档位。没选模型、没有按模型的表、表里没有这个模型 → ok=false，
// 调用方退回扁平清单（默认模型那一份）。
func (a *App) dshEffortsForModel(ctx context.Context, machineID, agent, model string) ([]string, bool) {
	if !isDSHVendor(agent) {
		return nil, false
	}
	return a.readinessEffortsForModel(ctx, machineID, agent, model), true
}

// interactiveEffortOptions 是陪同主对话（交互会话）能选的扁平深度清单：自报清单 ∩ 交互启动有已核实写法的厂商。
//
// 机器上的 daemon 还没声明 tty.effort.v1（旧版本会丢掉深度却照报）时一律回空：那台机器上选了也不会生效。
// OpenCode 2.x 的深度**按模型给**，不在这份扁平清单里（见 reportedAgentModelEfforts）；1.x / 判不出也不开放。
func (a *App) interactiveEffortOptions(ctx context.Context, machineID, agent string) []string {
	if isDSHVendor(agent) {
		if !a.machineDeclaresDSHACP(machineID) {
			return []string{}
		}
		return normalizeEffortList(a.reportedAgentEfforts(ctx, machineID, agent))
	}
	if !wire.InteractiveEffortSupported(agent) {
		return []string{}
	}
	if wire.VendorOf(agent) == "opencode" {
		return []string{}
	}
	if a.hub == nil || !a.hub.DaemonSupportsTTYEffort(machineID) {
		return []string{}
	}
	out := a.reportedAgentEfforts(ctx, machineID, agent)
	if out == nil {
		return []string{}
	}
	return out
}

// checkSessionEffort 判定「在这台机器上用这个智能体起交互会话，能不能选这一档」：与 start_companion 同一口径
// （companion 清单 = 交互会话可选）。空串 = 智能体默认，总是可以；清单外 → effort_unsupported，不悄悄改成默认。
//
// OpenCode 2.x 的深度依赖所选模型：带深度不带模型 → effort_requires_model；模型给错 / 这一档不在
// 该模型的 variants 里 → effort_unsupported。claude / codex 不受影响（只带深度、不带模型照旧放行）。
func (a *App) checkSessionEffort(ctx context.Context, machineID, agent, model, effort string) error {
	effort = strings.TrimSpace(effort)
	if effort == "" {
		return nil
	}
	if a.teamPolicy().TeamWorkspaceMachine(machineID) {
		return a.checkTeamModel(ctx, machineID, agent, model, effort, "interactive")
	}
	if isDSHVendor(agent) && !a.machineDeclaresDSHACP(machineID) {
		return hintedError{code: wire.DSHUpdateRequired, hint: dshUpdateRequiredMessage}
	}
	if wire.VendorOf(agent) == "opencode" {
		if strings.TrimSpace(model) == "" {
			return hintedError{code: errEffortRequiresModel, hint: "OpenCode 的思考深度按模型不同。先选模型，再用 list_action_options 的 effortOptions[].modelEfforts 看这个模型有哪些档位；没有档位的模型不选深度。"}
		}
		if allowed, _ := a.opencodeSelectionAllowed(ctx, machineID, agent); !allowed {
			return hintedError{code: errEffortUnsupported, hint: "这台机器上的 OpenCode 不支持选思考深度（只有 2.x 且已更新接入程序的机器可以）。模型与深度都用智能体默认即可。"}
		}
		if !effortAllowed(a.reportedAgentModelEfforts(ctx, machineID, agent)[strings.TrimSpace(model)], effort) {
			return hintedError{code: errEffortUnsupported, hint: "这个模型在 OpenCode 里没有这一档。用 list_action_options 的 effortOptions[].modelEfforts 看该模型实际有哪些档位；没有档位的模型不选深度。"}
		}
		return nil
	}
	if list, perModel := a.dshEffortsForModel(ctx, machineID, agent, model); perModel {
		if effortAllowed(list, effort) {
			return nil
		}
		return hintedError{code: errEffortUnsupported, hint: "这个模型在 DeepSeek 里没有这一档。用 list_action_options 的 effortOptions[].modelEfforts 看该模型实际有哪些档位；没有档位的模型不选深度。"}
	}
	if table := a.modelEffortsOf(ctx, machineID, agent); len(table) > 0 {
		model = strings.TrimSpace(model)
		if model == "" {
			return hintedError{code: errEffortRequiresModel, hint: agenttext.T(agenttext.ZH, "relay.start_effort.requires_model", nil)}
		}
		if effortAllowed(table[model], effort) {
			return nil
		}
		return hintedError{code: errEffortUnsupported, hint: agenttext.T(agenttext.ZH, "relay.start_effort.not_listed", nil)}
	}
	if effortAllowed(a.interactiveEffortOptions(ctx, machineID, agent), effort) {
		return nil
	}
	return hintedError{code: errEffortUnsupported, hint: "这台机器上这个智能体不能选这一档。先用 list_action_options 看 companion 列出的值；列表为空就只能用智能体默认（不填 effort）。"}
}

func effortAllowed(options []string, effort string) bool {
	for _, v := range options {
		if v == effort {
			return true
		}
	}
	return false
}

// effortOptionView 是「这台机器上这一家能选哪些深度」的一行。Efforts 为空 = 只能用智能体默认。
type effortOptionView struct {
	DefaultEffort   string   `json:"defaultEffort,omitempty"`
	UpgradeRequired bool     `json:"upgradeRequired,omitempty"`
	MachineID       string   `json:"machineId"`
	Agent           string   `json:"agent"`
	Online          bool     `json:"online"`
	Companion       []string `json:"companion"` // 陪同主对话（交互会话）可选（扁平档位；opencode 为空）
	// ModelEfforts 是按模型给的档位（opencode 2.x、DeepSeek）：model → 可选档位。
	// opencode 非空时 **Companion 无意义**；DeepSeek 的 Companion 是默认模型那一份，所选模型在表里就以表为准。
	// 前端与 MCP 都必须按所选模型取；模型没有档位 = 不渲染深度项。
	ModelEfforts map[string][]string `json:"modelEfforts,omitempty"`
	// Purposes / Dispatchable 是这台电脑的用途与能否派活；只在 MCP 的机器候选里带，网页接口不下发。
	Purposes     []MachinePurpose `json:"purposes,omitempty"`
	Dispatchable *bool            `json:"dispatchable,omitempty"`
}

// effortOptionsFor 列出 actor 可见机器上已装智能体的可选深度（陪同主对话用）。
func (a *App) effortOptionsFor(ctx context.Context, actor string) []effortOptionView {
	ctx = a.withRunOptionsBatch(withReadinessCacheOnly(ctx), actor)
	out := []effortOptionView{}
	for _, machine := range a.registry.List() {
		if !a.machineVisibleTo(actor, machine.ID) {
			continue
		}
		reported := machine.ReportedAgents
		if len(reported) == 0 {
			reported = machine.Agents
		}
		for _, info := range reported {
			if !info.Installed {
				continue
			}
			view := effortOptionView{
				MachineID: machine.ID, Agent: info.Name, Online: a.hub != nil && a.hub.DaemonOnline(machine.ID),
				Companion:       a.interactiveEffortOptions(ctx, machine.ID, info.Name),
				UpgradeRequired: isDSHVendor(info.Name) && a.hub != nil && a.hub.DaemonOnline(machine.ID) && !a.machineDeclaresDSHACP(machine.ID),
			}
			if wire.VendorOf(info.Name) == "opencode" {
				view.ModelEfforts = a.modelEffortsOf(ctx, machine.ID, info.Name)
			} else {
				view.DefaultEffort = a.readinessDefaultEffort(ctx, machine.ID, info.Name, info.DefaultEffort)
				// DeepSeek：Companion 是默认模型那一份，所选模型有自己的表时以 ModelEfforts 为准。
				view.ModelEfforts = a.modelEffortsOf(ctx, machine.ID, info.Name)
			}
			out = append(out, view)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].MachineID != out[j].MachineID {
			return out[i].MachineID < out[j].MachineID
		}
		return out[i].Agent < out[j].Agent
	})
	return out
}

// taskEffectiveView 是陪同主对话的生效配置。Effort 空串 = 智能体默认。
type taskEffectiveView struct {
	Agent  string `json:"agent"`
	Effort string `json:"effort"`
	// Model：主对话用的模型，空串 = 智能体默认（此时不出现在响应里，与此前的响应逐字节一致）。
	Model string `json:"model,omitempty"`
	// ModelLabel / Provider / ProviderLabel：Model 的显示名与厂商，转述给用户时用显示名。
	ModelLabel    string `json:"modelLabel,omitempty"`
	Provider      string `json:"provider,omitempty"`
	ProviderLabel string `json:"providerLabel,omitempty"`
	// Source / Tier：生效配置的来源（explicit / tier / default，见 dispatch_policy.go）与贡献了取值的分档任务类型。
	// 只出现在派发预览与新建结果里；行动记录等其它位置不带，与此前逐字节一致。
	Source string `json:"source,omitempty"`
	Tier   string `json:"tier,omitempty"`
}

// ── 谁能代表用户本人起 / 停 / 答复行动──────────────────────────────

// humanActionIdentity 报告这次请求能不能代表用户本人起 / 停 / 答复行动、交接主对话。
//
// 接受账号本人的网页会话，也接受 aud 为 kite-delegated 且签发客户端在
// KITE_RELAY_APP_ACTION_CLIENTS 白名单中的手机应用委托。默认白名单只包含手机应用的签发客户端。
// 使用其他受众或来自白名单以外客户端的票据，即使带 kite:sessions.write 也会被拒。
// 智能体凭据（kat_…）同样不能通过用户面验签。
func (a *App) humanActionIdentity(c *gin.Context) bool {
	value, ok := c.Get("identity")
	if !ok {
		return true // dev 逃生身份与既有测试：沿用账号面
	}
	id, _ := value.(Identity)
	if !id.IsDelegated() {
		// 非委托也不一律当本人：daemon 登录票在验票时已被拒；远程凭据（kat_）上下文里也写了网页受众，
		// 单独排除。与 cc_ 守卫、发布确认的 isUserWebSession 同一口径。
		if _, agent := c.Get("agentCredential"); agent {
			return false
		}
		return a.isUserWebIdentity(id)
	}
	return a.delegatedPolicy != nil && a.delegatedPolicy.HumanActionAllowed(id)
}

// requireHumanAction 拒绝既非用户本人也非允许的手机应用委托的请求，写入 403 {"error": code} 并返回 false。
func (a *App) requireHumanAction(c *gin.Context, code string) bool {
	if a.humanActionIdentity(c) {
		return true
	}
	c.JSON(http.StatusForbidden, gin.H{"error": code})
	return false
}

// delegatedTicket 报告这次请求是不是委托短票（答复必须带等待标识，见 replyWorkflow）。
func delegatedTicket(c *gin.Context) bool {
	value, ok := c.Get("identity")
	if !ok {
		return false
	}
	id, _ := value.(Identity)
	return id.IsDelegated()
}

// One bounded fallback lookup per visible fleet, including empty/error results.
// A context value is scoped to this response and carries no state across actors.
type runOptionsBatchKey struct{}
type runOptionsBatch struct {
	rows map[string]agentRunOptionsSnapshot
	err  error
}

func (a *App) withRunOptionsBatch(ctx context.Context, actor string) context.Context {
	if _, ok := ctx.Value(runOptionsBatchKey{}).(runOptionsBatch); ok {
		return ctx
	}
	var ids []string
	for _, machine := range a.registry.List() {
		if a.machineVisibleTo(actor, machine.ID) {
			ids = append(ids, machine.ID)
		}
	}
	batch := runOptionsBatch{}
	if a.agentOptions != nil && len(ids) > 0 {
		batch.rows, batch.err = a.agentOptions.ListAgentRunOptions(ctx, ids)
	}
	return context.WithValue(ctx, runOptionsBatchKey{}, batch)
}
func (a *App) runOptionsSnapshots(ctx context.Context, machineID string) (map[string]agentRunOptionsSnapshot, error) {
	if batch, ok := ctx.Value(runOptionsBatchKey{}).(runOptionsBatch); ok {
		return batch.rows, batch.err
	}
	if r := snapshotReadsFrom(ctx); r != nil {
		return r.runOptions(ctx, machineID)
	}
	return a.agentOptions.ListAgentRunOptions(ctx, []string{machineID})
}
