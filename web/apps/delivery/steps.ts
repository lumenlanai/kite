// 每一步在界面上怎么说：到哪一段、谁来做、主按钮是什么。只管呈现，判断「现在是哪一步」不在这里。
import type { MessageKey } from './i18n'
import type { DeliveryAct, DeliveryVersion, StepKey } from './types'

export type Who = 'you' | 'agent' | 'done' | 'failed'
export type Mark = 'done' | 'now' | 'warn' | 'bad' | 'todo'
interface StepDef { phase: 0 | 1 | 2 | 3; mark: Mark; who: Who; act: DeliveryAct; second?: DeliveryAct }

const STEP: Record<StepKey, StepDef> = {
  setup: { phase: 0, mark: 'now', who: 'you', act: 'mapProjects' },
  plan: { phase: 0, mark: 'now', who: 'you', act: 'writeMilestone' },
  startDev: { phase: 1, mark: 'now', who: 'you', act: 'startDev' },
  developing: { phase: 1, mark: 'now', who: 'agent', act: 'openSession' },
  candidate: { phase: 1, mark: 'now', who: 'you', act: 'enterCandidate' },
  draft: { phase: 2, mark: 'now', who: 'you', act: 'startAcceptance' },
  confirm: { phase: 2, mark: 'now', who: 'you', act: 'openPlan' },
  rejected: { phase: 2, mark: 'warn', who: 'agent', act: 'openSession' },
  environment: { phase: 2, mark: 'now', who: 'you', act: 'enterEnvironment' },
  verify: { phase: 2, mark: 'now', who: 'agent', act: 'openSession' },
  review: { phase: 2, mark: 'now', who: 'you', act: 'openReview' },
  supplement: { phase: 2, mark: 'warn', who: 'you', act: 'supplement' },
  mismatch: { phase: 2, mark: 'warn', who: 'you', act: 'reaccept' },
  blocked: { phase: 2, mark: 'bad', who: 'you', act: 'recordFixes' },
  fix: { phase: 1, mark: 'now', who: 'you', act: 'startFix' },
  passed: { phase: 3, mark: 'now', who: 'you', act: 'release' },
  releasable: { phase: 3, mark: 'now', who: 'you', act: 'release', second: 'fixFirst' },
  reflow: { phase: 3, mark: 'warn', who: 'you', act: 'createFix' },
  done: { phase: 3, mark: 'done', who: 'done', act: 'viewRelease' },
  unreachable: { phase: 0, mark: 'todo', who: 'failed', act: 'retry' },
}

export const stepOf = (v: DeliveryVersion): StepDef => STEP[v.step]
export const PHASES = ['plan', 'develop', 'accept', 'release'] as const

/** 四段各自的样子。读不到来源时四段都不下结论；没有验收记录时验收那一段不打勾。 */
export function marksOf(v: DeliveryVersion): Mark[] {
  const s = STEP[v.step]
  if (v.step === 'unreachable') return ['todo', 'todo', 'todo', 'todo']
  return PHASES.map((p, i) => (p === 'accept' && v.noRecord ? 'todo' : i < s.phase ? 'done' : i === s.phase ? s.mark : 'todo'))
}
export const actLabel = (act: DeliveryAct): MessageKey => `delivery.act.${act}`
export const titleKey = (step: StepKey): MessageKey => `delivery.step.${step}`
