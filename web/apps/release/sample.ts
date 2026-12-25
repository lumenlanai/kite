// 示例数据源：每个状态、每种停下的原因各是一个产品，地址里写它的名字就能看到。
// i18n-allow-block: 示例数据里的中文名称
import type { FlowAction, FlowEvent, FlowKind, FlowRun, FlowRunEvent, FlowRunState, FlowRunSummary } from '../../src/wire/flows'
import { blockedPlan, currentVersion, environmentFlow, environmentPlan, environmentRuns, releasedBeforePlan, releaseFlow, runsByReason, runsByState } from './fixtures'
import type { Page, PastRun, ReleaseSource, RunBrief } from './types'

const PAGE = 20, LINES = 40
const ENDED: FlowRunState[] = ['succeeded', 'failed', 'undone', 'stopped', 'rejected', 'expired', 'stale']
const PAST: FlowRunState[] = ['succeeded', 'succeeded', 'stopped', 'failed', 'undone']
const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString()

const summary = (r: FlowRun): FlowRunSummary => ({
  runId: r.runId, flowId: r.flowId, app: r.app, product: r.product, kind: r.kind, versionLabel: r.versionLabel, state: r.state, code: r.code, rev: r.rev, startedAt: r.startedAt, finishedAt: r.finishedAt, by: r.by, ready: r.ready,
})
function brief(r: FlowRun): RunBrief {
  const at = r.steps.findIndex((s) => s.state !== 'done')
  const index = at < 0 ? r.steps.length - 1 : at
  // 收尾里的步骤不算第几步，总数里也没有它
  const main = r.steps.filter((s) => s.stepId !== 'release')
  return {
    ...summary(r), step: r.steps[index], stepAt: index < main.length ? index + 1 : 0, stepCount: main.length, outcome: r.outcome, spentEstimate: r.spentEstimate, releaseAt: r.releaseAt, address: r.address, decisionId: r.decisionId, actions: r.actions,
  }
}
function page<T>(all: T[], after?: string): Page<T> {
  const from = Number(after ?? 0), to = from + PAGE
  return { rows: all.slice(from, to), next: to < all.length ? String(to) : undefined }
}

export function sampleSource({ empty = false } = {}): ReleaseSource & { push(e: FlowRunEvent): void; add(runId: string, stepId: string, text: string): void } {
  const scenes: Record<string, FlowRun[]> = {
    example: [runsByState.running, environmentRuns.open], ...Object.fromEntries(Object.entries({ ...runsByState, ...runsByReason, ...environmentRuns }).map(([k, r]) => [k, [r]])),
    long: [{ ...runsByState.running, steps: Array.from({ length: 40 }, (_, i) => ({ ...runsByState.running.steps[i < 23 ? 0 : i === 23 ? 2 : 3], stepId: `s${i + 1}`, label: { zh: `第 ${i + 1} 项检查`, en: `Check ${i + 1}` } })) }],
  }
  const products = Object.entries(scenes).map(([id, list], i) => ({ id, name: i ? `示例产品 ${i + 1}` : '示例产品', list }))
  const runs = new Map<string, FlowRun>()
  for (const p of products) p.list = p.list.map((r) => ({ ...r, product: { id: p.id, name: p.name }, runId: `${p.id}-${r.kind}` }))
  for (const p of products) for (const r of p.list) runs.set(r.runId, r)

  const watchers = new Set<(e: FlowRunEvent) => void>()
  const push = (e: FlowRunEvent) => { for (const w of watchers) w(e) }
  const logs = new Map<string, FlowEvent[]>()
  function lines(runId: string, stepId: string): FlowEvent[] {
    const key = `${runId}/${stepId}`
    if (!logs.has(key)) logs.set(key, Array.from({ length: 130 }, (_, i) => ({ seq: i + 1, at: ago(6 - i / 30), stepId, level: 'info', text: i % 9 ? `checked ${i + 1} of 130` : `GET https://example.com/version → 0.53.0, waiting for 0.54.0 (attempt ${i + 1})` })))
    return logs.get(key)!
  }
  const find = (id: string) => products.find((p) => p.id === id) ?? products[0]
  const one = (id: string) => { const r = runs.get(id); if (!r) throw new Error('flow_not_found'); return r }
  function past(productId: string): PastRun[] {
    const p = find(productId), kinds = p.list.map((r) => r.kind)
    const now = p.list.filter((r) => ENDED.includes(r.state)).map(summary)
    return [...now, ...Array.from({ length: 47 }, (_, i): PastRun => {
      const kind = kinds[i % kinds.length]
      const start = 1440 * (i + 1)
      return { ...summary(p.list[i % kinds.length]), runId: `${p.id}-past-${i}`, versionLabel: `0.${53 - i}.0${kind === 'environment' ? '-rc1' : ''}`, state: PAST[i % PAST.length], code: undefined, startedAt: ago(start), finishedAt: ago(start - 8 - (i % 5)), by: i % 3 ? { kind: 'me', name: '' } : { kind: 'agent', name: '发布助手' } }
    })]
  }
  const pastRun = (runId: string): FlowRun => {
    const row = past(runId.split('-past-')[0]).find((r) => r.runId === runId)
    if (!row) throw new Error('flow_not_found')
    const plan = row.kind === 'environment' ? environmentPlan : runsByState.succeeded.plan!
    const stop = row.state === 'succeeded' ? plan.steps.length : 1
    return { ...runsByState.succeeded, ...row, plan, steps: plan.steps.map((s, i) => ({ stepId: s.stepId, label: s.label, kind: s.kind, attempt: i <= stop ? 1 : 0, state: i < stop ? 'done' : i === stop ? 'failed' : 'skipped', startedAt: i <= stop ? row.startedAt : undefined, finishedAt: i <= stop ? row.finishedAt : undefined })) }
  }
  const get = (id: string) => (id.includes('-past-') ? pastRun(id) : one(id))

  return {
    async products(after) { return page(empty ? [] : products.map((p) => ({ product: { id: p.id, name: p.name }, lastRun: summary(p.list[0]) })), after) },
    async now(productId) {
      const p = find(productId)
      return { product: { id: p.id, name: p.name }, slots: p.list.map((r) => ({ flowId: r.flowId, kind: r.kind, run: brief(runs.get(r.runId)!) })) }
    },
    async history(productId, after, kind) { return page(past(productId).filter((r) => !kind || r.kind === kind), after) },
    async run(runId) { const r = get(runId); return { ...brief(r), steps: r.steps.map(({ tail: _tail, ...s }) => s) } },
    async output(runId, stepId, at = {}) {
      const all = lines(runId, stepId)
      const last = all.length ? all[all.length - 1].seq : 0
      if (at.after !== undefined) {
        const rest = all.filter((e) => e.seq > at.after!)
        const events = rest.slice(0, LINES)
        return { events, next: events.length ? events[events.length - 1].seq : at.after, more: rest.length > LINES }
      }
      const head = at.before === undefined ? all : all.filter((e) => e.seq < at.before!)
      return { events: head.slice(-LINES), next: last, more: head.length > LINES }
    },
    async flow(runId) {
      const r = get(runId)
      const plan = r.plan!
      const steps = plan.steps.map((s) => ({ id: s.stepId, label: s.label, kind: s.kind, timeoutSec: 60 }))
      return { version: { ...currentVersion, flowId: r.flowId, definition: { ...currentVersion.definition, kind: r.kind, steps } }, diff: plan.diff && { ...plan.diff, scripts: [{ path: 'scripts/publish.sh', patch: '@@ -1,2 +1,3 @@\n set -eu\n+./check-version.sh "$1"\n ./upload.sh "$1"' }] } }
    },
    // 0.53.0 发布过；验收环境填 0.0.0 能看到「现在还不能开始」
    async preview(flowId, version) {
      const kind: FlowKind = flowId === environmentFlow.flowId ? 'environment' : 'release'
      const plan = version === '0.0.0' ? { ...blockedPlan, blockers: blockedPlan.blockers.map((b) => (b.next?.kind === 'open_run' ? { ...b, next: { ...b.next, params: { runId: 'running-release' } } } : b)) } : version === '0.53.0' ? releasedBeforePlan : kind === 'environment' ? environmentPlan : { ...releasedBeforePlan, releasedBefore: false }
      return { ...plan, flowId: kind === 'environment' ? environmentFlow.flowId : releaseFlow.flowId, inputs: { version } }
    },
    async request() {},
    async control(run, action) {
      const r = one(run.runId)
      const to: Partial<Record<FlowAction, Partial<FlowRun>>> = {
        pause: { state: 'paused', code: 'by_user', actions: ['resume', 'stop'] },
        stop: { state: 'finishing', outcome: 'stopped', code: undefined, actions: [] },
        end_hold: { state: 'finishing', outcome: 'succeeded', code: undefined, actions: [] },
      }
      const next = { ...r, ...(to[action] ?? { state: 'running' as const, code: undefined, actions: ['pause', 'stop'] as FlowAction[] }), rev: r.rev + 1 }
      runs.set(r.runId, next)
      push({ runId: r.runId, rev: next.rev, state: next.state })
    },
    watch(on) { watchers.add(on); return () => watchers.delete(on) },
    push,
    add(runId, stepId, text) { const all = lines(runId, stepId); all.push({ seq: all.length + 1, at: ago(0), stepId, level: 'info', text }) },
  }
}
// i18n-allow-block-end
