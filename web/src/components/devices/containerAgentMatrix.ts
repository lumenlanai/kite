// 新建容器第一步「选智能体」的矩阵：智能体 × 四个维度，单一来源（卡片、文案测试、视觉门都读这里）。
// ✓ / — 由能力位 containerAgents 推出（分派表的 channels、hostedRun），组件不另判、也不写死哪一家支持什么。
// 能力位里有、但这里没有名字的智能体不画卡（界面只列表里有的行）。
import { t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import type { ChoiceOption, ChoiceRow } from '../common/choiceCards'
import type { ContainerAgentCapability } from '../../wire/events'

export type ContainerAgentDim = 'platform' | 'byok' | 'hostedRun' | 'persist'

export const CONTAINER_AGENT_DIMENSIONS: readonly { key: ContainerAgentDim; labelKey: MessageKey }[] = [
  { key: 'platform', labelKey: 'ctr.agent.cap.platform' },
  { key: 'byok', labelKey: 'ctr.agent.cap.byok' },
  { key: 'hostedRun', labelKey: 'ctr.agent.cap.hostedRun' },
  { key: 'persist', labelKey: 'ctr.agent.cap.persist' },
]

/** 能力位里的智能体编号 → 卡名文案键。 */
const AGENT_NAME: Record<string, MessageKey> = {
  'deepseek-harness': 'ctr.agent.dsh.name',
  opencode: 'ctr.agent.opencode.name',
}

/** 「没有」时附的灰色短说明。 */
const NO_NOTE: Partial<Record<ContainerAgentDim, MessageKey>> = { platform: 'ctr.agent.cap.platform.no' }

/** 「有」时附的短说明（某一家某个维度上多一句，其余家没有）。 */
const HAS_NOTE: Record<string, Partial<Record<ContainerAgentDim, MessageKey>>> = {
  opencode: { persist: 'ctr.agent.opencode.persistNote' },
}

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

export function containerAgentNameKey(agent: string): MessageKey | undefined {
  return AGENT_NAME[agent]
}

/** 能画卡的智能体（顺序跟能力位）。 */
export function containerAgentList(agents: readonly ContainerAgentCapability[]): ContainerAgentCapability[] {
  return agents.filter((a) => a.agent in AGENT_NAME)
}

export function containerAgentOptions(state: ContainerAgentState): ChoiceOption[] {
  const price = state.price
  const params: TParams = price ? { points: price.points, minutes: price.minutes } : {}
  return containerAgentList(state.agents).map((cap) => {
    const name = t(AGENT_NAME[cap.agent])
    const rows: ChoiceRow[] = CONTAINER_AGENT_DIMENSIONS.map((d) => {
      const has = containerAgentHas(cap, d.key)
      const noteKey = has ? HAS_NOTE[cap.agent]?.[d.key] : NO_NOTE[d.key]
      return { key: d.key, mark: has ? 'yes' : 'no', label: t(d.labelKey), note: noteKey ? t(noteKey) : undefined }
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
    ...Object.values(AGENT_NAME),
    ...Object.values(NO_NOTE),
    ...Object.values(HAS_NOTE).flatMap((m) => Object.values(m)),
    'ctr.agent.cta',
    'ctr.agent.note',
    'dev.card.fee.container',
    'dev.card.fee.containerModel',
  ]
}
