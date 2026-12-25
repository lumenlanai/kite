// 真实数据：每个方法对应云鸢的一个或两个读法，一屏只取那一屏要的。
import { KiteAppError, type KiteApp } from '../../packages/kite-app-ui/src'
import type { FlowDetail, FlowEventPage, FlowKind, FlowPage, FlowPlan, FlowRun, FlowRunEvent, FlowRunPage, FlowRunSummary, FlowStepView, Flow } from '../../src/wire/flows'
import type { ProductRow, ReleaseSource, RunBrief } from './types'

const PAGE = 20, LINES = 50, FLOWS = 100
const OVER = ['succeeded', 'failed', 'undone', 'stopped', 'rejected', 'expired', 'stale']
export const isOver = (r: Pick<FlowRunSummary, 'state'>) => OVER.includes(r.state)

/** 还没结束的，停在哪一步由服务端说；结束了的看没做成的那一步，没有就是最后一步。 */
function brief(r: FlowRun): RunBrief {
  const at = r.current
  const bad = r.steps.find((s) => s.state === 'failed' || s.state === 'unknown') ?? r.steps.find((s) => s.state !== 'done') ?? r.steps[r.steps.length - 1]
  const row = at && r.steps.find((s) => s.stepId === at.stepId)
  const step: FlowStepView | undefined = at ? { attempt: 0, ...row, stepId: at.stepId, label: at.label, kind: at.kind, state: at.state, code: at.code, reason: at.reason, next: at.next } : bad
  return { ...r, code: r.code ?? at?.code, step, stepAt: at?.index ?? 0, stepCount: at?.total ?? r.steps.length, releaseAt: r.releaseAt ?? at?.releaseAt, address: r.address ?? at?.address }
}
/** 一次提交一个键：没收到回应再点一次，仍是同一次。 */
function fresh(): string {
  return [...crypto.getRandomValues(new Uint8Array(16))].map((x) => x.toString(16).padStart(2, '0')).join('')
}

export function liveSource(app: Pick<KiteApp, 'callJSON' | 'onRuns'>): ReleaseSource {
  const call = <T>(name: string, args: Record<string, unknown>) => app.callJSON<T>(`kite_${name}`, args)
  const get = (runId: string, more = {}) => call<{ run: FlowRun; log: FlowEventPage }>('get_flow_run', { runId, limit: 1, ...more })
  const keys = new WeakMap<FlowPlan, string>()
  /** 结束了的不会再变，不重读 */
  const over = new Map<string, RunBrief>()
  async function one(runId: string): Promise<RunBrief> {
    const kept = over.get(runId)
    if (kept) return kept
    const run = brief((await get(runId)).run)
    if (isOver(run)) over.set(runId, run)
    return run
  }
  const time = (r?: FlowRunSummary) => (r ? isOver(r) ? r.finishedAt ?? r.startedAt ?? '' : '~' : '')

  return {
    async products(after) {
      const page = await call<FlowPage>('list_flows', { after, limit: FLOWS })
      const rows = new Map<string, ProductRow>()
      for (const f of page.flows) {
        const had = rows.get(f.product.id)
        if (!had || time(f.lastRun) > time(had.lastRun)) rows.set(f.product.id, { product: had?.product ?? f.product, lastRun: f.lastRun ?? had?.lastRun })
      }
      return { rows: [...rows.values()], next: page.next || undefined }
    },
    async now(productId) {
      const mine: Flow[] = []
      for (let after: string | undefined; ;) {
        const page = await call<FlowPage>('list_flows', { after, limit: FLOWS })
        mine.push(...page.flows.filter((f) => f.product.id === productId))
        if (!(after = page.next || undefined)) break
      }
      const slots = await Promise.all((['release', 'environment'] as FlowKind[]).flatMap((kind) => {
        // 同一用途有几份步骤时，用最近改过的那份；正在进行的优先
        const all = mine.filter((f) => f.kind === kind), f = all.find((x) => x.lastRun && !isOver(x.lastRun)) ?? all[0]
        return f ? [(async () => ({ flowId: f.flowId, kind, run: f.lastRun && await one(f.lastRun.runId) }))()] : []
      }))
      return { product: mine[0]?.product ?? { id: productId, name: '' }, slots }
    },
    async history(productId, after, kind) {
      const page = await call<FlowRunPage>('list_flow_runs', { productId, kind, active: false, after, limit: PAGE })
      return { rows: page.runs, next: page.next || undefined }
    },
    run: one,
    async output(runId, stepId, at = {}) { return (await get(runId, { stepId, limit: LINES, ...at })).log },
    async flow(runId) {
      const { run } = await get(runId, { plan: true })
      const version = run.plan!.version
      const got = await call<FlowDetail>('get_flow', { flowId: run.flowId, version, against: version > 1 ? version - 1 : undefined })
      return { version: got.current, diff: got.diff }
    },
    async preview(flowId, version) {
      const { current } = await call<FlowDetail>('get_flow', { flowId })
      const inputs = current.definition.inputs
      if (inputs.some((x) => x.role !== 'version')) throw new KiteAppError('more inputs', 'more_inputs', 0)
      return call<FlowPlan>('preview_flow_run', { flowId, inputs: Object.fromEntries(inputs.map((x) => [x.id, version])) })
    },
    async request(plan) {
      const idempotencyKey = keys.get(plan) ?? fresh()
      keys.set(plan, idempotencyKey)
      await call('request_flow_run', { flowId: plan.flowId, version: plan.version, inputs: plan.inputs, planDigest: plan.planDigest, idempotencyKey })
    },
    async control(run, action) { await call('control_flow_run', { runId: run.runId, action, expectedRev: run.rev }) },
    watch: (on) => app.onRuns((runs, resync) => { if (resync) on(); else for (const r of runs) on(r as FlowRunEvent) }),
  }
}
