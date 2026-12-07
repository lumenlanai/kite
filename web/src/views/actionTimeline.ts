// 时间线的纯逻辑。
//
// 为什么单独一个文件：节点分档、跳转目标、新消息计数、贴边提示的方向与处数，全部是
// 「给一组数字算出一个结论」的纯函数。它们放在 ActionCenterView.vue 里也能跑，但测不动——
// 单测环境（happy-dom）没有排版引擎，量不出任何几何；把判断从测量里剥出来之后，
// 判断可以在单测里逐条验，测量交给真实浏览器的视觉门。两边各自验各自能验的那一半。

/** 流里一条消息的性质。与 ActionCenterView 的时间线投影同源。 */
export type FlowKind =
  | 'delegate' | 'plan' | 'dispatch' | 'report' | 'verdict'
  // `answer` 是领队交给用户的终局结论：这场行动的产出本身，
  // 不是一条系统状态，所以它署名领队、排在「已结束」那一行之前。
  | 'ask' | 'signal' | 'wait' | 'mine' | 'answer' | 'terminal'

/** 这条消息是谁说的。 */
export type FlowWho = 'app' | 'lead' | 'worker' | 'me' | 'system'

/**
 * 竖轴上那个点的四档。
 *
 * - `you`     你说过的话 —— 长空青实心 11px + 外圈，可点跳转
 * - `waiting` 等你回复 —— 牵丝金实心 11px + 外圈 + 扩散环，可点跳转
 * - `answered` 问过你、已经了结的提问 —— 中性墨色 11px + 外圈，可点跳转
 * - `result`  判断结论 / 领队安排 / 执行汇报 —— 中性 7px
 * - `system`  派单等系统条 —— 中性 5px
 */
export type FlowNodeTier = 'you' | 'waiting' | 'answered' | 'result' | 'system'

/**
 * 一条消息落在哪一档。
 *
 * 🔴 已经了结的提问落到「已了结」这一档，不留在「等你回复」：牵丝金是**等人**的信号，
 * 一条已经答完的问题再顶着金点，等于界面一直在喊一件已经了结的事。它也不借「你说过的话」
 * 的长空青——那颜色在时间线上读起来像「还在进行」（汇流 DC-1 复审 W2）。用中性墨色，
 * 但照旧加重、照旧可点：长流里「我上次是在哪儿拍的板」是最常用的一次回看。
 */
export function flowNodeTier(kind: FlowKind, who: FlowWho, answered: boolean): FlowNodeTier {
  if (kind === 'ask') return answered ? 'answered' : 'waiting'
  if (who === 'me') return 'you'
  if (who === 'system') return 'system'
  return 'result'
}

/** 加重的三档可点跳转，其余只是刻度。 */
export function flowNodeClickable(tier: FlowNodeTier): boolean {
  return tier === 'you' || tier === 'waiting' || tier === 'answered'
}

/**
 * 这一批 id 里，哪几条是以前没见过的。
 *
 * 「有 N 条新消息」不能拿前后两次的条数相减：一条排队中的插话被领队读走时会**进入**时间线，
 * 而同一刻另一条系统条可能被合并掉，条数之差会把这次变化算成 0。按 id 数才是「真的多了哪几条」。
 */
export function newFlowEntryIds(seen: ReadonlySet<string>, ids: readonly string[]): string[] {
  const out: string[] = []
  for (const id of ids) {
    if (!seen.has(id)) out.push(id)
  }
  return out
}

/** 一个节点在流内的纵向位置（视口坐标）。 */
export interface FlowMark {
  id: string
  top: number
  bottom: number
}

/** 视口上下沿（视口坐标）。 */
export interface FlowViewport {
  top: number
  bottom: number
}

/**
 * 把「需要你」的节点按是否滚出视口分成上方 / 下方两堆。
 *
 * 留 4px 容差：只露出一条缝的那一处按「已经滚出去」算——让人对着一个看不清的半截去找，
 * 比直接告诉他「上面还有」更糟。顺序沿用传入顺序（即时间序），于是 `above` 的最后一个 = 上方最近的那处，
 * `below` 的第一个 = 下方最近的那处——贴边提示点下去就落在最近的那一处，不用跨过整条流。
 */
export function splitWaitingOutsideView(
  view: FlowViewport,
  marks: readonly FlowMark[],
  slack = 4,
): { above: string[]; below: string[] } {
  const above: string[] = []
  const below: string[] = []
  for (const mark of marks) {
    if (mark.bottom < view.top + slack) above.push(mark.id)
    else if (mark.top > view.bottom - slack) below.push(mark.id)
  }
  return { above, below }
}

/**
 * 贴边提示点下去该落到哪一条。
 *
 * 上方取最近的一条（数组末尾），下方取最近的一条（数组开头）——都是「离当前视线最近的那处」，
 * 而不是「最早 / 最晚的那处」：用户按的是「往这个方向找下一个」，不是「跳到尽头」。
 */
export function nearestWaitingId(
  direction: 'up' | 'down',
  split: { above: string[]; below: string[] },
): string {
  if (direction === 'up') return split.above[split.above.length - 1] ?? ''
  return split.below[0] ?? ''
}
