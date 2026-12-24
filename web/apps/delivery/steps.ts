// 每一步在界面上怎么说：到哪一段、主按钮是什么、是不是要用户本人来做。只管呈现，判断「现在是哪一步」不在这里。
import type { MessageKey } from './i18n'
import type { DeliveryAct, StepKey } from './types'

export type Phase = 0 | 1 | 2 | 3
interface StepDef { phase: Phase; act: DeliveryAct; second?: DeliveryAct; /** 只有用户本人能做 */ mine?: boolean; stuck?: boolean }

export const STEPS: Record<StepKey, StepDef> = {
  setup: { phase: 0, act: 'mapProjects', mine: true },
  plan: { phase: 0, act: 'writeMilestone' },
  develop: { phase: 1, act: 'startDev' },
  candidate: { phase: 1, act: 'enterCandidate' },
  fix: { phase: 1, act: 'startFix' },
  draft: { phase: 2, act: 'startAcceptance' },
  sameSession: { phase: 2, act: 'separate' },
  confirm: { phase: 2, act: 'openPlan', mine: true },
  rejected: { phase: 2, act: 'openSession' },
  environment: { phase: 2, act: 'enterEnvironment' },
  verify: { phase: 2, act: 'openSession' },
  review: { phase: 2, act: 'openReview', mine: true },
  supplement: { phase: 2, act: 'supplement', stuck: true },
  mismatch: { phase: 2, act: 'reaccept', stuck: true },
  blocked: { phase: 2, act: 'recordFixes', stuck: true },
  passed: { phase: 3, act: 'release', mine: true },
  releasable: { phase: 3, act: 'release', second: 'fixFirst', mine: true },
  reflow: { phase: 3, act: 'createFix', mine: true },
  done: { phase: 3, act: 'viewRelease' },
}
export const PHASES = ['plan', 'develop', 'accept', 'release'] as const
export const actLabel = (act: DeliveryAct): MessageKey => `delivery.act.${act}`
