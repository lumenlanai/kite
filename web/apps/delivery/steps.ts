// 每一步在界面上怎么说：到哪一段、主按钮是什么、是不是要用户本人来做。次序和内容都写在 steps.json 里，判断「现在是哪一步」在 facts.ts。
import type { MessageKey } from './i18n'
import rows from './steps.json'
import type { DeliveryAct, StepKey } from './types'

export type Phase = 0 | 1 | 2 | 3
interface StepDef { phase: Phase; act: DeliveryAct; second?: DeliveryAct; /** 要用户本人来做、没有卡住 */ mine?: boolean; stuck?: boolean }

export const PHASES = ['plan', 'develop', 'accept', 'release'] as const
type Row = { key: StepKey; phase: (typeof PHASES)[number]; who: 'user' | 'agent' | 'none'; act: DeliveryAct; second?: DeliveryAct; stuck?: boolean }
/** 判定的先后次序。 */
export const ORDER = (rows as Row[]).map((r) => r.key)
export const STEPS = Object.fromEntries((rows as Row[]).map((r) => [r.key, { phase: PHASES.indexOf(r.phase) as Phase, act: r.act, second: r.second, mine: r.who === 'user' && !r.stuck, stuck: r.stuck }])) as Record<StepKey, StepDef>
export const actLabel = (act: DeliveryAct): MessageKey => `delivery.act.${act}`
