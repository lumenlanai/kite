package relay

import (
	"context"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/usageagg"
	"github.com/lumenlanai/kite/wire"
)

// model_key.go —— 模型规范键在 relay 里的统一入口（C22）。
//
// 入口之后 relay 内部一律用规范键（厂商 + "/" + 模型，provider 为空时就是模型本身）：
//   - 新 daemon（hello.Caps 含 model.key.v1，目录帧带 ModelOptions）直接给键；
//   - 旧 daemon 与原生写法的目录帧，在收帧处经 wire.LegacyModelRef 一次性换成键，并建 ModelOption{Native: 原值}；
//   - 向机器发 SessionStart / SessionSwitchModel / RemoteAgentRequest 时在 hub 的共同发送点按目录把键查回原生值（见 model_send.go）。
//
// relay 绝不从键里反拆 provider：要 provider 就查目录或用随帧显式字段。

// builtinProviderLabels 是 relay 自己为内置厂商补的显示名（旧 daemon 的目录没有厂商显示名）。
// 不在这里的 provider 取不到名字，显示成「其他来源」。
var builtinProviderLabels = map[string]string{
	"anthropic":         "Anthropic",
	"openai":            "OpenAI",
	"google":            "Google",
	"xai":               "xAI",
	"deepseek":          "DeepSeek",
	"deepseek-official": "DeepSeek",
}

// modelVendor 是 wire.LegacyModelRef 要的厂商串（归一化后的 vendor）。
func modelVendor(agent string) string { return wire.VendorOf(strings.TrimSpace(agent)) }

// legacyRef 是 wire.LegacyModelRef 的薄包装：claude / codex 的旧写法是没有斜杠的原生值，已经带斜杠的是新写法的键
// （按家规则再加一次厂商前缀会变成 anthropic/anthropic/…），原样当键用，不在这里拆它的厂商。
func legacyRef(vendor, raw string, catalog []wire.ModelOption) (wire.ModelRef, bool) {
	if v := wire.VendorOf(vendor); (v == "claude-code" || v == "codex") && strings.Contains(raw, "/") {
		if _, ok := wire.ModelOptionByKey(catalog, raw); !ok {
			ref := wire.ModelRef{Model: raw}
			return ref, ref.Valid()
		}
	}
	return wire.LegacyModelRef(vendor, raw, catalog)
}

// agentModelFacts 是一家智能体收入口之后的模型事实：全部以规范键为索引。
type agentModelFacts struct {
	Models  []string
	Labels  map[string]string
	Efforts map[string][]string
	Default string
	Options []wire.ModelOption
}

// canonAgentModelFacts 把 daemon 上报的清单、显示名、按模型深度与默认模型换成规范键。
// options 非空 = 目录帧自描述为规范键写法，直接采用（无效项不收）；为空 = 原生写法，经 wire.LegacyModelRef 换算，
// 换不了的（没有目录且不是 claude / codex / DSH 数组）键 = 原值、Provider 为空，保持可选可显示；
// 长度或形态不合规（键 > 80 字节）的项不收。
func canonAgentModelFacts(agent string, models []string, labels map[string]string, efforts map[string][]string, def string, options []wire.ModelOption) agentModelFacts {
	var out agentModelFacts
	vendor := modelVendor(agent)
	seen := map[string]bool{}
	nativeKey := map[string]string{}
	add := func(o wire.ModelOption, label string) {
		if o.Key == "" || seen[o.Key] {
			return
		}
		seen[o.Key] = true
		if o.Label == "" {
			o.Label = label
		}
		if o.ProviderLabel == "" {
			o.ProviderLabel = builtinProviderLabels[o.Provider]
		}
		out.Options = append(out.Options, o)
		out.Models = append(out.Models, o.Key)
		if label != "" {
			if out.Labels == nil {
				out.Labels = make(map[string]string)
			}
			out.Labels[o.Key] = label
		}
	}
	if len(options) > 0 {
		for _, o := range options {
			ref := wire.ModelRef{Provider: o.Provider, Model: o.Model}
			if ref.Model == "" {
				ref = wire.ModelRef{Model: o.Key}
			}
			if !ref.Valid() {
				continue
			}
			o.Key, o.Provider, o.Model = ref.Key(), ref.Provider, ref.Model
			label := labels[o.Key]
			if label == "" {
				label = o.Label
			}
			add(o, label)
			if o.Native != "" {
				nativeKey[o.Native] = o.Key
			}
		}
		for key, list := range efforts {
			if seen[key] {
				if out.Efforts == nil {
					out.Efforts = make(map[string][]string)
				}
				out.Efforts[key] = list
			}
		}
		out.Default = def
		if def != "" && !seen[def] {
			if key, ok := nativeKey[def]; ok {
				out.Default = key
			}
		}
		return out
	}
	for _, m := range models {
		m = strings.TrimSpace(m)
		if m == "" || !wire.ModelValueValid(m) {
			continue
		}
		ref, ok := legacyRef(vendor, m, nil)
		if !ok {
			ref = wire.ModelRef{Model: m}
		}
		if !ref.Valid() {
			continue
		}
		label := labels[m]
		if label == "" {
			label = wire.ModelLabelOf(agent, m, nil)
		}
		o := wire.ModelOption{Key: ref.Key(), Provider: ref.Provider, Model: ref.Model, Native: m}
		add(o, label)
		nativeKey[m] = o.Key
	}
	for native, list := range efforts {
		key, ok := nativeKey[native]
		if !ok {
			continue
		}
		if out.Efforts == nil {
			out.Efforts = make(map[string][]string)
		}
		out.Efforts[key] = list
	}
	// 默认模型只收具体型号（别名 opus、default 之类不收）：先在原生值上判，再换成键。
	out.Default = legacyKeyOrEmpty(vendor, safeDefaultModel(strings.TrimSpace(def)), nativeKey, out.Options)
	return out
}

// legacyKeyOrEmpty 把一个原生值换成键：先看这批目录，再经 LegacyModelRef；换不了就原样；超限回空。
func legacyKeyOrEmpty(vendor, native string, nativeKey map[string]string, options []wire.ModelOption) string {
	native = strings.TrimSpace(native)
	if native == "" {
		return ""
	}
	if key, ok := nativeKey[native]; ok {
		return key
	}
	ref, ok := legacyRef(vendor, native, options)
	if !ok {
		ref = wire.ModelRef{Model: native}
	}
	if !ref.Valid() {
		return ""
	}
	return ref.Key()
}

// optionsFromKeys 给一串键建最小目录项（缓存与只有键的来源：没有厂商、没有原生值，原生值回落为模型本身）。
func optionsFromKeys(keys []string, labels map[string]string) []wire.ModelOption {
	out := make([]wire.ModelOption, 0, len(keys))
	for _, k := range keys {
		out = append(out, wire.ModelOption{Key: k, Model: k, Label: labels[k]})
	}
	return out
}

// optionsForModels 按 models 的顺序挑出目录项；目录里没有的补一个只有键的项（如追加进清单的当前具体模型）。
func optionsForModels(models []string, options []wire.ModelOption, labels map[string]string) []wire.ModelOption {
	out := make([]wire.ModelOption, 0, len(models))
	for _, m := range models {
		if o, ok := wire.ModelOptionByKey(options, m); ok {
			if o.Label == "" {
				o.Label = labels[m]
			}
			out = append(out, o)
			continue
		}
		out = append(out, wire.ModelOption{Key: m, Model: m, Label: labels[m]})
	}
	return out
}

// ── 目录访问 ─────────────────────────────────────────────────────────

// modelCatalogOptions 是这台机器上这一家智能体收入口之后的目录（含 Native），顺序同上报。
// DSH 取就绪目录；其它取最近一次能力上报，没有再取刷新缓存（只有键，没有原生值）。
func (a *App) modelCatalogOptions(ctx context.Context, machineID, agent string) []wire.ModelOption {
	if a == nil || a.registry == nil || machineID == "" || strings.TrimSpace(agent) == "" {
		return nil
	}
	if isDSHVendor(agent) {
		// 目录视图只读已有的核实结果，绝不现场核实（见 withReadinessCacheOnly）。
		return a.readinessOptions(withReadinessCacheOnly(ctx), machineID, agent)
	}
	if info, ok := a.reportedAgentInfo(machineID, agent); ok {
		if len(info.ModelOptions) > 0 {
			return append([]wire.ModelOption(nil), info.ModelOptions...)
		}
		if len(info.Models) > 0 {
			return optionsForModels(info.Models, nil, info.ModelLabels)
		}
		if info.ModelsRead != nil && a.hub != nil && a.hub.DaemonOnline(machineID) {
			return nil
		}
	}
	if a.agentOptions != nil {
		if cached, err := a.runOptionsSnapshots(ctx, machineID); err == nil {
			if snapshot, found := cached[agentRunOptionsKey(machineID, agent)]; found && snapshot.usable() {
				return optionsFromKeys(snapshot.Models, nil)
			}
		}
	}
	return nil
}

// ownerModelCatalogOptions 取指定机器的目录；没有机器时取该账号所有电脑目录的并集（按键去重，先出现的为准）。
func (a *App) ownerModelCatalogOptions(ctx context.Context, owner, machineID, agent string) []wire.ModelOption {
	if machineID != "" {
		return a.modelCatalogOptions(ctx, machineID, agent)
	}
	if a == nil || a.registry == nil || owner == "" {
		return nil
	}
	var out []wire.ModelOption
	seen := map[string]bool{}
	for _, id := range a.ownedMachineIDs(owner, "") {
		for _, o := range a.modelCatalogOptions(ctx, id, agent) {
			if seen[o.Key] {
				continue
			}
			seen[o.Key] = true
			out = append(out, o)
		}
	}
	return out
}

// storedModelKey 把一个存量值换成规范键：已经是目录里的键原样通过；是目录里的原生值换成它的键；
// 其余经 wire.LegacyModelRef（先看目录，再按家规则）；没有家规则的值键就是它自己。换不了或超过 80 字节 → ok=false
// （视为「不在清单里」，不截断）。
func (a *App) storedModelKey(ctx context.Context, owner, machineID, agent, stored string) (string, bool) {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		return "", false
	}
	options := a.ownerModelCatalogOptions(ctx, owner, machineID, agent)
	if o, ok := wire.ModelOptionByKey(options, stored); ok {
		return o.Key, true
	}
	if o, ok := wire.ModelOptionByNative(options, stored); ok {
		return o.Key, true
	}
	ref, ok := legacyRef(modelVendor(agent), stored, options)
	if !ok {
		ref = wire.ModelRef{Model: stored}
	}
	if !ref.Valid() {
		return "", false
	}
	return ref.Key(), true
}

// storedUsageBucketKey 把存量用量桶（键@分档 或旧写法）换成「键@分档」：BucketParts 先切分档，键部分走 storedModelKey。
func (a *App) storedUsageBucketKey(ctx context.Context, owner, machineID, agent, bucket string) (string, bool) {
	key, tier := usageagg.BucketParts(bucket)
	if key == "" {
		return "", false
	}
	converted, ok := a.storedModelKey(ctx, owner, machineID, agent, key)
	if !ok {
		return "", false
	}
	joined := usageagg.JoinBucket(converted, tier)
	if len(joined) > wire.ModelKeyMaxLen {
		return "", false
	}
	return joined, true
}

// modelProvider 是目录里这个键的显式 provider；查不到返回空。
func (a *App) modelProvider(ctx context.Context, owner, machineID, agent, key string) string {
	if o, ok := wire.ModelOptionByKey(a.ownerModelCatalogOptions(ctx, owner, machineID, agent), key); ok {
		return o.Provider
	}
	return ""
}

// ── 收入口：旧 daemon 的值换成键 ─────────────────────────────────────

// daemonModelKeyCap 报告这台机器的 daemon 是否声明了 model.key.v1（会输出规范键）。
func (a *App) daemonModelKeyCap(machineID string) bool {
	return a != nil && a.hub != nil && a.hub.DaemonSupportsModelKey(machineID)
}

// modelOptionIn 把一个 daemon 上报的模型值换成目录项（键、厂商、原生值）。
// 新 daemon 的值本来就是键，只在目录里补厂商；旧 daemon 的值是原生写法，经目录与 LegacyModelRef 换算。
// 键超过 80 字节或形态不合规返回 false（调用方留空，显示未知）。
func (a *App) modelOptionIn(ctx context.Context, machineID, agent, raw string) (wire.ModelOption, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return wire.ModelOption{}, false
	}
	return modelOptionFrom(a.modelCatalogOptions(ctx, machineID, agent), a.daemonModelKeyCap(machineID), agent, raw)
}

// modelOptionFrom 是 modelOptionIn 在已取好的目录上的换算（一帧里有很多项时目录只取一次）。
func modelOptionFrom(options []wire.ModelOption, keyCap bool, agent, raw string) (wire.ModelOption, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return wire.ModelOption{}, false
	}
	if keyCap {
		if o, ok := wire.ModelOptionByKey(options, raw); ok {
			return o, true
		}
		if !wire.ModelValueValid(raw) {
			return wire.ModelOption{}, false
		}
		return wire.ModelOption{Key: raw, Model: raw}, true
	}
	if o, ok := wire.ModelOptionByNative(options, raw); ok {
		return o, true
	}
	ref, ok := legacyRef(modelVendor(agent), raw, options)
	if !ok {
		ref = wire.ModelRef{Model: raw}
	}
	if !ref.Valid() {
		return wire.ModelOption{}, false
	}
	return wire.ModelOption{Key: ref.Key(), Provider: ref.Provider, Model: ref.Model, Native: raw}, true
}

// canonRuntimeOptionsIn 把快照里的模型与会话内可选项换成键（就地改这份副本）。
func (a *App) canonRuntimeOptionsIn(ctx context.Context, machineID, agent string, o *wire.RuntimeOptions) {
	if o == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	options := a.modelCatalogOptions(ctx, machineID, agent)
	keyCap := a.daemonModelKeyCap(machineID)
	// 别名（opus、default 这类不是具体型号的值）原样留给后面的快照校验去丢，不在这里加上厂商前缀冒充具体型号。
	if o.Model != "" && wire.RuntimeModelValueValid(agent, o.Model) {
		if opt, ok := modelOptionFrom(options, keyCap, agent, o.Model); ok {
			o.Model = opt.Key
			if o.Provider == "" {
				o.Provider = opt.Provider
			}
			// 厂商与显示名随键写进快照（取目录里显式给的，不从键里反拆）；之后读视图不必再查目录。
			if o.ModelLabel == "" {
				o.ModelLabel = opt.Label
			}
		} else {
			o.Model, o.Provider = "", ""
		}
	}
	if o.Choices == nil {
		return
	}
	if !keyCap {
		choices := &wire.RuntimeChoices{Models: make([]wire.RuntimeChoice, 0, len(o.Choices.Models)), Efforts: o.Choices.Efforts}
		seen := map[string]bool{}
		for _, c := range o.Choices.Models {
			opt, ok := modelOptionFrom(options, keyCap, agent, c.Value)
			if !ok || seen[opt.Key] {
				continue
			}
			seen[opt.Key] = true
			c.Value = opt.Key
			if c.Provider == "" {
				c.Provider = opt.Provider
			}
			if c.ProviderLabel == "" {
				c.ProviderLabel = builtinProviderLabels[c.Provider]
			}
			choices.Models = append(choices.Models, c)
		}
		o.Choices = choices
	}
	// 原生值只在 daemon 与 relay 之间流动：快照里不留，之后网页与 MCP 看到的视图一律不带它。
	o.Choices = o.Choices.Public()
}

// ── 对网页与 MCP 的目录视图 ───────────────────────────────────────────

// publicModelOptions 去掉 Native，并把取不到名字的厂商写成「其他来源」。
// 只有一个未命名厂商时写「其他来源」；有两个以上时按清单里首次出现的顺序写「其他来源 1 / 其他来源 2」。
func publicModelOptions(options []wire.ModelOption) []wire.ModelOption {
	if len(options) == 0 {
		return nil
	}
	var unnamed []string
	for _, o := range options {
		if o.Provider == "" || o.ProviderLabel != "" || builtinProviderLabels[o.Provider] != "" {
			continue
		}
		if !containsString(unnamed, o.Provider) {
			unnamed = append(unnamed, o.Provider)
		}
	}
	out := make([]wire.ModelOption, 0, len(options))
	for _, o := range options {
		o = o.Public()
		if o.Provider != "" && o.ProviderLabel == "" {
			o.ProviderLabel = builtinProviderLabels[o.Provider]
		}
		if o.Provider != "" && o.ProviderLabel == "" {
			o.ProviderLabel = unknownProviderLabel(indexOfString(unnamed, o.Provider)+1, len(unnamed))
		}
		out = append(out, o)
	}
	return out
}

func containsString(list []string, v string) bool { return indexOfString(list, v) >= 0 }

func indexOfString(list []string, v string) int {
	for i, s := range list {
		if s == v {
			return i
		}
	}
	return -1
}

// canonSessionStartedModels 把 session.started 里的模型与快照换成键（旧 daemon 的原生写法在这里一次性换算）。
func (a *App) canonSessionStartedModels(ctx context.Context, machineID string, ev *wire.SessionStarted) {
	if ev.Model != "" && wire.RuntimeModelValueValid(ev.Agent, ev.Model) {
		if o, ok := a.modelOptionIn(ctx, machineID, ev.Agent, ev.Model); ok {
			ev.Model = o.Key
		} else {
			ev.Model = ""
		}
	}
	if ev.RuntimeOptions != nil {
		options := *ev.RuntimeOptions
		a.canonRuntimeOptionsIn(ctx, machineID, ev.Agent, &options)
		ev.RuntimeOptions = &options
	}
}
