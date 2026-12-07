import { accountOptions } from '@lumenlanai/kite-web/hooks'
import { defineStore } from 'pinia'
import { computed, reactive, ref } from 'vue'
import { config } from '../api/config'
import {
  fetchOnboarding,
  putOnboarding,
  normalize,
  type OnboardingChecklist,
  type OnboardingState,
} from '../api/onboarding'

// 首登激活引导状态。**服务端权威**（relay GET/PUT /v1/onboarding，跨设备一致），
// localStorage 仅 first-paint 加速缓存。fleet/session 快照喂完成判据（observeFleet / markSawTui）。
//
// 设计：
//   · state 是本地镜像；任何改动都 ① 立即写 localStorage 缓存（first-paint 快）② 防抖 PUT 服务端（权威）。
//     必达全绿 → completed=true（不再首登拉起、不再首会话弹 tour）。
//   · 48h 多机干预：只接 1 台且超阈（24h， 正文）→ 一次性引导卡「接入第 2 台试试」。
//   · 全程 best-effort：网络失败不阻塞 UI（G1——空态 / 进度本地仍可见、可执行出口在）。

// 多机干预阈值：首台机器连入后超此时长仍只 1 台 → 弹一次性「接第 2 台」引导卡（正文 24h）。
const MULTI_NUDGE_AFTER_MS = 24 * 60 * 60 * 1000

const CACHE_PREFIX = 'kite.onboarding.'

// checklist 五项展示定义（顺序 = 激活路径顺序）。required=false 为加分项（不计入 completed 判据）。
export interface ChecklistItemDef {
  key: string
  required: boolean
  // goto 决定「带我去」的动作类型（host 据此导航 / 开弹窗 / 跳计费）。
  goto: string
}
const CHECKLIST_ITEMS: readonly ChecklistItemDef[] = [
  { key: 'machineConnected', required: true, goto: 'addMachine' },
  { key: 'sessionOpened', required: true, goto: 'session' },
  { key: 'sawTui', required: true, goto: 'session' },
  { key: 'secondMachine', required: false, goto: 'addMachine' },
]

function emptyState(): OnboardingState {
  return { completed: false, dismissed: false, tourSeen: false, checklist: {} }
}

export const useOnboardingStore = defineStore('onboarding', () => {
  const step = accountOptions().onboardingStep
  const checklistDefs = step ? [...CHECKLIST_ITEMS, step] : CHECKLIST_ITEMS
  const state = reactive<OnboardingState>(emptyState())
  // loaded：服务端态是否已拉过一次（决定 active/tour 等门控——未 loaded 前不贸然弹，避免闪）。
  const loaded = ref(false)
  // 当前缓存归属的账号 id（账号切换时旧缓存作废）。
  const accountId = ref<string>('')
  // 单调时钟（驱动多机干预计时，测试可注入固定值，避免依赖真实时间）。
  const now = ref(Date.now())

  // 交互教程（OnboardingTutorial 全屏分步动画）开关——纯本地 UI 态，不进服务端 snapshot。
  const tutorialOpen = ref(false)
  function openTutorial() {
    tutorialOpen.value = true
  }
  function closeTutorial() {
    tutorialOpen.value = false
  }

  function tick(t?: number) {
    now.value = t ?? Date.now()
  }

  function cacheKey(): string {
    return CACHE_PREFIX + (accountId.value || 'anon')
  }

  function writeCache() {
    try {
      localStorage.setItem(cacheKey(), JSON.stringify({ accountId: accountId.value, state: snapshot() }))
    } catch {
      // localStorage 不可用（隐私模式 / 配额）→ 仅失去 first-paint 加速，服务端仍权威，不致命。
    }
  }

  function snapshot(): OnboardingState {
    return {
      completed: state.completed,
      dismissed: state.dismissed,
      tourSeen: state.tourSeen,
      checklist: { ...state.checklist },
    }
  }

  function apply(s: OnboardingState) {
    state.completed = s.completed
    state.dismissed = s.dismissed
    state.tourSeen = s.tourSeen
    state.checklist = { ...s.checklist }
  }

  // hydrate：first-paint 从 localStorage 同步回灌（账号匹配才用）。在 load() 异步拿到权威态前先有内容、不闪空。
  function hydrate(account: string) {
    accountId.value = account
    try {
      const raw = localStorage.getItem(cacheKey())
      if (raw) {
        const parsed = JSON.parse(raw) as { accountId?: string; state?: Partial<OnboardingState> }
        if (parsed.accountId === account && parsed.state) apply(normalize(parsed.state))
      }
    } catch {
      // 缓存损坏 → 忽略，等 load() 权威态。
    }
  }

  // load：拉服务端权威态（best-effort）。失败保留 hydrate 的缓存 / 默认态，仍置 loaded=true（不阻塞 UI，G1）。
  async function load(account: string) {
    accountId.value = account
    if (config.mock) {
      // mock 无真 relay：仅用本地缓存 / 默认态（hydrate 已灌），直接置 loaded。
      loaded.value = true
      return
    }
    try {
      const server = await fetchOnboarding()
      apply(server)
      writeCache()
    } catch {
      // 服务端不可达：保留缓存 / 默认态（空态 + 可执行出口仍在），不抛错卡死引导。
    } finally {
      loaded.value = true
    }
  }

  // ── 防抖持久化（任何改动后调；本地缓存立即写，服务端 PUT 合并到一拍）──
  let persistTimer: ReturnType<typeof setTimeout> | null = null
  function persist() {
    writeCache()
    if (config.mock) return
    if (persistTimer) clearTimeout(persistTimer)
    persistTimer = setTimeout(() => {
      persistTimer = null
      void putOnboarding(snapshot()).catch(() => {
        // 写失败：本地态已生效（缓存在），下次改动重试；不打断用户。
      })
    }, 400)
  }

  // 必达项全绿 → completed（不再首登拉起、不再弹 tour）。加分项 secondMachine 不计入。
  function maybeComplete() {
    if (!state.completed && allRequiredDone.value) {
      state.completed = true
    }
  }

  function setChecklist(key: string, done = true): boolean {
    if (!!state.checklist[key] === done) return false
    state.checklist = { ...state.checklist, [key]: done }
    return true
  }

  // observeFleet：fleet 快照喂自动推进判据（拨入自动打勾，O-03）。
  //   machineConnected：≥1 台在线；secondMachine：≥2 台机 或 ≥2 个 vendor（真正多机×多 agent）；
  //   sessionOpened：会话清单 ≥1（已 attach 过）。任一推进则持久。
  function observeFleet(snap: {
    onlineCount: number
    machineCount: number
    vendorCount: number
    sessionCount: number
  }) {
    let changed = false
    if (snap.onlineCount >= 1) {
      if (setChecklist('machineConnected')) changed = true
      // 记首台连入时刻（驱动多机干预计时）：仅首次记，之后不覆盖。
      if (!state.checklist.firstMachineAt) {
        state.checklist = { ...state.checklist, firstMachineAt: now.value }
        changed = true
      }
    }
    if (snap.machineCount >= 2 || snap.vendorCount >= 2) {
      if (setChecklist('secondMachine')) changed = true
    }
    if (snap.sessionCount >= 1) {
      if (setChecklist('sessionOpened')) changed = true
    }
    if (changed) {
      maybeComplete()
      persist()
    }
  }

  // markSawTui：收到首批 PTY 输出（真 TUI 镜像）→ 打勾第 3 项（session store 的 term output 汇点驱动）。
  function markSawTui() {
    if (setChecklist('sawTui')) {
      maybeComplete()
      persist()
    }
  }

  function setTourSeen() {
    if (state.tourSeen) return
    state.tourSeen = true
    persist()
  }

  // dismissChecklist：用户主动关掉浮层（仍可从「?」重开）。
  function dismissChecklist() {
    if (state.dismissed) return
    state.dismissed = true
    persist()
  }

  // dismissMultiNudge：关掉「接第 2 台」一次性引导卡（只弹一次）。
  function dismissMultiNudge() {
    if (state.checklist.multiNudgeDismissed) return
    state.checklist = { ...state.checklist, multiNudgeDismissed: true }
    persist()
  }

  // reopen：从「?」重看——清 dismissed + completed，让 checklist 浮层重新出现（保留已打勾的进度）。
  function reopen() {
    state.dismissed = false
    state.completed = false
    persist()
  }

  // resetAll：用户菜单「重看上手引导」——彻底重置（重走空态 + checklist + tour）。
  function resetAll() {
    apply(emptyState())
    persist()
  }

  // ── computed ──
  const requiredTotal = computed(() => checklistDefs.filter((i) => i.required).length)
  const requiredDoneCount = computed(
    () => checklistDefs.filter((i) => i.required && !!state.checklist[i.key]).length,
  )
  const allRequiredDone = computed(() => requiredDoneCount.value >= requiredTotal.value)
  // 进度环：必达项完成比例（0–1）。
  const progress = computed(() => (requiredTotal.value ? requiredDoneCount.value / requiredTotal.value : 0))

  // items：展示用五项（含完成态 + 是否加分项 + 跳转类型）。
  const items = computed(() =>
    checklistDefs.map((i) => ({
      key: i.key,
      required: i.required,
      goto: i.goto,
      done: !!state.checklist[i.key],
    })),
  )

  // active：checklist 浮层是否该显示（已 loaded、未完成、未关闭）。
  const active = computed(() => loaded.value && !state.completed && !state.dismissed)

  // shouldAutoStartTour：首会话打开后触发一次（已 loaded、已开过会话、tour 未看过、未完成）。
  const shouldAutoStartTour = computed(
    () => loaded.value && !!state.checklist.sessionOpened && !state.tourSeen,
  )

  // showMultiNudge：只接 1 台且超阈、加分项未达、引导卡未关过 → 弹一次性「接第 2 台」卡。
  const showMultiNudge = computed(() => {
    if (!loaded.value) return false
    if (state.checklist.secondMachine) return false
    if (state.checklist.multiNudgeDismissed) return false
    const at = state.checklist.firstMachineAt
    if (!at) return false
    return now.value - at >= MULTI_NUDGE_AFTER_MS
  })

  return {
    state,
    loaded,
    accountId,
    now,
    tutorialOpen,
    openTutorial,
    closeTutorial,
    tick,
    hydrate,
    load,
    observeFleet,
    markSawTui,
    setTourSeen,
    dismissChecklist,
    dismissMultiNudge,
    reopen,
    resetAll,
    requiredTotal,
    requiredDoneCount,
    allRequiredDone,
    progress,
    items,
    active,
    shouldAutoStartTour,
    showMultiNudge,
    // 测试 / host 直接用的 checklist getter（避免外部直接改 reactive）。
    checklist: computed<OnboardingChecklist>(() => state.checklist),
  }
})
