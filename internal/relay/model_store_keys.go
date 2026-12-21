package relay

import (
	"context"
	"strings"

	"github.com/lumenlanai/kite/internal/usageagg"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// 存储里的模型取值：0.51 起写入规范键；读出时旧值（各家原生写法、数组写法）经 storedModelKey 换成键。
// 换不了、或换出来超过键的字节上限，一律按「不在清单里」处理，不截断；换算的唯一入口是 wire.LegacyModelRef
// （由 storedModelKey 调用），这里与各存储读出处都不拆 `[` `@` `/`。

// readStoredModel 把库里读出的模型取值换成规范键。取值为空时原样返回（ok=true，表示「智能体默认」）；
// 换不了时返回原值与 false，调用方按「不在清单里」往下走（它在目录里查不到，自然不可选）。
func (a *App) readStoredModel(ctx context.Context, owner, machineID, agent, stored string) (string, bool) {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		return "", true
	}
	key, ok := a.storedModelKey(ctx, owner, machineID, agent, stored)
	if !ok || key == "" || len(key) > wire.ModelKeyMaxLen {
		return stored, false
	}
	return key, true
}

// storedBucketKey 同 readStoredModel，对象是用量桶（键@分档）：先切分档，换完再拼回。
func (a *App) storedBucketKey(ctx context.Context, owner, machineID, agent, bucket string) (string, bool) {
	bucket = strings.TrimSpace(bucket)
	if bucket == "" {
		return "", true
	}
	out, ok := a.storedUsageBucketKey(ctx, owner, machineID, agent, bucket)
	if !ok || out == "" || len(out) > wire.ModelKeyMaxLen {
		return bucket, false
	}
	return out, true
}

// legacyModelKey 是没有目录可查（没有 App 上下文）时的旧值换算：claude / codex / DSH 数组按家规则换成键，
// 其它家没有目录就换不了。唯一的旧写法换算入口仍是 wire.LegacyModelRef，这里不拆任何串。
func legacyModelKey(agent, stored string) (key, provider string, ok bool) {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		return "", "", false
	}
	ref, ok := wire.LegacyModelRef(wire.VendorOf(agent), stored, nil)
	if !ok || !ref.Valid() {
		return stored, "", false
	}
	return ref.Key(), ref.Provider, true
}

// scrubCarrierModel 把一个承载里的旧写法就地换成键（给没有 App 上下文的序列化用）；显示名快照缺失时，
// 用换算前的原值按通用命名规则补一份。换不了的原样不动。
func scrubCarrierModel(c *LaneCarrier) {
	if c == nil || c.Model == "" {
		return
	}
	if c.ModelLabel == "" {
		c.ModelLabel = wire.ModelLabelOf(c.Agent, c.Model, nil)
	}
	if key, provider, ok := legacyModelKey(c.Agent, c.Model); ok {
		c.Model = key
		if c.Provider == "" {
			c.Provider = provider
		}
	}
}

// modelFields 是回执里一个模型的统一写法：model 是键（可回填），其余三项给人看。
type modelFields struct {
	Model         string `json:"model,omitempty"`
	ModelLabel    string `json:"modelLabel,omitempty"`
	Provider      string `json:"provider,omitempty"`
	ProviderLabel string `json:"providerLabel,omitempty"`
}

// modelFieldsOf 由存储里的取值与随键存下的快照（可空）算出回执字段。目录里按键精确查，查不到用快照，
// 都没有写「不在可选清单里的模型」。换不了的旧值只在它本身是合规取值时才当作 model 回给智能体（数组等写法不外露）。
func (a *App) modelFieldsOf(ctx context.Context, owner, machineID, agent, stored, snapshotLabel, snapshotProvider string) modelFields {
	key, ok := a.readStoredModel(ctx, owner, machineID, agent, stored)
	if key == "" {
		return modelFields{}
	}
	if !ok {
		out := modelFields{ModelLabel: agenttext.T(agenttext.ZH, "model.not_listed", nil)}
		if wire.ModelValueValid(key) { // 数组这类写法过不了这道校验，不外露
			out.Model = key
		}
		return out
	}
	label, providerLabel := a.modelDisplayWithSnapshot(ctx, owner, machineID, agent, key, snapshotLabel)
	provider := a.modelProvider(ctx, owner, machineID, agent, key)
	if provider == "" {
		provider = snapshotProvider
	}
	return modelFields{Model: key, ModelLabel: label, Provider: provider, ProviderLabel: providerLabel}
}

// modelSnapshot 取一个键在目录里的 provider 与显示名，写进存储里随键存下的快照。目录里查不到时 found=false。
func (a *App) modelSnapshot(ctx context.Context, owner, machineID, agent, key string) (provider, label string, found bool) {
	option, ok := wire.ModelOptionByKey(a.ownerModelCatalogOptions(ctx, owner, machineID, agent), key)
	if !ok {
		return "", "", false
	}
	label, _ = a.modelDisplay(ctx, owner, machineID, agent, key)
	return option.Provider, label, true
}

// stampCarrier 把一个承载里的模型落成规范键，并随键存下 provider / modelLabel 快照。
// 目录里一时查不到这个键时，沿用承载上原有的快照（同一个键）；没有就留空，显示时写「不在可选清单里的模型」。
func (a *App) stampCarrier(ctx context.Context, owner string, c *LaneCarrier) {
	if c == nil || c.Agent == "" || c.Model == "" {
		return
	}
	if key, ok := a.readStoredModel(ctx, owner, c.MachineID, c.Agent, c.Model); ok {
		if key != c.Model {
			c.Provider, c.ModelLabel = "", ""
		}
		c.Model = key
	}
	if provider, label, found := a.modelSnapshot(ctx, owner, c.MachineID, c.Agent, c.Model); found {
		c.Provider, c.ModelLabel = provider, label
	}
}

// withModelFields 给一份生效配置补上模型的显示名与厂商，并把存储里的旧写法换成键。
func (a *App) withModelFields(ctx context.Context, owner, machineID string, v taskEffectiveView) taskEffectiveView {
	if v.Model == "" {
		return v
	}
	f := a.modelFieldsOf(ctx, owner, machineID, v.Agent, v.Model, "", "")
	v.Model, v.ModelLabel, v.Provider, v.ProviderLabel = f.Model, f.ModelLabel, f.Provider, f.ProviderLabel
	return v
}

// shownModel 是一个存储取值给人看的名字（提示、预览、决策卡、摘要、续接包用它，不露任何内部写法）。
func (a *App) shownModel(ctx context.Context, owner, machineID, agent, stored string) string {
	return a.shownModelWithSnapshot(ctx, owner, machineID, agent, stored, "")
}

func (a *App) shownModelWithSnapshot(ctx context.Context, owner, machineID, agent, stored, snapshotLabel string) string {
	key, ok := a.readStoredModel(ctx, owner, machineID, agent, stored)
	if key == "" {
		return ""
	}
	if !ok {
		return agenttext.T(agenttext.ZH, "model.not_listed", nil)
	}
	label, _ := a.modelDisplayWithSnapshot(ctx, owner, machineID, agent, key, snapshotLabel)
	return label
}

// labelTargetModels 给候选目标贴上默认与可换模型的显示名（键 → 显示名），领队提示词在键后面括号里附上它。
// 默认模型若是 0.51 之前存下的原值，先换成键，让领队读到、回填的都是键。
func (a *App) labelTargetModels(ctx context.Context, owner string, targets []ActionResourceTargetSnapshot) {
	for i := range targets {
		t := &targets[i]
		if key, ok := a.readStoredModel(ctx, owner, t.MachineID, t.Agent, t.Model); ok {
			t.Model = key
		}
		labels := map[string]string{}
		for _, model := range append(append([]string(nil), t.AvailableModels...), t.Model) {
			model = strings.TrimSpace(model)
			if model == "" || labels[model] != "" {
				continue
			}
			if name := a.shownModel(ctx, owner, t.MachineID, t.Agent, model); name != "" {
				labels[model] = name
			}
		}
		if len(labels) > 0 {
			t.ModelLabels = labels
		}
	}
}

// priceTierLabel 是一个用量桶的计价档位给人看的名字：低谷时段 / 长上下文；标准档留空。
func priceTierLabel(loc agenttext.Locale, tier string) string {
	switch tier {
	case usageagg.TierOffPeak:
		return agenttext.T(loc, "usage.tier.offpeak", nil)
	case usageagg.TierLong:
		return agenttext.T(loc, "usage.tier.long", nil)
	}
	return ""
}

// usageBucketFields 拆一个用量桶：model 是键（不带分档后缀），priceTierLabel 说明按哪种时段或上下文计价。
func (a *App) usageBucketFields(ctx context.Context, loc agenttext.Locale, owner, machineID, agent, bucket string) (fields modelFields, tierLabel string) {
	key, tier := usageagg.BucketParts(bucket)
	return a.modelFieldsOf(ctx, owner, machineID, agent, key, "", ""), priceTierLabel(loc, tier)
}
