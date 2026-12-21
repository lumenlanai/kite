package relay

import (
	"context"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// 模型的「显示名」：给人看的文字（提示、预览、决策卡、摘要、续接包）一律用它，不露各家的原值写法；
// 原值只用于回填给工具，由调用方另外保留。

// modelShownName 是一个模型取值给人看的名字：先用清单里报出的显示名，再用 wire 的命名规则；
// 都没有时，普通取值本身就是名字；数组这类内部写法不外露，统一写「不在可选清单里的模型」。
// 这里不拆模型串：换算数组写法的是 wire.LegacyPairToSlash。
func modelShownName(agent, model string, labels map[string]string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	if name := wire.ModelLabelOf(agent, model, labels); name != "" {
		return name
	}
	if wire.LegacyPairToSlash(model) != model {
		return agenttext.T(agenttext.ZH, "model.not_listed", nil)
	}
	return model
}

// modelLabelsOn 是这台电脑上这一家智能体清单里的「取值 → 显示名」。取不到清单时为空。
func (a *App) modelLabelsOn(ctx context.Context, machineID, agent string) map[string]string {
	if a == nil || a.registry == nil || machineID == "" || strings.TrimSpace(agent) == "" {
		return nil
	}
	if isDSHVendor(agent) {
		return a.modelCatalogOf(ctx, machineID, AgentInfo{Name: agent, Installed: true}).modelLabels
	}
	machine, ok := a.registry.Get(machineID)
	if !ok {
		return nil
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
		if info.Installed && (info.Name == agent || wire.VendorOf(vendor) == wanted) {
			return a.modelCatalogOf(ctx, machineID, info).modelLabels
		}
	}
	return nil
}

// modelShown 是一个模型在给人看的文字里的名字：先查指定那台电脑的清单，
// 没有（或没指定）再查该账号所有电脑清单的并集，最后用通用命名规则。
func (a *App) modelShown(ctx context.Context, owner, machineID, agent, model string) string {
	if strings.TrimSpace(model) == "" {
		return ""
	}
	machines := []string{}
	if machineID != "" {
		machines = append(machines, machineID)
	}
	if owner != "" {
		machines = append(machines, a.ownedMachineIDs(owner, "")...)
	}
	for _, id := range machines {
		if name := wire.ModelLabelOf(agent, model, a.modelLabelsOn(ctx, id, agent)); name != "" {
			return name
		}
	}
	return modelShownName(agent, model, nil)
}

// thisMachineRef 是给人看的机器称呼：有名字写「名字」，取不到就写「这台电脑」，不写机器编号。
func (a *App) thisMachineRef(machineID string) string {
	if name := a.machineNameOnly(machineID); name != "" {
		return "「" + name + "」"
	}
	return agenttext.T(agenttext.ZH, "machine.this_computer", nil)
}

// fillTargetModelLabels 给候选目标贴上默认与可换模型的显示名，领队提示词在原值后面附上它。
func (a *App) fillTargetModelLabels(ctx context.Context, targets []ActionResourceTargetSnapshot) {
	for i := range targets {
		t := &targets[i]
		models := append(append([]string(nil), t.AvailableModels...), t.Model)
		t.ModelLabels = labelsForModelCatalog(t.Agent, models, "", a.modelLabelsOn(ctx, t.MachineID, t.Agent))
	}
}
