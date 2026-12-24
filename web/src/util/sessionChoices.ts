// ACP 会话中途换模型 / 深度的可选值：只认这个会话自己最近一次回显的 choices（relay 在快照里带来），
// 不掺这台电脑的机器级清单。分组、厂商、显示名、规划模型都由 choices 自带（util/modelPick.ts 的 rowOfChoices / choicesCatalog 直接取用）。
import type { RuntimeChoices } from '../wire/events'

/** 取值 → 对端给的名字（没给名字的不收，界面退回通用写法）。 */
export function choiceLabels(choices: RuntimeChoices | undefined): Record<string, string> {
  return Object.fromEntries((choices?.models ?? []).filter((m) => m.label).map((m) => [m.value, m.label!]))
}
