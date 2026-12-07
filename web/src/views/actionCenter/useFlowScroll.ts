import { computed, nextTick, ref, watch, type Ref } from 'vue'
import { nearestWaitingId, newFlowEntryIds, splitWaitingOutsideView, type FlowMark } from '../actionTimeline'
import { useFitViewportHeight } from '../../composables/useFitViewportHeight'
import type { FlowEntry } from './useActionTimeline'

/** 长流的滚动与贴边提示要读的外部状态：都由行动中心页面提供。 */
export interface FlowDeps {
  flowEl: Readonly<Ref<HTMLElement | null>>
  measureClips: () => void
  pageEl: Readonly<Ref<HTMLElement | null>>
  resetProjectScopedState: () => void
  selectedId: Readonly<Ref<string>>
  timeline: Readonly<Ref<FlowEntry[]>>
}

export function useFlowScroll(deps: FlowDeps) {
  const { flowEl, measureClips, pageEl, resetProjectScopedState, selectedId, timeline } = deps

  // 与工作台各页同一口径（useFitViewportHeight）：顶栏 / 横幅 / 页脚变化都会重新实测。
  useFitViewportHeight(pageEl, { onFit: () => syncAxisPixel() })

  // ── 竖轴必须落在整像素上（原型上实测踩过）────────────────
  //
  // 🔴 一条 2px 宽的线只要起点落在半像素位，就会被抗锯齿劈成两条各半强度的线——
  // 肉眼看上去是**这条轴不见了**（原型上量到 x=68.5 时线完全消失，改成 x=68 宽 2px 后正常）。
  // 所以线一律 `left: <整数>px; width: 2px`，绝不用 `translateX(-50%)` 去居中。
  //
  // 但「自己写整数」还不够：这一页的外框内边距是 `clamp(12px, 2vw, 24px)`，880px 宽时它是
  // **17.6px**，于是整条右栏的起点就带着 .6 的小数，线写多少都落在半像素位。CSS 看不见祖先的
  // 绝对位置，算不出这个补偿——只能量一次。下面这几行把「流的内容起点距整像素还差多少」量出来，
  // 作为一个 CSS 变量交给样式，轴与轴上的点都读它。
  const axisNudge = ref(0)

  function syncAxisPixel() {
    const el = flowEl.value
    if (!el) return
    const style = window.getComputedStyle(el)
    const contentX = el.getBoundingClientRect().left
      + (parseFloat(style.borderLeftWidth) || 0)
      + (parseFloat(style.paddingLeft) || 0)
    if (!Number.isFinite(contentX)) return
    const nudge = Math.ceil(contentX) - contentX
    if (Math.abs(nudge - axisNudge.value) > 0.005) axisNudge.value = nudge
  }

  // 流的宽度不止随窗口变：右栏工作面一开一收也会挪动它的左边。盯住这一个元素最省心。
  let flowObserver: ResizeObserver | undefined

  // 用户已经贴在流末尾时才自动吸底。他正在上翻旧消息时把他甩回底部，比不自动滚更糟。
  const stickToBottom = ref(true)

  // 减少动态偏好：平滑滚动与落点闪烁都要跟着停。CSS 里的动画有自己的 @media 块，
  // 这里管的是 JS 主动发起的那部分（scrollTo 的 behavior）。
  function prefersReducedMotion(): boolean {
    try {
      return window.matchMedia?.('(prefers-reduced-motion: reduce)').matches ?? false
    } catch {
      return false
    }
  }

  function onFlowScroll() {
    const el = flowEl.value
    if (!el) return
    stickToBottom.value = el.scrollHeight - el.scrollTop - el.clientHeight < 80
    // 回到底部就等于「都看过了」。
    if (stickToBottom.value) unseenCount.value = 0
    updateFlowHints()
  }

  async function scrollFlowToBottom(force = false, smooth = false) {
    if (!force && !stickToBottom.value) return
    await nextTick()
    const el = flowEl.value
    if (!el) return
    if (smooth && !prefersReducedMotion() && typeof el.scrollTo === 'function') {
      el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' })
    } else {
      el.scrollTop = el.scrollHeight
    }
    updateFlowHints()
  }

  /** 上翻期间新到的消息条数。回到底部或换一场行动即清零。 */
  const unseenCount = ref(0)

  /** 这一场行动里已经见过的消息 id。换一场行动就清空。 */
  const seenFlowIds = new Set<string>()

  /** 第一次把一场行动的流铺满不算「新消息」——那是打开，不是有人在说话。 */
  let flowPrimed = false

  /** 刚进场的那几条：只用来放一次淡入 + 上移的入场动画。 */
  const freshFlowIds = ref<Set<string>>(new Set())

  let freshTimer: number | undefined

  /** 点击跳转的落点：闪一圈，好让人知道停在了哪条。 */
  const flashFlowId = ref('')

  let flashTimer: number | undefined

  /** 需要你的那几处此刻在视口上方 / 下方各有几个。 */
  const waitingOutside = ref<{ above: string[]; below: string[] }>({ above: [], below: [] })

  watch(flowEl, (el) => {
    flowObserver?.disconnect()
    flowObserver = undefined
    if (!el || typeof ResizeObserver === 'undefined') return
    flowObserver = new ResizeObserver(() => {
      syncAxisPixel()
      updateFlowHints()
    })
    flowObserver.observe(el)
    syncAxisPixel()
  })

  const waitingEntryIds = computed(
    () => timeline.value.filter((entry) => entry.node === 'waiting').map((entry) => entry.id),
  )

  /** 抬头「等你回复」徽标点下去落到的那一处（最早还没答的那条）。 */
  const waitingHeadEntryId = computed(() => waitingEntryIds.value[0] ?? '')

  // 一次命中，而不是「把整条流取回来再挨个比 id」：长流有上百条，而这个函数在每次跳转与
  // 每次落点闪烁时都要跑。id 走 CSS.escape——它是服务端给的事件标识，不该假设它天然是个
  // 合法的 CSS 标识符。
  function flowEntryElement(id: string): HTMLElement | null {
    const host = flowEl.value
    if (!host || !id) return null
    return host.querySelector<HTMLElement>(`[data-flow-id="${CSS.escape(id)}"]`)
  }

  /** 竖轴上那些「需要你」的点此刻在哪儿（视口坐标）。 */
  function waitingMarks(): FlowMark[] {
    const host = flowEl.value
    if (!host) return []
    const marks: FlowMark[] = []
    // 🔴 直接筛「等你回复」那一档：滚动时这里一秒要跑几十次，而需要提示的点通常只有一两个。
    // 取回整条流再逐条看 dataset，等于每一帧把上百个节点都摸一遍。
    for (const el of host.querySelectorAll<HTMLElement>('[data-flow-node="waiting"]')) {
      const box = el.getBoundingClientRect()
      marks.push({ id: el.dataset.flowId ?? '', top: box.top, bottom: box.bottom })
    }
    return marks
  }

  // 每帧最多量一次：滚动事件一秒能来上百个，每个都把流里的点全量测一遍会卡住滚动本身。
  let hintFrame = 0

  function measureFlowHints() {
    hintFrame = 0
    const host = flowEl.value
    if (!host) {
      waitingOutside.value = { above: [], below: [] }
      return
    }
    const box = host.getBoundingClientRect()
    waitingOutside.value = splitWaitingOutsideView(
      { top: box.top, bottom: box.bottom },
      waitingMarks(),
    )
  }

  function updateFlowHints() {
    if (typeof requestAnimationFrame !== 'function') {
      measureFlowHints()
      return
    }
    if (hintFrame) return
    hintFrame = requestAnimationFrame(measureFlowHints)
  }

  /**
   * 跳到流里的某一条：平滑滚过去 + 落点闪一圈。
   *
   * 🔴 只滚不闪的话，长流里人根本不知道停在了哪条——一屏内容看起来都一样。
   */
  function jumpToFlowEntry(id: string) {
    const host = flowEl.value
    const el = flowEntryElement(id)
    flashFlowId.value = id
    if (flashTimer) window.clearTimeout(flashTimer)
    flashTimer = window.setTimeout(() => {
      if (flashFlowId.value === id) flashFlowId.value = ''
    }, 1600)
    if (!host || !el) return
    const offset = el.getBoundingClientRect().top - host.getBoundingClientRect().top
    const centered = Math.max(0, (host.clientHeight - el.offsetHeight) / 2)
    const top = Math.max(0, host.scrollTop + offset - centered)
    if (!prefersReducedMotion() && typeof host.scrollTo === 'function') {
      host.scrollTo({ top, behavior: 'smooth' })
    } else {
      host.scrollTop = top
    }
    window.setTimeout(updateFlowHints, 80)
  }

  /** 贴边提示：往这个方向找最近的那一处需要你的地方。 */
  function jumpToWaiting(direction: 'up' | 'down') {
    const id = nearestWaitingId(direction, waitingOutside.value)
    if (id) jumpToFlowEntry(id)
  }

  /** 底部「N 条新消息」：点了才过去。 */
  function jumpToLatest() {
    stickToBottom.value = true
    unseenCount.value = 0
    void scrollFlowToBottom(true, true)
  }

  watch(selectedId, async () => {
    resetProjectScopedState()
    await scrollFlowToBottom(true)
    measureClips()
  })

  // 流变了就在这一处收口：新进来哪几条、要不要吸底、要不要重量。
  //
  // 🔴 只有一个 watcher。此前是两个（一个盯条数、一个盯内容），而它们对同一件事各有一半判断：
  // 盯条数的那个负责吸底，可条数不是「有没有新消息」的答案——一条排队中的插话被领队读走时会
  // **进入**时间线，同一刻另一条系统条被合并掉，条数之差是 0；反过来撤回一句话会让条数变小，
  // 于是它照样吸一次底。判断只按 id 算一次（newFlowEntryIds），吸底跟着那个判断走。
  // 语言换了、内容换了也要重量一次：同一段话在两种语言下的行数不一样。
  watch(timeline, (entries) => {
    const ids = entries.map((entry) => entry.id)
    const fresh = newFlowEntryIds(seenFlowIds, ids)
    for (const id of ids) seenFlowIds.add(id)
    if (!flowPrimed) {
      // 打开这一场时铺下来的那一批：记下来当作已见过，不进场动画、不计入新消息。
      if (ids.length) {
        flowPrimed = true
        void scrollFlowToBottom()
      }
    } else if (fresh.length) {
      freshFlowIds.value = new Set(fresh)
      if (freshTimer) window.clearTimeout(freshTimer)
      freshTimer = window.setTimeout(() => { freshFlowIds.value = new Set() }, 600)
      // 用户正在上翻：不抢他的视线，只在底部贴一条数目（scrollFlowToBottom 自己守着这条）。
      if (!stickToBottom.value) unseenCount.value += fresh.length
      void scrollFlowToBottom()
    }
    void nextTick(() => {
      measureClips()
      updateFlowHints()
      syncAxisPixel()
    })
  }, { deep: false })

  /** 换了一场行动：吸底、未读计数、见过哪几条、入场与闪烁、贴边提示都回到初始。 */
  function resetFlowState() {
    stickToBottom.value = true
    unseenCount.value = 0
    seenFlowIds.clear()
    freshFlowIds.value = new Set()
    flashFlowId.value = ''
    waitingOutside.value = { above: [], below: [] }
    flowPrimed = false
  }

  /** 页面离开：收掉定时器、动画帧与尺寸观察。 */
  function disposeFlow() {
    if (freshTimer !== undefined) window.clearTimeout(freshTimer)
    if (flashTimer !== undefined) window.clearTimeout(flashTimer)
    if (hintFrame) cancelAnimationFrame(hintFrame)
    flowObserver?.disconnect()
  }

  return { axisNudge, syncAxisPixel, onFlowScroll, scrollFlowToBottom, unseenCount, freshFlowIds, flashFlowId, waitingOutside, waitingHeadEntryId, updateFlowHints, jumpToFlowEntry, jumpToWaiting, jumpToLatest, resetFlowState, disposeFlow }
}
