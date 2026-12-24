package relay

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// model_options.go —— 派发会话可选模型。
//
// 与思考深度（action_effort.go）同一条纪律：
//   - 选项只来自那台机器上那个 CLI 自己说的清单（daemon 能力上报的 Models，与「刷新可选项」同源），
//     模型名保留原名，不拿一套通用名字去冒充各家；清单为空 = 只能用「智能体默认」。
//   - 交互会话这条路另外收窄到真机核实过启动参数写法的厂商（wire.InteractiveModelSupported），
//     并要求 daemon 声明了 tty.model.v1：能列出却拼不进启动参数的模型，给了只会「选了没生效」。
//   - 带了不在可选清单里的值 → 明确拒绝（invalid_model），绝不静默降级成默认；
//     机器上的云鸢还不认模型 → model_upgrade_required，不假装成功。
//   - 不选 = 该机该智能体的默认，行为与此前完全一致。
//   - 读接口只读缓存与 daemon 上报：清单由那台机器上的接入程序自己定期读取（agent_models_refresh.go），
//     relay 不会因为有人来问就去用户机器上起 CLI 进程。

// 模型不被接受时的码。
const (
	errModelInvalid         = "invalid_model"
	errModelUpgradeRequired = "model_upgrade_required"
)

// 对外的能力标识（GET /v1/action-templates 顶层 capabilities）：服务端支持「新建行动 · 陪同」选模型。
const capabilityTaskModel = "task.model"

func normalizeModelList(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] || !wire.ModelValueValid(v) {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// reportedAgentModels 取这台机器上这一家自报的模型清单（同 reportedAgentEfforts 的两级来源）。
func (a *App) reportedAgentModels(ctx context.Context, machineID, agent string) []string {
	if isDSHVendor(agent) {
		return a.readinessModels(ctx, machineID, agent)
	}
	return a.reportedAgentList(ctx, machineID, agent,
		func(info AgentInfo) []string { return info.Models },
		func(s agentRunOptionsSnapshot) []string { return s.Models },
		normalizeModelList)
}

// interactiveModelOptions 是交互会话能选的模型：自报清单 ∩ 交互启动有已核实写法的厂商。
//
// 机器上的 daemon 还没声明 tty.model.v1（旧版本会丢掉模型）时一律回空：那台机器上选了也不会生效。
// OpenCode 还要求这台机器的二进制是 2.x（Features["opencode.standalone"]=="yes"）且 daemon 声明了
// opencode.effort.v1。1.x 的行在 modelOptionsFor 里标 supported=false、reason=version_unsupported。
func (a *App) interactiveModelOptions(ctx context.Context, machineID, agent string) []string {
	return a.interactiveReportedModels(ctx, machineID, agent, a.reportedAgentModels(ctx, machineID, agent))
}

func (a *App) interactiveReportedModels(ctx context.Context, machineID, agent string, reported []string, defaultModel ...string) []string {
	if isDSHVendor(agent) {
		if !a.machineDeclaresDSHACP(machineID) {
			return []string{}
		}
		return reported
	}
	if a.acpModelRow(machineID, agent) {
		if !a.acpModelSelectable(machineID, agent) {
			return []string{}
		}
		return reported
	}
	if !wire.InteractiveModelSupported(agent) {
		return []string{}
	}
	if wire.VendorOf(agent) == "opencode" {
		if allowed, _ := a.opencodeSelectionAllowed(ctx, machineID, agent); !allowed {
			return []string{}
		}
	} else if a.hub == nil || !a.hub.DaemonSupportsTTYModel(machineID) {
		return []string{}
	}
	out := append([]string(nil), reported...)
	var concrete string
	if len(defaultModel) > 0 {
		concrete = defaultModel[0]
	} else if info, ok := a.reportedAgentInfo(machineID, agent); ok {
		concrete = safeDefaultModel(info.DefaultModel)
	}
	if concrete != "" && !modelAllowed(out, concrete) {
		out = append(out, concrete)
	}
	if out == nil {
		return []string{}
	}
	return out
}

// opencodeSelectionAllowed 判定这台机器上的 OpenCode 能不能开放「选模型 / 选深度」：
//   - daemon 没声明 opencode.effort.v1（旧版本）→ 不允许，且 upgrade=true（更新后可用）；
//   - 二进制判定不是 2.x（1.x / refuse）→ 不允许，upgrade=false（不是更新能解决的）；
//   - 2.x → 允许。
func (a *App) opencodeSelectionAllowed(ctx context.Context, machineID, agent string) (allowed, upgrade bool) {
	if wire.VendorOf(agent) != "opencode" {
		return true, false
	}
	if a.hub == nil || !a.hub.DaemonSupportsOpencodeEffort(machineID) {
		return false, true
	}
	info, ok := a.reportedAgentInfo(machineID, agent)
	if !ok {
		return false, false
	}
	return info.Features[wire.AgentFeatureOpencodeStandalone] == "yes", false
}

// reportedAgentInfo 取这台机器上这一家最近一次上报的能力条目。
func (a *App) reportedAgentInfo(machineID, agent string) (AgentInfo, bool) {
	machine, ok := a.registry.Get(machineID)
	if !ok {
		return AgentInfo{}, false
	}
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
			return info, true
		}
	}
	return AgentInfo{}, false
}

// reportedAgentModelEfforts 取「按模型给的思考深度」：先看 daemon 能力上报，没有再看刷新缓存。
// 与 reportedAgentList 同一套两级来源；只有 opencode 2.x 会有值。
func (a *App) reportedAgentModelEfforts(ctx context.Context, machineID, agent string) map[string][]string {
	if isDSHVendor(agent) {
		return a.readinessModelEfforts(ctx, machineID, agent)
	}
	if info, ok := a.reportedAgentInfo(machineID, agent); ok && len(info.ModelEfforts) > 0 {
		return normalizeAgentModelEfforts(info.ModelEfforts)
	}
	if a.agentOptions != nil {
		cached, err := a.runOptionsSnapshots(ctx, machineID)
		if err == nil {
			if snapshot, found := cached[agentRunOptionsKey(machineID, agent)]; found && snapshot.usable() && len(snapshot.ModelEfforts) > 0 {
				return normalizeAgentModelEfforts(snapshot.ModelEfforts)
			}
		}
	}
	return nil
}

func modelAllowed(options []string, model string) bool {
	for _, v := range options {
		if v == model {
			return true
		}
	}
	return false
}

// checkSessionModel 判定「在这台机器上用这个智能体起交互会话，能不能选这个模型」。
// 返回空串 = 可以（含没选模型）；否则是拒绝码（errModelInvalid / errModelUpgradeRequired）。
//
// 顺序有讲究：厂商本来就不开放时说真正的原因（invalid_model），不去怪机器版本旧；
// 只有「厂商开放、而这台机器的云鸢还不认」才说 model_upgrade_required。
func (a *App) checkSessionModel(ctx context.Context, machineID, agent, model string) string {
	model = strings.TrimSpace(model)
	if a.teamPolicy().TeamWorkspaceMachine(machineID) {
		if err := a.checkTeamModel(ctx, machineID, agent, model, "", "interactive"); err != nil {
			return err.Error()
		}
		return ""
	}
	if model == "" {
		return ""
	}
	if isDSHVendor(agent) {
		if !a.machineDeclaresDSHACP(machineID) {
			return wire.DSHUpdateRequired
		}
		if !modelAllowed(a.reportedAgentModels(ctx, machineID, agent), model) {
			return errModelInvalid
		}
		return ""
	}
	if a.acpModelRow(machineID, agent) {
		if !a.acpModelSelectable(machineID, agent) {
			return errModelUpgradeRequired
		}
		if !wire.ModelValueValid(model) || !modelAllowed(a.reportedAgentModels(ctx, machineID, agent), model) {
			return errModelInvalid
		}
		return ""
	}
	if !wire.ModelValueValid(model) || !wire.InteractiveModelSupported(agent) {
		return errModelInvalid
	}
	if wire.VendorOf(agent) == "opencode" {
		allowed, upgrade := a.opencodeSelectionAllowed(ctx, machineID, agent)
		if upgrade {
			return errModelUpgradeRequired
		}
		if !allowed {
			return errModelInvalid
		}
	} else if a.hub == nil || !a.hub.DaemonSupportsTTYModel(machineID) {
		return errModelUpgradeRequired
	}
	if !modelAllowed(a.interactiveModelOptions(ctx, machineID, agent), model) {
		return errModelInvalid
	}
	return ""
}

// 读可选模型的结局（modelOptionView.ReadState）。
const (
	modelsReadReading = "reading"
	modelsReadOK      = "ok"     // 读到了清单
	modelsReadFailed  = "failed" // 读过但没读成（成因见 reason）
	modelsReadNever   = "never"  // 没读过，或那台机器上的接入程序不报这一项
)

func copyModelsRead(in *wire.ModelsRead) *wire.ModelsRead {
	if in == nil {
		return nil
	}
	out := *in
	out.Code = sanitizeReasonCode(out.Code)
	return &out
}

// sanitizeReasonCode 只放行小写字母、数字与下划线的短码：它来自用户机器上的接入程序，
// 原样回给网页与智能体之前先收一道，免得把任意文本当成成因码带出去。
func sanitizeReasonCode(code string) string {
	code = strings.TrimSpace(code)
	if code == "" || len(code) > 48 {
		return ""
	}
	for _, r := range code {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return ""
		}
	}
	return code
}

// modelsReadState 把「清单有没有、最近一次读得怎么样」折成对外的 readState / reason。
//
// 清单非空 → ok。清单为空时分三种：接入程序报了一次没读成的结局 → failed（reason 是失败码，可能为空）；
// 报了成功却没清单 → failed/empty_list；什么都没报 → never。
// 🔴 清单为空时「是没读过」和「读了没读成」必须分开说：此前两者都是同一个空下拉，用户不知道该做什么。
func acpModelsReadState(info AgentInfo, hasModels bool) (state, reason string) {
	read := info.ModelsRead
	if read != nil && read.Reading {
		return modelsReadReading, ""
	}
	if hasModels {
		return modelsReadOK, ""
	}
	if read == nil || read.Status == "" {
		return modelsReadNever, ""
	}
	return modelsReadNever, sanitizeReasonCode(read.Code)
}

func modelsReadState(info AgentInfo, hasModels bool) (state, reason string) {
	if info.ModelsRead != nil && info.ModelsRead.Reading {
		return modelsReadReading, ""
	}
	if isDSHVendor(info.Vendor) && info.RuntimeKey != nil {
		read := info.ModelsRead
		if read == nil {
			return modelsReadNever, ""
		}
		if string(read.Status) == "in_progress" || read.Code == "waiting_for_key" {
			return modelsReadReading, ""
		}
		if read.Status != wire.AgentRunOptionsOK || !hasModels {
			return modelsReadFailed, sanitizeReasonCode(read.Code)
		}
	}
	read := info.ModelsRead
	if read != nil && read.Status != "" && read.Status != wire.AgentRunOptionsOK {
		return modelsReadFailed, sanitizeReasonCode(read.Code)
	}
	if hasModels {
		return modelsReadOK, ""
	}
	if read == nil || read.Status == "" {
		return modelsReadNever, ""
	}
	if read.Status == wire.AgentRunOptionsOK {
		return modelsReadFailed, "empty_list"
	}
	return modelsReadFailed, sanitizeReasonCode(read.Code)
}

type modelCatalog struct {
	models, efforts             []string
	modelEfforts                map[string][]string
	modelLabels                 map[string]string
	defaultModel, defaultEffort string
	readState, reason           string
	// options 是与 models 同序同键的目录项（含 Native，只在 relay 内部用；发往网页前经 publicModelOptions 去掉）。
	options []wire.ModelOption
}

// modelCatalogOf projects one generation of the daemon's model facts for every
// view. In particular, the label and depth of a removed option cannot outlive it.
func (a *App) modelCatalogOf(ctx context.Context, machine string, info AgentInfo) modelCatalog {
	if isDSHVendor(info.Name) || isDSHVendor(info.Vendor) {
		return a.readinessModelCatalog(ctx, machine, info.Installed)
	}
	models, efforts, matrix := info.Models, info.Efforts, info.ModelEfforts
	if len(models) == 0 && info.ModelsRead == nil && a.agentOptions != nil {
		if rows, err := a.runOptionsSnapshots(ctx, machine); err == nil {
			cached := rows[agentRunOptionsKey(machine, info.Name)]
			models, matrix = cached.Models, cached.ModelEfforts
			if len(efforts) == 0 {
				efforts = cached.Efforts
			}
		}
	}
	catalog := modelCatalog{
		defaultModel: safeDefaultModel(info.DefaultModel), defaultEffort: safeDefaultEffort(info.DefaultEffort),
		efforts: normalizeEffortList(efforts),
	}
	reported := normalizeModelList(models)
	catalog.models = a.interactiveReportedModels(ctx, machine, info.Name, reported, catalog.defaultModel)
	catalog.readState, catalog.reason = modelsReadState(info, len(reported) > 0)
	if a.acpModelRow(machine, info.Name) {
		catalog.readState, catalog.reason = acpModelsReadState(info, len(catalog.models) > 0)
	}
	catalog.options = optionsForModels(catalog.models, info.ModelOptions, nil)
	_, catalog.modelEfforts = verifiedModelFacts(info.Name, catalog.models, catalog.options)
	for _, model := range catalog.models {
		if values, ok := matrix[model]; ok {
			if catalog.modelEfforts == nil {
				catalog.modelEfforts = make(map[string][]string)
			}
			catalog.modelEfforts[model] = normalizeEffortList(values)
		}
	}
	catalog.modelLabels = labelsForModelCatalog(info.Name, catalog.models, catalog.defaultModel, info.ModelLabels, catalog.options)
	catalog.options = optionsForModels(catalog.models, info.ModelOptions, catalog.modelLabels)
	return catalog
}

// labelsForModelCatalog 给一批键配显示名：先用上报的，再用各家的命名规则。命名规则按原生 model 部分登记，
// 所以目录里有显式 provider 的项按目录给的 model 部分去查（不从键里反拆）。
func labelsForModelCatalog(vendor string, models []string, defaultModel string, reported map[string]string, catalog ...[]wire.ModelOption) map[string]string {
	var labels map[string]string
	for _, model := range append(append([]string(nil), models...), defaultModel) {
		if model == "" {
			continue
		}
		name := wire.ModelLabelOf(vendor, model, reported)
		if name == "" && len(catalog) > 0 {
			if o, ok := wire.ModelOptionByKey(catalog[0], model); ok && o.Provider != "" && o.Model != "" {
				name = wire.ModelLabelOf(vendor, o.Model, nil)
			}
		}
		if name != "" {
			if labels == nil {
				labels = make(map[string]string)
			}
			labels[model] = name
		}
	}
	return labels
}

// modelOptionView 是「这台机器上这一家起会话能选哪些模型」的一行。Models 为空 = 只能用智能体默认。
type modelOptionView struct {
	CLIVersion   string   `json:"cliVersion,omitempty"`
	ReadAt       string   `json:"readAt,omitempty"`
	DefaultModel string   `json:"defaultModel,omitempty"`
	MachineID    string   `json:"machineId"`
	Agent        string   `json:"agent"`
	Online       bool     `json:"online"`
	Models       []string `json:"models"`
	// Purposes / Dispatchable 是这台电脑的用途与能否派活；只在 MCP 的机器候选里带，网页接口不下发。
	Purposes     []MachinePurpose `json:"purposes,omitempty"`
	Dispatchable *bool            `json:"dispatchable,omitempty"`
	// Supported：这一家属于开放选模型的家。不开放的家界面不显示模型一栏；开放但清单为空 = 只能用智能体默认。
	Supported bool `json:"supported"`
	// UpgradeRequired：这一家本可以选模型，只是这台机器上的云鸢版本还不认——界面据此说「需要更新」，
	// 而不是含糊地把下拉灰掉。只看「开放 + daemon 不认」，与清单读没读到无关。
	UpgradeRequired bool `json:"upgradeRequired,omitempty"`
	// ReadState：这一家的可选模型有没有读到——ok（有清单）/ failed（读过但没读成）/ never（没读过）。
	// Reason 是 failed 时的成因码（界面按码说人话，空 = 没有更具体的说法）。
	// 只对 Supported 的家有意义：界面据此在清单为空时如实说「这台电脑上暂时读不到可选模型」，并给「重新读取」。
	ReadState string `json:"readState"`
	Reason    string `json:"reason,omitempty"`
	// ModelNotes / ModelEfforts：只填真机核实过的模型（wire/switch_models.go），没核实的不写，宁缺不编。
	// ModelNotes[model].autoPermission=false：这个模型不支持权限档「自动」（换过去后每一步会先问用户）；
	// ModelEfforts[model]：这个模型自己的深度档位（空数组 = 不能调深度）。
	ModelNotes   map[string]modelNote `json:"modelNotes,omitempty"`
	ModelEfforts map[string][]string  `json:"modelEfforts,omitempty"`
	ModelLabels  map[string]string    `json:"modelLabels,omitempty"`
	// ModelOptions 是与 Models 同序同键的目录视图：逐项给键、厂商、模型、显示名、厂商显示名与分组（去掉原生值）。
	ModelOptions []wire.ModelOption `json:"modelOptions,omitempty"`
	// ModelGroups 是按厂商聚合的智能体的「厂商 → 模型」两级展示，新建与换模型共用：
	// OpenCode 与 DeepSeek 按目录里显式给出的 provider 分，其它智能体不填。
	// Models 仍是全部完整取值（键），组内 Models 也是键；组与组内都按清单原顺序。
	ModelGroups []modelGroupView `json:"modelGroups,omitempty"`
}

// modelGroupView 是一个厂商组。
type modelGroupView = ext.ModelGroupView

func (a *App) teamModelOptionRow(ctx context.Context, actor, machine, agent string, online, supported, upgradeRequired bool) modelOptionView {
	choices := a.teamPolicy().TeamModelOptions(ctx, actor)
	// 团队目录里的模型是 route/id；对外一律换成规范键（厂商 + 模型），启动与换模型时再由 teamLaunchModel / teamSwitchNative 还原。
	keys := make([]string, 0, len(choices.Models))
	options := make([]wire.ModelOption, 0, len(choices.Models))
	keyOf := make(map[string]string, len(choices.Models))
	for _, launch := range choices.Models {
		ref, ok := teamModelRef(launch)
		if !ok || !ref.Valid() {
			continue
		}
		keyOf[launch] = ref.Key()
		keys = append(keys, ref.Key())
		options = append(options, wire.ModelOption{Key: ref.Key(), Provider: ref.Provider, Model: ref.Model, Native: launch, ProviderLabel: builtinProviderLabels[ref.Provider]})
	}
	efforts := make(map[string][]string, len(choices.ModelEfforts))
	for launch, list := range choices.ModelEfforts {
		if key, ok := keyOf[launch]; ok {
			efforts[key] = list
		}
	}
	groups := make([]modelGroupView, 0, len(choices.ModelGroups))
	for _, g := range choices.ModelGroups {
		converted := modelGroupView{Provider: g.Provider}
		for _, launch := range g.Models {
			if key, ok := keyOf[launch]; ok {
				converted.Models = append(converted.Models, key)
			}
		}
		for _, family := range g.Families {
			convertedFamily := ext.ModelFamilyGroupView{Family: family.Family, FamilyName: family.FamilyName}
			for _, launch := range family.Models {
				if key, ok := keyOf[launch]; ok {
					convertedFamily.Models = append(convertedFamily.Models, key)
				}
			}
			converted.Families = append(converted.Families, convertedFamily)
		}
		groups = append(groups, converted)
	}
	if len(efforts) == 0 {
		efforts = nil
	}
	if len(groups) == 0 {
		groups = nil
	}
	return modelOptionView{MachineID: machine, Agent: agent, Online: online, Supported: supported, UpgradeRequired: upgradeRequired, DefaultModel: keyOf[choices.DefaultModel], Models: keys, ModelOptions: publicModelOptions(options), ModelGroups: groups, ModelEfforts: efforts, ReadState: choices.ReadState, Reason: choices.Reason}
}

// providerModelGroups 按目录里显式给出的 provider 分厂商组（只对按厂商聚合的 OpenCode 与 DeepSeek），保持原顺序；
// 其它智能体、或没有可分组的项回 nil。relay 不从键里反拆 provider。
func providerModelGroups(agent string, options []wire.ModelOption) []modelGroupView {
	if wire.VendorOf(agent) != "opencode" && !isDSHVendor(agent) {
		return nil
	}
	var groups []modelGroupView
	at := map[string]int{}
	for _, o := range options {
		if o.Provider == "" {
			continue
		}
		i, seen := at[o.Provider]
		if !seen {
			i = len(groups)
			at[o.Provider] = i
			groups = append(groups, modelGroupView{Provider: o.Provider})
		}
		groups[i].Models = append(groups[i].Models, o.Key)
	}
	return groups
}

// modelNote 是某个模型的已核实附注。
type modelNote struct {
	AutoPermission *bool `json:"autoPermission,omitempty"`
}

// verifiedModelFacts 从已核实的事实表里挑出这一家这批模型各自的附注与深度档位（以键为索引）。
// 事实表按原生 model 部分登记，所以查表时用目录里的 Model，不拿键去查。
func verifiedModelFacts(agent string, models []string, options []wire.ModelOption) (map[string]modelNote, map[string][]string) {
	var notes map[string]modelNote
	var efforts map[string][]string
	for _, m := range models {
		part := m
		if o, ok := wire.ModelOptionByKey(options, m); ok && o.Model != "" {
			part = o.Model
		}
		if wire.ModelWithoutAutoPermission(agent, part) {
			if notes == nil {
				notes = map[string]modelNote{}
			}
			off := false
			notes[m] = modelNote{AutoPermission: &off}
		}
		if wire.ModelWithoutEffort(agent, part) {
			if efforts == nil {
				efforts = map[string][]string{}
			}
			efforts[m] = []string{}
		}
	}
	return notes, efforts
}

// modelOptionsFor 列出 actor 可见机器上已装智能体的可选模型。
func (a *App) modelOptionsFor(ctx context.Context, actor string) []modelOptionView {
	ctx = a.withRunOptionsBatch(withReadinessCacheOnly(ctx), actor)
	out := []modelOptionView{}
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
			acpSelectable := a.acpModelSelectable(machine.ID, info.Name)
			vendorSupported := wire.InteractiveModelSupported(info.Name) || isDSHVendor(info.Name) || acpSelectable
			supported, upgradeRequired := vendorSupported, false
			if vendorSupported && !acpSelectable {
				if isDSHVendor(info.Name) {
					upgradeRequired = a.hub != nil && a.hub.DaemonOnline(machine.ID) && !a.machineDeclaresDSHACP(machine.ID)
				} else if wire.VendorOf(info.Name) == "opencode" {
					allowed, upgrade := a.opencodeSelectionAllowed(ctx, machine.ID, info.Name)
					// 旧 daemon 也把这一行算「这一家支持选模型」，只是标 upgradeRequired；
					// 1.x / 判不出则整行不开放。
					supported, upgradeRequired = allowed || upgrade, upgrade
				} else if a.hub == nil || !a.hub.DaemonSupportsTTYModel(machine.ID) {
					upgradeRequired = true
				}
			}
			if a.teamPolicy().TeamWorkspaceMachine(machine.ID) && isDSHVendor(info.Name) {
				out = append(out, a.teamModelOptionRow(ctx, actor, machine.ID, info.Name, a.hub != nil && a.hub.DaemonOnline(machine.ID), supported, upgradeRequired))
				continue
			}
			catalog := a.modelCatalogOf(ctx, machine.ID, info)
			if wire.VendorOf(info.Name) == "opencode" {
				if major := convproj.OpenCodeMajor(info.Version); major > 0 && major < 2 {
					supported, upgradeRequired, catalog.reason = false, false, convproj.ReasonVersionUnsupported
				}
			}
			notes, _ := verifiedModelFacts(info.Name, catalog.models, catalog.options)
			var cliVersion, readAt string
			if info.ModelsRead != nil {
				cliVersion = info.ModelsRead.CLIVer
				if !info.ModelsRead.At.IsZero() {
					readAt = info.ModelsRead.At.UTC().Format(time.RFC3339Nano)
				}
			}
			out = append(out, modelOptionView{
				CLIVersion: cliVersion, ReadAt: readAt,
				ModelNotes: notes, ModelEfforts: catalog.modelEfforts, ModelLabels: catalog.modelLabels,
				MachineID: machine.ID, Agent: info.Name, Online: a.hub != nil && a.hub.DaemonOnline(machine.ID),
				Models:          catalog.models,
				ModelOptions:    publicModelOptions(catalog.options),
				DefaultModel:    catalog.defaultModel,
				Supported:       supported,
				UpgradeRequired: upgradeRequired,
				ReadState:       catalog.readState, Reason: catalog.reason,
				ModelGroups: providerModelGroups(info.Name, catalog.options),
			})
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

// modelAuditSuffix 把所选模型记进审计（空 = 不记）。
func modelAuditSuffix(model string) string {
	if model == "" {
		return ""
	}
	return " model=" + model
}

// modelRejection 把拒绝码配上给智能体看的下一步（Error() 仍只回码）。
func modelRejection(code string) error {
	switch code {
	case wire.DSHUpdateRequired:
		return hintedError{code: code, hint: dshUpdateRequiredMessage}
	case errModelUpgradeRequired:
		return hintedError{code: code, hint: agenttext.T(agenttext.ZH, "hint.model_upgrade_required", nil)}
	default:
		return hintedError{code: errModelInvalid, hint: agenttext.T(agenttext.ZH, "hint.model_invalid", nil)}
	}
}

// getModelOptions：新建会话的弹框据此给出模型下拉（只列调用者可见的机器）。
func (a *App) getModelOptions(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	c.Header("Cache-Control", "no-store")
	// 思考深度的可选项一并给出：新建会话的弹框要同时给模型与深度的下拉（按分档预填也要看这一份）。
	ctx := a.withRunOptionsBatch(withReadinessCacheOnly(c.Request.Context()), actor)
	c.JSON(http.StatusOK, gin.H{"modelOptions": a.modelOptionsFor(ctx, actor), "effortOptions": a.effortOptionsFor(ctx, actor)})
}

// actualSessionModel 是陪同行动回显的生效模型：取 daemon 在 session.started 里如实回报的那个，不是请求值。
// 等不到 daemon 回报（8 秒内会话没起来）时无从得知，回请求值——此时响应本身也是「待确认」的。
func (a *App) actualSessionModel(sessionID, requested string) string {
	if requested == "" {
		return ""
	}
	if a.waitSessionReady(sessionID, 8*time.Second) {
		if s, ok := a.sessions.Get(sessionID); ok {
			return s.Model
		}
	}
	return requested
}
