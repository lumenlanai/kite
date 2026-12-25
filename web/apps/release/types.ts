// 界面要的数据，一屏一个方法：每个方法只回那一屏看得见的内容，看不见的点了再取。
import type { FlowAction, FlowDiff, FlowEvent, FlowKind, FlowPlan, FlowProduct, FlowRunEvent, FlowRunSummary, FlowStepView, FlowVersion } from '../../src/wire/flows'
import type { Money } from '../../src/wire/events'

export interface ProductRow { product: FlowProduct; lastRun?: FlowRunSummary }
export interface Page<T> { rows: T[]; next?: string }

/** 一次运行的摘要，带正在进行（或停在）的那一步。 */
export interface RunBrief extends FlowRunSummary {
  step?: FlowStepView
  /** 第几步，从 1 起；0 是收尾里的步骤或已经结束，不写第几步 */
  stepAt: number
  stepCount: number
  outcome?: string
  spentEstimate: Money
  releaseAt?: string
  address?: string
  /** 有退回请求在等用户 */
  decisionId?: string
  actions: FlowAction[]
  /** 有只能由本人做的动作，去云鸢的弹框里做 */
  needsUser?: boolean
  steps: FlowStepView[]
}
/** 产品的一个用途（发布或验收环境）和它最近的一次；run 空着是还没有过。 */
export interface Slot { flowId: string; kind: FlowKind; run?: RunBrief }
export interface ProductNow { product: FlowProduct; slots: Slot[] }
export type PastRun = FlowRunSummary
/** more：往这次取的方向上还有没有；next：下次从哪一行之后续读。 */
export interface OutputPage { events: FlowEvent[]; next: number; more: boolean }
export interface FlowContent { version: FlowVersion; diff?: FlowDiff }

export interface ReleaseSource {
  products(after?: string): Promise<Page<ProductRow>>
  now(productId: string): Promise<ProductNow>
  /** kind 只取那一种用途的 */
  history(productId: string, after?: string, kind?: FlowKind): Promise<Page<PastRun>>
  run(runId: string): Promise<RunBrief>
  /** 不给位置取最后一段；before 取更早的一段；after 取新增的 */
  output(runId: string, stepId: string, at?: { before?: number; after?: number }): Promise<OutputPage>
  flow(runId: string): Promise<FlowContent>
  preview(flowId: string, version: string): Promise<FlowPlan>
  request(plan: FlowPlan): Promise<void>
  control(run: FlowRunSummary, action: FlowAction): Promise<void>
  /** 有更新时叫一声，只带编号与第几版，内容由界面自己重取；什么都不带是连接断过，开着的都重取 */
  watch(on: (e?: FlowRunEvent) => void): () => void
}
