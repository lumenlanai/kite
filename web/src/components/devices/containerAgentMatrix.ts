// 新建容器第一步「选智能体」的矩阵：智能体 × 四个维度，单一来源（卡片、文案测试、视觉门都读这里）。
// ✓ / — 由能力位 containerAgents 推出（分派表的 channels、hostedRun），组件不另判、也不写死哪一家支持什么。
// 能力位里没声明会话智能体（sessionAgent）的不画卡。
import { t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import type { ChoiceOption, ChoiceRow } from '../common/choiceCards'
import type { ContainerAgentCapability } from '../../wire/events'
import { agentDisplayOf } from '../../util/agentDisplay'

export type ContainerAgentDim = 'platform' | 'byok' | 'hostedRun' | 'persist'

export const CONTAINER_AGENT_DIMENSIONS: readonly { key: ContainerAgentDim; labelKey: MessageKey }[] = [
  { key: 'platform', labelKey: 'ctr.agent.cap.platform' },
  { key: 'byok', labelKey: 'ctr.agent.cap.byok' },
  { key: 'hostedRun', labelKey: 'ctr.agent.cap.hostedRun' },
  { key: 'persist', labelKey: 'ctr.agent.cap.persist' },
]

/** 「没有」时附的灰色短说明。 */
const NO_NOTE: Partial<Record<ContainerAgentDim, MessageKey>> = { platform: 'ctr.agent.cap.platform.no' }

export interface ContainerAgentState {
  agents: readonly ContainerAgentCapability[]
  /** 时长单价（来自能力位 containerPrice）；缺省不显示费用行。 */
  price?: { points: number; minutes: number } | null
}

/** 能力位里这一家某个维度是不是「有」。persist 对所有家都成立（文件和对话记录由云鸢存着）。 */
export function containerAgentHas(cap: ContainerAgentCapability, dim: ContainerAgentDim): boolean {
  if (dim === 'platform') return cap.channels.includes('platform')
  if (dim === 'byok') return cap.channels.includes('byok')
  if (dim === 'hostedRun') return cap.hostedRun
  return true
}

/** 卡上的名字：取后台登记的显示名（按这一类容器开会话用的智能体找）；没有登记就用能力位自己的编号。 */
export function containerAgentName(cap: ContainerAgentCapability): string {
  return (cap.sessionAgent && agentDisplayOf(cap.sessionAgent)) || cap.agent
}

/** 能画卡的智能体（顺序跟能力位）：能力位里声明了会话智能体的才有卡。 */
export function containerAgentList(agents: readonly ContainerAgentCapability[]): ContainerAgentCapability[] {
  return agents.filter((a) => !!a.sessionAgent)
}

export function containerAgentOptions(state: ContainerAgentState): ChoiceOption[] {
  const price = state.price
  const params: TParams = price ? { points: price.points, minutes: price.minutes } : {}
  return containerAgentList(state.agents).map((cap) => {
    const name = containerAgentName(cap)
    const rows: ChoiceRow[] = CONTAINER_AGENT_DIMENSIONS.map((d) => {
      const has = containerAgentHas(cap, d.key)
      // 「有」时的短说明：这一类容器会把你在智能体里自己添加的账号随文件一起保存，由后台能力位声明。
      const note = has ? (d.key === 'persist' && cap.persistsAgentAccounts ? t('ctr.agent.persistsAccounts', { agent: name }) : undefined) : NO_NOTE[d.key] ? t(NO_NOTE[d.key]!) : undefined
      return { key: d.key, mark: has ? 'yes' : 'no', label: t(d.labelKey), note }
    })
    return {
      id: cap.agent,
      name,
      fee: price ? t('dev.card.fee.container', params) : undefined,
      // 能一键使用的家才有「模型另按用量扣点」这一行。
      feeSub: price && containerAgentHas(cap, 'platform') ? t('dev.card.fee.containerModel') : undefined,
      rows,
      cta: t('ctr.agent.cta', { agent: name }),
    }
  })
}

/** 矩阵与卡片文案引用的全部键（文案测试逐个核对中英都在）。 */
export function containerAgentMatrixKeys(): MessageKey[] {
  return [
    ...CONTAINER_AGENT_DIMENSIONS.map((d) => d.labelKey),
    ...Object.values(NO_NOTE),
    'ctr.agent.persistsAccounts',
    'ctr.agent.cta',
    'ctr.agent.note',
    'dev.card.fee.container',
    'dev.card.fee.containerModel',
  ]
}
