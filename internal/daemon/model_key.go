package daemon

// model_key.go —— 模型规范键（C22）在 daemon 接入层的唯一出口。
//
// 约定：daemon 内部（缓存、能力集 l.agents、会话配置）一律保存各家的**原生值**（native）；
// 只有在「发布目录」这一处才一次性建成 []wire.ModelOption（保留 Native），并且只有见到 relay 在 hello.ack 里
// 声明的 model.key.v1（l.modelKeyCap）才输出键写法，否则照旧输出原生值（ModelOptions 为空）。
//
// helper 清单与用法（A4 的帧换算基于它们做）：
//
//	开关
//	  (l *RelayLink) modelKeyOn() bool              本连接是否见到 ack 里的 model.key.v1
//	  (p *ProcSupervisor) modelKeysOn() bool        同上，给会话层用（l.sup.modelKeys 由 NewRelayLink 接上）
//	  (s *acpSession) modelKeyOn() bool             同上，ACP 会话用（dshOptions.ModelKeyOn）
//	原生值 <-> 引用 / 键
//	  modelRefOfNative(vendor, native) (ModelRef, bool)   各家适配层的 provider 规则；拆不出的返回 false（不进目录）
//	  keyOfNative(vendor, native, options) string         先按目录查 native，再按 vendor 规则拆，最后原样
//	  nativeOfKey(options, key) (string, bool)            按目录把键查回原生值；目录里没有 -> false（调用方回 not-listed）
//	目录的建法（发布处唯一入口）
//	  buildModelOptions(vendor, []modelEntry) []ModelOption   规则、去重（同键只收第一个）、长度与形态校验、agy 一类的分组规则
//	  modelEntriesOf(natives, labels, groups) []modelEntry    由「原生值清单 + 显示名 + 分组」建条目
//	  acpModelEntries(vendor, configOptions) []modelEntry     由 ACP 配置选项建条目（含选项自带分组 / DSH 的厂商名）
//	  acpModelOptions(vendor, configOptions) []ModelOption    上面两步合一，会话内目录（choices、换模型查表）用它
//	  (s *acpSession) modelOptionsLocked() []ModelOption      当前会话的目录（调用方持 s.mu）
//	  (l *RelayLink) catalogOptions(agent) []ModelOption      这台机器该智能体当前的目录（含 Native）
//	出口（输出键或原生值，由开关决定）
//	  (l *RelayLink) publishAgents(agents) []AgentInfo        hello / agents-updated 的唯一过滤处（reportedCustomAgents 调它）
//	  publishModelCatalog(info, options, vendor) AgentInfo    Models / ModelLabels / ModelEfforts / DefaultModel 换成键并带 ModelOptions
//	  (l *RelayLink) publishRunOptions(agent, resp)           AgentRunOptionsResponse 同款
//	  legacyReadinessCatalog(catalog)                         DSH 就绪目录退回原始选项串写法（dsh_readiness.go）
//	  (s *acpSession) modelRefLocked() ModelRef               会话当前模型的「厂商 + 模型」（modelNativeLocked 在 acp_session.go）
//
// agy 一类的分组规则表只在 acp_model_rules_antigravity.go，经 acpModelRulesFor(vendor) 取；
// 别的智能体取到 nil，走不到。这里与别的通用代码里没有任何具体智能体的字面量判断。

import (
	"regexp"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// modelKeyOn 报告本连接的 relay 是否声明了 model.key.v1。
func (l *RelayLink) modelKeyOn() bool { return l != nil && l.modelKeyCap.Load() }

// modelKeysOn 给会话层用：ProcSupervisor 没接上开关（单测最小对象）时按「没见到」处理。
func (p *ProcSupervisor) modelKeysOn() bool { return p != nil && p.modelKeys != nil && p.modelKeys() }

// modelKeyOn 给 ACP 会话用。
func (s *acpSession) modelKeyOn() bool { return s != nil && s.keyOn != nil && s.keyOn() }

// ── 规则表（数据在各家自己的文件里）────────────────────────────────────────────

// acpModelProviderPrefix：原生值以 prefix 开头 -> 该厂商。
type acpModelProviderPrefix struct{ prefix, provider string }

// acpModelGroupRule：显示名匹配 display（第一个捕获组 = 规划模型显示名）-> 该分组。
type acpModelGroupRule struct {
	display *regexp.Regexp
	group   wire.ModelGroup
}

// acpModelRules 是一家智能体的 ACP 接入层声明的规则数据表；只对这一家生效。
type acpModelRules struct {
	providers []acpModelProviderPrefix
	groups    []acpModelGroupRule
}

func (r *acpModelRules) providerOf(native string) string {
	for _, rule := range r.providers {
		if strings.HasPrefix(native, rule.prefix) {
			return rule.provider
		}
	}
	return ""
}

func (r *acpModelRules) groupOf(display string) (*wire.ModelGroup, string) {
	for _, rule := range r.groups {
		if match := rule.display.FindStringSubmatch(display); match != nil {
			group := rule.group
			planner := ""
			if len(match) > 1 {
				planner = match[1]
			}
			return &group, planner
		}
	}
	return nil, ""
}

// acpModelRulesFor 取某家智能体声明的规则表；没声明的（绝大多数）返回 nil。
func acpModelRulesFor(vendor string) *acpModelRules {
	return acpModelRulesByVendor[wire.VendorOf(vendor)]
}

// ── 原生值 <-> 引用 ────────────────────────────────────────────────────────────

// modelAdapter 是一家智能体在「模型标识」上的接入差异，登记在 agent_rows.go 的 modelAdapters 里；
// 具体规则函数各在本家的专属文件里，这里只按登记表属性选择行为，不认任何一家的名字。
type modelAdapter struct {
	// ref 把原生值拆成「厂商 + 模型」；拆不出的返回 false（不进目录）。
	ref func(native string) (wire.ModelRef, bool)
	// nativeMax 是原生值的最长字节数；0 = wire.ModelNativeMaxLen。
	nativeMax int
	// groupNodeIsProvider：ACP 模型选项里的分组节点是「厂商」（只取它的显示名当厂商名），
	// 而不是智能体自己给的模型分组。
	groupNodeIsProvider bool
}

// providerSlashModelRef 适用于原生值本身就是「供应方/模型」的家：providerID 保留大小写，
// model 取第一个斜杠之后，原样保留（可含 `/`、`@`）；没有斜杠就整串当模型、不分厂商。
func providerSlashModelRef(native string) (wire.ModelRef, bool) {
	if provider, model, ok := strings.Cut(native, "/"); ok && provider != "" && model != "" {
		return wire.ModelRef{Provider: provider, Model: model}, true
	}
	return wire.ModelRef{Model: native}, true
}

// modelRefOfNative 按各家适配层的规则把原生值拆成「厂商 + 模型」。拆不出的返回 false，不进目录。
func modelRefOfNative(vendor, native string) (wire.ModelRef, bool) {
	if native == "" {
		return wire.ModelRef{}, false
	}
	if adapter, ok := modelAdapters[wire.VendorOf(vendor)]; ok && adapter.ref != nil {
		return adapter.ref(native)
	}
	if rules := acpModelRulesFor(vendor); rules != nil {
		return wire.ModelRef{Provider: rules.providerOf(native), Model: native}, true
	}
	return wire.ModelRef{Model: native}, true
}

// keyOfNative 把原生值换成键：目录里有就用目录的；没有就按 vendor 规则拆；都不行原样返回。
func keyOfNative(vendor, native string, options []wire.ModelOption) string {
	if option, ok := wire.ModelOptionByNative(options, native); ok {
		return option.Key
	}
	if ref, ok := modelRefOfNative(vendor, native); ok && ref.Valid() {
		return ref.Key()
	}
	return native
}

// nativeOfKey 按目录把键查回原生值；目录里没有这个键返回 false。
func nativeOfKey(options []wire.ModelOption, key string) (string, bool) {
	return wire.NativeOfKey(options, key)
}

// ── 目录的建法 ─────────────────────────────────────────────────────────────────

// modelEntry 是建目录前的一行原料：原生值 + 智能体上报的显示名 + 选项自带的分组 / 厂商名。
type modelEntry struct {
	Native, Label, ProviderLabel string
	Group                        *wire.ModelGroup
}

// modelEntriesOf 由原生值清单（按上报顺序）、显示名与分组建原料。labels / groups 都以原生值为键，缺项不要紧。
func modelEntriesOf(natives []string, labels map[string]string, groups map[string]wire.ModelGroup) []modelEntry {
	entries := make([]modelEntry, 0, len(natives))
	for _, native := range natives {
		entry := modelEntry{Native: native, Label: labels[native]}
		if group, ok := groups[native]; ok {
			copied := group
			entry.Group = &copied
		}
		entries = append(entries, entry)
	}
	return entries
}

// buildModelOptions 在目录发布处一次性把原料建成规范目录，顺序同上报。
// 同键只收第一个（第二个当歧义拒收）；provider 超 40 字节 / 键超 80 字节 / 原生值超长的不收；
// 认不出的新取值照常进目录（可选、可显示），不报错。
// 分组来源：① 条目自带（ACP 选项自带 group）② 该智能体接入层声明的规则表 ③ 都没有就是 nil（默认组）。
func buildModelOptions(vendor string, entries []modelEntry) []wire.ModelOption {
	rules := acpModelRulesFor(vendor)
	nativeMax := wire.ModelNativeMaxLen
	if adapter := modelAdapters[wire.VendorOf(vendor)]; adapter.nativeMax > 0 {
		nativeMax = adapter.nativeMax
	}
	options := make([]wire.ModelOption, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		ref, ok := modelRefOfNative(vendor, entry.Native)
		if !ok || len(entry.Native) > nativeMax {
			continue
		}
		label := entry.Label
		if label == "" {
			label = wire.ModelLabelOf(vendor, entry.Native, nil)
		}
		option, ok := wire.NewModelOption(ref, entry.Native, label)
		if !ok || seen[option.Key] {
			continue
		}
		seen[option.Key] = true
		option.ProviderLabel = entry.ProviderLabel
		option.Group = entry.Group
		if option.Group == nil && rules != nil {
			option.Group, option.Planner = rules.groupOf(entry.Label)
		}
		options = append(options, option)
	}
	return options
}

// acpWrapperGroup 把 ACP 选项里的一层分组节点原样当成模型分组：键用它的 group 标识（没有就用名字）。
func acpWrapperGroup(wrapper dshConfigChoice) *wire.ModelGroup {
	key := wrapper.Group
	if key == "" {
		key = wrapper.Name
	}
	name := sanitizeACPText(wrapper.Name, wire.ModelLabelMaxLen)
	if name == "" {
		name = key
	}
	if key == "" || len(key) > wire.ModelGroupKeyMaxLen {
		return nil
	}
	return &wire.ModelGroup{Key: key, Label: wire.LocalText{ZH: name, EN: name}}
}

// acpModelEntries 由 ACP 配置选项里的模型选项建原料。分组节点的含义按登记表（modelAdapter.groupNodeIsProvider）分：
// 分组节点是厂商的家（只取显示名当 ProviderLabel，厂商本身来自值里的数组第一项）；
// 其它智能体的分组节点是智能体自己给的分组，原样采用。
func acpModelEntries(vendor string, options []dshConfigOption) []modelEntry {
	nodeIsProvider := modelAdapters[wire.VendorOf(vendor)].groupNodeIsProvider
	var entries []modelEntry
	seen := map[string]bool{}
	var walk func(choices []dshConfigChoice, wrapper *dshConfigChoice)
	walk = func(choices []dshConfigChoice, wrapper *dshConfigChoice) {
		for i := range choices {
			choice := choices[i]
			if len(choice.Options) > 0 {
				walk(choice.Options, &choices[i])
				continue
			}
			if choice.Value == "" || seen[choice.Value] || len(runtimeSafeCatalogValues([]string{choice.Value})) == 0 {
				continue
			}
			seen[choice.Value] = true
			entry := modelEntry{Native: choice.Value, Label: sanitizeACPText(choice.Name, wire.ModelLabelMaxLen)}
			if wrapper != nil {
				if nodeIsProvider {
					entry.ProviderLabel = sanitizeACPText(wrapper.Name, wire.ModelLabelMaxLen)
				} else {
					entry.Group = acpWrapperGroup(*wrapper)
				}
			}
			entries = append(entries, entry)
		}
	}
	for _, option := range normalizeDSHOptions(options) {
		if option.ID == dshOptModel {
			walk(option.Options, nil)
		}
	}
	return entries
}

// acpModelOptions 由 ACP 配置选项直接建目录。
func acpModelOptions(vendor string, options []dshConfigOption) []wire.ModelOption {
	return buildModelOptions(vendor, acpModelEntries(vendor, options))
}

// acpModelGroups 取 ACP 选项自带的分组（原生值 -> 分组），随清单一起缓存。没有分组节点返回 nil。
func acpModelGroups(vendor string, options []dshConfigOption, models []string) map[string]wire.ModelGroup {
	var groups map[string]wire.ModelGroup
	for _, entry := range acpModelEntries(vendor, options) {
		if entry.Group == nil || !slices.Contains(models, entry.Native) {
			continue
		}
		if groups == nil {
			groups = make(map[string]wire.ModelGroup)
		}
		groups[entry.Native] = *entry.Group
	}
	return groups
}

// modelOptionsLocked 是当前会话的目录。调用方持 s.mu。
func (s *acpSession) modelOptionsLocked() []wire.ModelOption {
	return acpModelOptions(s.vendor, s.configOptions)
}

// modelRefLocked 是会话当前模型的「厂商 + 模型」；当前值不在目录规则内时只给 Model（原样）。调用方持 s.mu。
func (s *acpSession) modelRefLocked() wire.ModelRef {
	native := s.modelNativeLocked()
	if ref, ok := modelRefOfNative(s.vendor, native); ok {
		return ref
	}
	return wire.ModelRef{Model: native}
}

// catalogOptions 取这台机器该智能体当前的目录（含 Native）：按能力集里的原生清单现建，与对外发布的是同一份。
func (l *RelayLink) catalogOptions(agent string) []wire.ModelOption {
	l.mu.Lock()
	var info wire.AgentInfo
	for _, candidate := range l.agents {
		if candidate.Name == agent {
			info = candidate
			break
		}
	}
	l.mu.Unlock()
	return l.agentCatalogOptions(info)
}

func (l *RelayLink) agentCatalogOptions(info wire.AgentInfo) []wire.ModelOption {
	if len(info.Models) == 0 {
		return nil
	}
	entries := modelEntriesOf(info.Models, info.ModelLabels, l.modelsCache.groupsOf(info.Name))
	return buildModelOptions(info.Name, entries)
}

// ── 出口 ───────────────────────────────────────────────────────────────────────

// publishAgents 返回对外发布的一份能力集：见到 model.key.v1 才把有清单的智能体换成键写法；
// 否则原样（原生值）。不改 l.agents 里的元素，返回新 slice。
func (l *RelayLink) publishAgents(agents []wire.AgentInfo) []wire.AgentInfo {
	if !l.modelKeyOn() {
		return agents
	}
	out := append([]wire.AgentInfo(nil), agents...)
	for i := range out {
		if out[i].Custom != nil || len(out[i].Models) == 0 {
			continue
		}
		out[i] = publishModelCatalog(out[i], l.agentCatalogOptions(out[i]), out[i].Name)
	}
	return out
}

// publishModelCatalog 返回 info 的键写法副本：Models / ModelLabels / ModelEfforts / DefaultModel 都换成键，带 ModelOptions。
func publishModelCatalog(info wire.AgentInfo, options []wire.ModelOption, vendor string) wire.AgentInfo {
	info.ModelOptions = options
	info.Models = wire.ModelOptionKeys(options)
	info.ModelLabels = keyedLabels(options, info.ModelLabels)
	info.ModelEfforts = keyedEfforts(options, info.ModelEfforts)
	if info.DefaultModel != "" {
		info.DefaultModel = keyOfNative(vendor, info.DefaultModel, options)
	}
	return info
}

// publishRunOptions 把「读可选模型」的回应换成键写法（只在见到 model.key.v1 时）。
func (l *RelayLink) publishRunOptions(agent string, resp wire.AgentRunOptionsResponse) wire.AgentRunOptionsResponse {
	if !l.modelKeyOn() || len(resp.Models) == 0 {
		return resp
	}
	options := buildModelOptions(agent, modelEntriesOf(resp.Models, resp.ModelLabels, l.modelsCache.groupsOf(agent)))
	resp.ModelOptions = options
	resp.Models = wire.ModelOptionKeys(options)
	resp.ModelLabels = keyedLabels(options, resp.ModelLabels)
	resp.ModelEfforts = keyedEfforts(options, resp.ModelEfforts)
	return resp
}

// keyedLabels 把「原生值 -> 显示名」换成「键 -> 显示名」；目录里没有的原生值丢掉。
func keyedLabels(options []wire.ModelOption, labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}
	out := make(map[string]string, len(labels))
	for _, option := range options {
		if label := labels[option.Native]; label != "" {
			out[option.Key] = label
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// keyedEfforts 把「原生值 -> 深度」换成「键 -> 深度」。空数组（这个模型不能调深度）原样保留，不退化成 nil。
func keyedEfforts(options []wire.ModelOption, efforts map[string][]string) map[string][]string {
	if len(efforts) == 0 {
		return efforts
	}
	out := make(map[string][]string, len(efforts))
	for _, option := range options {
		if list, ok := efforts[option.Native]; ok {
			out[option.Key] = append([]string{}, list...)
		}
	}
	return out
}
