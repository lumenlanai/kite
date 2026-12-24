package relay

import (
	"context"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// 模型的「显示名」：给人看的文字（提示、预览、决策卡、摘要、续接包、领队提示词）一律用它，不露各家的原值写法；
// 键只用于回填给工具，由调用方另外保留。显示名只在 relay 算（同一份目录、同一套规则）。

// modelNotListedText 是目录与快照里都找不到这个模型时的说法。
func modelNotListedText() string { return agenttext.T(agenttext.ZH, "model.not_listed", nil) }

// unknownProviderLabel 是取不到名字的供应方的说法：只有一个写「其他来源」，两个以上按清单首次出现的顺序编号。
func unknownProviderLabel(n, total int) string {
	if total <= 1 {
		return agenttext.T(agenttext.ZH, "model.provider.unknown", nil)
	}
	return agenttext.T(agenttext.ZH, "model.provider.unknown_n", agenttext.P{"n": strconv.Itoa(n)})
}

// catalogModelDisplay 在目录里按键（找不到再按原生值）查显示名；found=false 表示目录里没有。
func (a *App) catalogModelDisplay(ctx context.Context, owner, machineID, agent, key string) (label, providerLabel string, found bool) {
	find := func(options []wire.ModelOption) (wire.ModelOption, bool) {
		if o, ok := wire.ModelOptionByKey(options, key); ok {
			return o, true
		}
		return wire.ModelOptionByNative(options, key)
	}
	options := a.ownerModelCatalogOptions(ctx, owner, machineID, agent)
	o, ok := find(options)
	if !ok && machineID != "" && owner != "" {
		// 指定的电脑上没有，再看该账号其它电脑的并集。
		options = a.ownerModelCatalogOptions(ctx, owner, "", agent)
		o, ok = find(options)
	}
	if !ok {
		return "", "", false
	}
	label = o.Label
	if label == "" {
		label = wire.ModelLabelOf(agent, o.Model, nil)
	}
	if label == "" {
		label = o.Model
	}
	for _, shown := range publicModelOptions(options) {
		if shown.Key == o.Key {
			providerLabel = shown.ProviderLabel
			break
		}
	}
	return label, providerLabel, true
}

// modelDisplay 是一个模型键给人看的名字与厂商名：先在目录里按键精确查（有 machineID 查这台电脑，没有查该账号所有电脑的并集），
// 查不到写「不在可选清单里的模型」。随键存下的显示名快照用 modelDisplayWithSnapshot。
func (a *App) modelDisplay(ctx context.Context, owner, machineID, agent, key string) (label, providerLabel string) {
	return a.modelDisplayWithSnapshot(ctx, owner, machineID, agent, key, "")
}

// modelDisplayWithSnapshot 比 modelDisplay 多一级：目录里没有时，用存储里随键写下的 modelLabel 快照。
func (a *App) modelDisplayWithSnapshot(ctx context.Context, owner, machineID, agent, key, snapshotLabel string) (label, providerLabel string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", ""
	}
	if label, providerLabel, found := a.catalogModelDisplay(ctx, owner, machineID, agent, key); found {
		return label, providerLabel
	}
	if snapshotLabel = strings.TrimSpace(snapshotLabel); snapshotLabel != "" {
		return snapshotLabel, ""
	}
	return modelNotListedText(), ""
}

// thisMachineRef 是给人看的机器称呼：有名字写「名字」，取不到就写「这台电脑」，不写机器编号。
func (a *App) thisMachineRef(machineID string) string {
	if name := a.machineNameOnly(machineID); name != "" {
		return "「" + name + "」"
	}
	return agenttext.T(agenttext.ZH, "machine.this_computer", nil)
}
