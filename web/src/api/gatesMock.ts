// 验收方案卡的演示服务（仅 dev + mock；?mockGates= 的取值见 config.ts）。
// 形态对齐真实回包：验收方案卡是 kind=acceptance_plan + acceptancePlan。
import { config } from './config'
import { DecisionApiError } from './decisions'
import { locale } from '../i18n'
import type { AcceptancePlanItem, DecisionView } from '../wire/events'
import type { AcceptancePlanAnswer, MediaQuoteAnswer } from './decisions'
import { mockFilledDecisions } from './agentKeyMock'

const flags = () => new Set(config.mockGates.split(',').map((x) => x.trim()).filter(Boolean))
const all = () => flags().has('all')
const on = (name: string) => all() || flags().has(name)
const agoIso = (min: number) => new Date(Date.now() - min * 60_000).toISOString()
const wait = <T>(v: T, ms = 120) => new Promise<T>((r) => setTimeout(() => r(v), ms))

/** 验收应用连不上：收件箱里带上这一条，验收方案卡先不出。 */
export const mockUnavailableSources = (): string[] => (flags().has('flickerDown') ? ['flicker'] : [])

// i18n-allow-block: 只在 mock 分支使用的示例卡，生产构建会摇掉；方案条目与行动名本来就是用户写的原文
function planItems(n: number): AcceptancePlanItem[] {
  const en = locale.value === 'en'
  const base: [string, string, AcceptancePlanItem['ownership'], AcceptancePlanItem['verifyStage'], boolean][] = [
    ['设置页守则列表在窄屏下不溢出', 'The rules list in settings fits on narrow screens', 'agent', 'pre_release', true],
    ['结束弹框里的缺项都有中英文案、不露码', 'Every item in the end dialog has copy in both languages and shows no codes', 'agent', 'pre_release', true],
    ['等你决定里的卡片按顺序翻页', 'Cards in Waiting for you page through in order', 'cli', 'pre_release', false],
    ['验收方案卡在窄屏下按钮等宽、不溢出', 'Plan card buttons stay equal width on narrow screens', 'human', 'post_release', false],
    ['生产里新建一条守则后，下一次派活会带上它', 'After a new rule is added in production, the next dispatch includes it', 'human', 'post_release', false],
  ]
  return Array.from({ length: n }, (_, i) => {
    const [zh, e, ownership, verifyStage, redline] = base[i % base.length]
    return { id: `it_${i + 1}`, statement: `C${i + 1} ${en ? e : zh}`, ownership, verifyStage, redline }
  })
}

let planRevision = 0
const planStatus: Record<string, DecisionView['status']> = {}
const planAnswer: Record<string, string> = {}

function planCard(id: string, items: number, extra: Partial<DecisionView['acceptancePlan']> = {}): DecisionView {
  const en = locale.value === 'en'
  return {
    id: `apc_${id}`, kind: 'acceptance_plan', status: planStatus[`apc_${id}`] ?? 'pending', question: '', asker: { kind: 'agent', name: '' },
    createdAt: agoIso(6), expiresAt: new Date(Date.now() + 70 * 3_600_000).toISOString(),
    ...(planStatus[`apc_${id}`] === 'answered' ? { answer: planAnswer[`apc_${id}`], answeredAt: agoIso(0), answeredBy: 'user' as const } : {}),
    acceptancePlan: {
      confirmationId: id, project: 'kite', projectName: en ? 'Kite' : '云鸢 Kite', version: 'v0.27.2', digest: `dg_${id}_${planRevision}`, cardVersion: 3 + planRevision,
      round: 1, items: planItems(Math.min(items, 50)), ...(items > 12 ? { itemsTruncated: true } : {}), webUrl: 'https://flickerapp.example/plan', ...extra,
    },
  }
}

// i18n-allow-block-end

export function mockPlanCards(): DecisionView[] {
  if (flags().has('flickerDown')) return []
  const out: DecisionView[] = []
  if (on('plan')) out.push(planCard('mock_a', 5))
  if (flags().has('planLong')) out.push(planCard('mock_long', 50))
  return out
}

export const mockGatesApi = {
  async answerPlan(id: string, a: AcceptancePlanAnswer): Promise<DecisionView> {
    if (flags().has('planDown')) throw new DecisionApiError('acceptance_plan_unavailable', 503)
    if (flags().has('planChanged') && planRevision === 0) {
      planRevision = 1
      throw new DecisionApiError('acceptance_plan_changed', 409, '', planCard(id.replace(/^apc_/, ''), 5))
    }
    planStatus[id] = 'answered'
    planAnswer[id] = a.action
    return wait(planCard(id.replace(/^apc_/, ''), id.includes('long') ? 50 : 5))
  },
  // 点答复：按卡号后缀演示各种结局；slow 提交很慢（视觉门截「正在提交」）。
  async answerMediaQuote(id: string, a: MediaQuoteAnswer): Promise<'approved' | 'rejected'> {
    const key = id.replace(/^pmq_mq_/, '')
    if (key === 'slow') await wait(0, 120_000)
    if (key === 'changed') throw new DecisionApiError('media_quote_changed', 409)
    if (key === 'unavailable') throw new DecisionApiError('media_quote_unavailable', 503)
    if (key === 'started' && a.action === 'reject') throw new DecisionApiError('media_quote_started', 409)
    if (key === 'insufficient' && a.action === 'approve') throw new DecisionApiError('media_quote_insufficient', 402, '', null, 12)
    return wait(a.action === 'approve' ? 'approved' : 'rejected')
  },
}

// ?mockGates=keyFill（不随 all 出现）：一张智能体请你填写 DeepSeek 密钥的卡；在卡里保存成功后翻成「已完成」（填写走 agentKeyMock）。
// i18n-allow-block: 只在 mock 分支使用的示例卡，生产构建会摇掉
export function mockAgentKeyCards(): DecisionView[] {
  if (!flags().has('keyFill')) return []
  const id = 'akd_mock_fill'
  const done = mockFilledDecisions.has(id)
  const createdAt = agoIso(4)
  const expiresAt = new Date(Date.now() + 20 * 60_000).toISOString()
  return [{
    id, kind: 'agent_key.fill', status: done ? 'answered' : 'pending', question: '', asker: { kind: 'session', name: locale.value === 'en' ? 'Claude Code · Host' : 'Claude Code · 主持' },
    createdAt, expiresAt,
    agentKey: { id, kind: 'agent_key.fill', status: done ? 'completed' : 'pending', agent: 'deepseek', intent: 'setup', target: { bindingId: null, authSeq: 0 }, createdAt, expiresAt },
  }]
}
// i18n-allow-block-end
