// 示例：扮演云鸢，按真实返回的样子回应发布应用的每一种调用。每个状态、每种停下的原因各是一个产品，地址里写它的名字就能看到。
// 只在单独打开、测试和几何门里用，不进正式产物。
// i18n-allow-block: 示例数据里的中文名称
import type { FlowAction, FlowEvent, FlowKind, FlowRun, FlowRunEvent, FlowRunState, FlowRunSummary } from '../../src/wire/flows'
import { blockedPlan, currentVersion, environmentFlow, environmentPlan, environmentRuns, releasedBeforePlan, releaseFlow, runsByReason, runsByState } from './fixtures'

const ENDED: FlowRunState[] = ['succeeded', 'failed', 'undone', 'stopped', 'rejected', 'expired', 'stale']
const PAST: FlowRunState[] = ['succeeded', 'succeeded', 'stopped', 'failed', 'undone']
const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString()
type Args = Record<string, any>
export type SampleReply = { status: 'done'; result: { structuredContent: unknown } } | { status: 'failed'; code: string }

function summary(r: FlowRun): FlowRunSummary {
  const { runId, flowId, app, product, kind, versionLabel, state, code, rev, startedAt, finishedAt, by, ready } = r
  const main = r.steps.filter((s) => s.stepId !== 'release')
  const at = r.steps.find((s) => s.state !== 'done') ?? r.steps[r.steps.length - 1]
  const current = ENDED.includes(state) ? undefined : { ...at, code: at.code ?? code, index: main.indexOf(at) + 1, total: main.length, actions: r.actions, needsUser: r.needsUser, releaseAt: r.releaseAt, address: r.address }
  return { runId, flowId, app, product, kind, versionLabel, state, code, rev, startedAt, finishedAt, by, ready, current }
}
function page<T>(all: T[], after: string | undefined, limit: number) {
  const from = Number(after ?? 0), to = from + limit
  return { rows: all.slice(from, to), next: to < all.length ? String(to) : undefined }
}

/** empty：一份步骤都没有；no：读什么都回这个码；act：开始和控制都回这个码；exitCode：失败步骤写一条 level=exit 事件（后端真实格式）；blankLog 时只留 state + exit 两条事件。 */
export function sampleHost({ empty = false, no = '', act = '', exitCode, blankLog = false }: { empty?: boolean; no?: string; act?: string; exitCode?: number; blankLog?: boolean } = {}) {
  const long = runsByState.running
  const scenes: Record<string, FlowRun[]> = {
    example: [runsByState.running, environmentRuns.open], ...Object.fromEntries(Object.entries({ ...runsByState, ...runsByReason, ...environmentRuns }).map(([k, r]) => [k, [r]])),
    // 有步骤、一次都没跑过；能点的有三个
    never: [runsByState.running, environmentRuns.open], three: [{ ...runsByReason.step_failed, needsUser: true }],
    long: [{ ...long, steps: Array.from({ length: 40 }, (_, i) => ({ ...long.steps[i < 23 ? 0 : i === 23 ? 2 : 3], stepId: `s${i + 1}`, label: { zh: `第 ${i + 1} 项检查`, en: `Check ${i + 1}` } })) }],
  }
  const products = Object.entries(scenes).map(([id, list], i) => {
    const product = { id, name: i ? `示例产品 ${i + 1}` : '示例产品' }
    return { product, list: list.map((r): FlowRun => ({ ...r, product, runId: `${id}-${r.kind}`, flowId: `${id}/${r.kind}` })) }
  })
  const runs = new Map(products.flatMap((p) => p.list).map((r) => [r.runId, r]))
  const watchers = new Set<(e: FlowRunEvent) => void>()
  const push = (e: FlowRunEvent) => { for (const w of watchers) w(e) }
  const logs = new Map<string, FlowEvent[]>()
  function lines(runId: string, stepId: string): FlowEvent[] {
    const key = `${runId}/${stepId}`
    if (!logs.has(key)) {
      const all: FlowEvent[] = blankLog
        ? (exitCode === undefined ? [] : [
          { seq: 1, at: ago(0), stepId, level: 'state', text: 'failed:step_failed' },
          { seq: 2, at: ago(0), stepId, level: 'exit', text: String(exitCode) },
        ])
        : Array.from({ length: 130 }, (_, i) => ({ seq: i + 1, at: ago(6 - i / 30), stepId, level: i ? 'output' : 'state', text: !i ? 'running' : i % 9 ? `checked ${i + 1} of 130` : `GET https://example.com/version → 0.53.0, waiting for 0.54.0 (attempt ${i + 1})` }))
      if (!blankLog && exitCode !== undefined) all.push({ seq: all.length + 1, at: ago(0), stepId, level: 'exit', text: String(exitCode) })
      logs.set(key, all)
    }
    return logs.get(key)!
  }
  const find = (id: string) => products.find((p) => p.product.id === id)
  const refuse = (code: string): never => { throw Object.assign(new Error(code), { code }) }
  function past(productId: string): FlowRunSummary[] {
    const p = find(productId)
    if (!p || productId === 'never') return []
    const over = p.list.map((r) => runs.get(r.runId)!).filter((r) => ENDED.includes(r.state)).map(summary)
    return [...over, ...Array.from({ length: 47 }, (_, i): FlowRunSummary => {
      const kind = p.list[i % p.list.length].kind, start = 1440 * (i + 1)
      return { ...summary(p.list[i % p.list.length]), current: undefined, runId: `${productId}-past-${i}`, versionLabel: `0.${53 - i}.0${kind === 'environment' ? '-rc1' : ''}`, state: PAST[i % PAST.length], code: undefined, startedAt: ago(start), finishedAt: ago(start - 8 - (i % 5)), by: i % 3 ? { kind: 'me', name: '' } : { kind: 'agent', name: '发布助手' } }
    })]
  }
  function get(runId: string): FlowRun {
    const run = runs.get(runId)
    if (run) return run
    const row = past(runId.split('-past-')[0]).find((r) => r.runId === runId) ?? refuse('flow_not_found')
    const plan = row.kind === 'environment' ? environmentPlan : runsByState.succeeded.plan!, stop = row.state === 'succeeded' ? plan.steps.length : 1
    return { ...runsByState.succeeded, ...row, plan, steps: plan.steps.map((s, i) => ({ stepId: s.stepId, label: s.label, kind: s.kind, attempt: i <= stop ? 1 : 0, state: i < stop ? 'done' : i === stop ? 'failed' : 'skipped', startedAt: i <= stop ? row.startedAt : undefined, finishedAt: i <= stop ? row.finishedAt : undefined })) }
  }
  const kindOf = (flowId: string) => flowId.split('/')[1] as FlowKind
  function move(run: FlowRun, change: Partial<FlowRun>) {
    const next = { ...run, ...change, rev: run.rev + 1 }
    runs.set(run.runId, next)
    push({ runId: run.runId, rev: next.rev, state: next.state })
    return next
  }

  const tools: Record<string, (a: Args) => unknown> = {
    kite_list_flows({ after, limit }) {
      const all = empty ? [] : products.flatMap((p) => p.list.map((r) => ({ ...(r.kind === 'release' ? releaseFlow : environmentFlow), flowId: r.flowId, product: p.product, lastRun: p.product.id === 'never' ? undefined : { ...summary(runs.get(r.runId)!), current: undefined } })))
      const { rows, next } = page(all, after, limit)
      return { flows: rows, next }
    },
    kite_list_flow_runs({ productId, kind, after, limit }) {
      const { rows, next } = page(past(productId).filter((r) => !kind || r.kind === kind), after, limit)
      return { runs: rows, next }
    },
    kite_get_flow_run({ runId, stepId, plan, before, after, limit }) {
      const r = get(runId), all = stepId ? lines(runId, stepId) : [], last = all.length ? all[all.length - 1].seq : 0
      const rest = all.filter((e) => (after === undefined || e.seq > after) && (before === undefined || e.seq < before))
      const events = after === undefined ? rest.slice(-limit) : rest.slice(0, limit)
      // 收尾里还没做到的步骤不在里面
      const steps = r.steps.filter((s) => s.stepId !== 'release' || s.state !== 'pending')
      return { run: { ...r, ...summary(r), steps, plan: plan ? r.plan : undefined }, log: { events, next: after === undefined ? last : events.length ? events[events.length - 1].seq : after, more: rest.length > limit } }
    },
    kite_get_flow({ flowId, against }) {
      const kind = kindOf(flowId), plan = kind === 'environment' ? environmentPlan : runsByState.succeeded.plan!
      const steps = plan.steps.map((s) => ({ id: s.stepId, label: s.label, kind: s.kind, timeoutSec: 60 }))
      return {
        flow: { ...(kind === 'environment' ? environmentFlow : releaseFlow), flowId }, current: { ...currentVersion, flowId, definition: { ...currentVersion.definition, kind, steps } },
        diff: against && plan.diff && { ...plan.diff, scripts: [{ path: 'scripts/publish.sh', patch: '@@ -1,2 +1,3 @@\n set -eu\n+./check-version.sh "$1"\n ./upload.sh "$1"' }] },
      }
    },
    // 0.53.0 发布过；填 0.0.0 能看到「现在还不能开始」
    kite_preview_flow_run({ flowId, inputs }) {
      const { version } = inputs as { version: string }
      if (!/^\d+\.\d+\.\d+(-rc\d+)?$/.test(version)) refuse('flow_invalid')
      const busy = version === '0.0.0' || act === 'flow_run_active' && runs.get('stopped-release')!.rev > 5
      const plan = busy ? { ...blockedPlan, blockers: blockedPlan.blockers.map((b) => (b.next?.kind === 'open_run' ? { ...b, next: { ...b.next, params: { runId: 'running-release' } } } : b)).slice(version === '0.0.0' ? 0 : -1) }
        : kindOf(flowId) === 'environment' ? environmentPlan : { ...releasedBeforePlan, releasedBefore: version === '0.53.0' }
      return { ...plan, flowId, inputs }
    },
    kite_request_flow_run({ flowId }) {
      // 别处先开始了一次
      if (act === 'flow_run_active') move(runs.get('stopped-release')!, {})
      if (act) refuse(act)
      const run = runs.get(flowId.replace('/', '-'))!
      return summary(move(run, { ...runsByState.awaiting_approval, product: run.product, runId: run.runId, flowId, kind: run.kind }))
    },
    kite_control_flow_run({ runId, action, expectedRev }) {
      const r = get(runId)
      // 在别处已经结束
      if (act === 'flow_run_ended') move(r, { ...runsByState.stopped, product: r.product, runId, flowId: r.flowId })
      if (act) refuse(act)
      if (expectedRev !== r.rev) refuse('flow_rev_conflict')
      const to: Partial<Record<FlowAction, Partial<FlowRun>>> = {
        pause: { state: 'paused', code: 'by_user', actions: ['resume', 'stop'] },
        stop: { state: 'finishing', outcome: 'stopped', code: undefined, actions: [] },
        end_hold: { state: 'finishing', outcome: 'succeeded', code: undefined, actions: [] },
      }
      return summary(move(r, to[action as FlowAction] ?? { state: 'running', code: undefined, actions: ['pause', 'stop'] }))
    },
  }
  return {
    answer(name: string, args: Args = {}): SampleReply {
      if (no) return { status: 'failed', code: no }
      if (!tools[name]) return { status: 'failed', code: 'app_tool_undeclared' }
      try { return { status: 'done', result: { structuredContent: JSON.parse(JSON.stringify(tools[name](args))) } } } catch (e) {
        const code = (e as { code?: string }).code
        if (!code) throw e
        return { status: 'failed', code }
      }
    },
    watch(on: (e: FlowRunEvent) => void) { watchers.add(on) },
    push,
    add(runId: string, stepId: string, text: string) { const all = lines(runId, stepId); all.push({ seq: all.length + 1, at: ago(0), stepId, level: 'output', text }) },
  }
}
// i18n-allow-block-end
