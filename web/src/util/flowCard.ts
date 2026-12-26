import type { DecisionView } from '../wire/events'
import type { FlowCard, FlowRun } from '../wire/flows'

/** 发布与验收环境的卡：内容是 context 里的 JSON，按 action 分三种；认不出的回 null，照新种类画提示卡。 */
export function flowCardOf(d: Partial<DecisionView>): FlowCard | null {
  if (d.kind !== 'flow_run' || !d.context) return null
  let card: Partial<FlowCard> | null
  try {
    card = JSON.parse(d.context) as Partial<FlowCard> | null
  } catch {
    return null
  }
  if (!card?.runId || !card.planDigest) return null
  if (card.action === 'run') return card.cap && card.steps ? (card as FlowCard) : null
  return card.action === 'confirm' || card.action === 'request_undo' ? (card as FlowCard) : null
}

/** 这次运行此刻在等本人的那张卡：开始或继续的确认在前，再是单步的确认，最后是退回。 */
export function flowCardIdOf(cards: DecisionView[], run: Pick<FlowRun, 'runId' | 'steps'>): string | undefined {
  const waiting = cards.filter((d) => d.status === 'pending')
  const actionOf = (d: DecisionView) => { const c = flowCardOf(d); return c?.runId === run.runId ? c.action : undefined }
  const calls = run.steps.map((s) => s.callId).filter(Boolean)
  return (waiting.find((d) => ['run', 'confirm'].includes(actionOf(d) ?? '')) ?? waiting.find((d) => calls.includes(d.opsCall?.callId)) ?? waiting.find((d) => actionOf(d)))?.id
}
