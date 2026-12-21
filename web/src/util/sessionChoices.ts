// ACP 会话中途换模型 / 深度的可选值：只认这个会话自己最近一次回显的 choices（relay 在快照里带来），
// 不掺这台电脑的机器级清单。这里把它投成换模型小卡认的 ModelOption 形状；深度只知道当前模型的档位，别的模型的档位换过去才知道。
import type { ModelOption } from '../api/workflows'
import type { RuntimeChoices } from '../wire/events'

export function choicesToModelOption(machineId: string, agent: string, choices: RuntimeChoices, currentModel: string): ModelOption {
  const models = [...new Set((choices.models ?? []).map((m) => m.value))]
  // 对端给了厂商（DeepSeek）就按出现顺序分组，界面画两层；没给就平铺。
  const byGroup = new Map<string, string[]>()
  for (const m of choices.models ?? []) if (m.provider && !byGroup.get(m.provider)?.includes(m.value)) byGroup.set(m.provider, [...(byGroup.get(m.provider) ?? []), m.value])
  return {
    ...(byGroup.size ? { modelGroups: [...byGroup].map(([provider, ids]) => ({ provider, models: ids })) } : {}),
    machineId,
    agent,
    online: true,
    upgradeRequired: false,
    supported: true,
    readState: 'ok',
    models,
    ...(currentModel && models.includes(currentModel) ? { modelEfforts: { [currentModel]: (choices.efforts ?? []).map((e) => e.value) } } : {}),
  }
}

/** 取值 → 对端给的名字（没给名字的不收，界面退回通用写法）。 */
export function choiceLabels(choices: RuntimeChoices | undefined): Record<string, string> {
  return Object.fromEntries((choices?.models ?? []).filter((m) => m.label).map((m) => [m.value, m.label!]))
}
