// 协调前台空闲计时、页面可见性和滑动续期。
//
// 与 SDK 的 token 滑动过期解耦：本 composable 只管「前台无操作多久自动登出」，不碰 token；
// access token 由 SDK 内部续登维持（见 stores/auth.ts 注释）。微信频繁切后台场景下，后台短暂切走
// （< 绝对上限、非严格模式）回来视作活动、不强制重登（滑动续期，治 RK3「频繁重登伤 R1」）。
//
// 可测：全部逻辑走纯方法（reset / tick / onVisibility / markActive），now 可注入，autoBind 可关 →
// 单测用 fake timers / 注入时钟精确驱动（AC-3/AC-4，见 useIdleTimeout.test.ts）。
import { onMounted, onUnmounted } from 'vue'

const TICK_INTERVAL_MS = 15_000 // 轮询周期：每 ~15s 判一次是否已 idle
const RESET_THROTTLE_MS = 5_000 // 活动复位节流：避免每次按键都重置（高频活动只记一次）
// 默认 7 天无操作才登出（[真机反馈·E5 默认值纠偏]）。
// 背景：三级等保 E5「会话超时自动退出」是真实控制项、但**并未规定 30 分钟**——30min 是金融/政务后台的保守值。
// 云鸢是「远程长跑终端」，一刀切 30min 既伤体验又无必要。本计时器本就是**滑动窗口**（每次操作复位 lastActive），
// 故 7 天 = 「天天用就永不登出、连续 7 天不碰才重登」；安全由高危动作 step-up（E1）兜，不靠激进超时。
// account 侧 web 会话 / refresh token 本就 30 天滑动续期（每次用 rds.Expire 重置），7 天前端窗口在其内、协调。
// 更严环境可经运行时 `__KITE_RUNTIME__.idleTimeoutMs` / `strictAuth` 覆盖收紧，不必改码。
const DEFAULT_IDLE_MS = 7 * 24 * 60 * 60_000 // 默认 7 天无操作登出（滑动窗口）
const DEFAULT_CAP_MS = 7 * 24 * 60 * 60_000 // 后台静默续期绝对上限：与 idle 窗口对齐（切后台 ≤7 天回来仍续期）

export interface IdleTimeoutOptions {
  isAuthed: () => boolean
  onIdle: () => void // 触发 = auth.logout() + router.push /login?reason=idle
  now?: () => number // 注入式时钟（测试用），默认 Date.now
  autoBind?: boolean // 默认 true：onMounted 绑活动监听 / onUnmounted 解；测试 / 手动启停传 false
}

export interface IdleTimeoutHandle {
  start: () => void
  stop: () => void
  reset: () => void
  tick: () => void
  onVisibility: () => void
  markActive: () => void // 无条件刷新 lastActive（如重新登录后避免拿陈旧 lastActive 立判 idle）
  lastActiveAt: () => number // 测试辅助
}

const ACTIVITY_EVENTS = ['pointerdown', 'keydown', 'touchstart', 'wheel'] as const

export function useIdleTimeout(opts: IdleTimeoutOptions): IdleTimeoutHandle {
  const rt = (typeof window !== 'undefined' ? window.__KITE_RUNTIME__ : undefined) ?? {}
  const IDLE_MS = Number(rt.idleTimeoutMs) || DEFAULT_IDLE_MS
  const CAP_MS = Number(rt.idleAbsoluteCapMs) || DEFAULT_CAP_MS
  const STRICT = rt.strictAuth === true
  const now = opts.now ?? (() => Date.now())

  let lastActive = now()
  let hiddenAt = 0
  let timer: ReturnType<typeof setInterval> | undefined
  let bound = false

  // 活动复位（节流）：高频活动（连续按键 / 滚动）只在每 RESET_THROTTLE_MS 记一次，省开销。
  function reset() {
    const t = now()
    if (t - lastActive < RESET_THROTTLE_MS) return
    lastActive = t
  }

  // 无条件刷新（绕节流）：重新登录 / 显式续命用，防拿陈旧 lastActive 一上来就判 idle。
  function markActive() {
    lastActive = now()
  }

  // 轮询判定：仅已登录时判；前台无操作超阈值 → onIdle。
  function tick() {
    if (!opts.isAuthed()) return
    if (now() - lastActive >= IDLE_MS) opts.onIdle()
  }

  // 可见性变化：切后台记 hiddenAt；切回时——非严格 + 离开未超绝对上限 → 视作活动滑动续期（不重登）；
  // 严格模式 或 离开超绝对上限 → 立即按 idle 重判（可能直接 onIdle）。
  function onVisibility() {
    if (typeof document !== 'undefined' && document.hidden) {
      hiddenAt = now()
      return
    }
    const away = now() - hiddenAt
    if (!STRICT && away < CAP_MS) {
      lastActive = now()
      return
    }
    tick()
  }

  function start() {
    if (bound || typeof window === 'undefined') return
    bound = true
    lastActive = now()
    for (const ev of ACTIVITY_EVENTS) window.addEventListener(ev, reset, { passive: true })
    document.addEventListener('visibilitychange', onVisibility)
    timer = setInterval(tick, TICK_INTERVAL_MS)
  }

  function stop() {
    if (!bound) return
    bound = false
    for (const ev of ACTIVITY_EVENTS) window.removeEventListener(ev, reset)
    document.removeEventListener('visibilitychange', onVisibility)
    if (timer !== undefined) {
      clearInterval(timer)
      timer = undefined
    }
  }

  if (opts.autoBind !== false) {
    onMounted(start)
    onUnmounted(stop)
  }

  return { start, stop, reset, tick, onVisibility, markActive, lastActiveAt: () => lastActive }
}
