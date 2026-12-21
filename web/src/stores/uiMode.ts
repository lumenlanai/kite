import { defineStore } from 'pinia'
import { computed, ref, watch } from 'vue'
import { getUiPrefs, setUiPrefs, UiPrefsApiError, type Focus, type UiLocale, type UiMode, type UiPrefsView } from '../api/uiPrefs'
import type { AppNavPrefs } from '../wire/apps'
import { toast } from '../composables/useToast'
import { locale, setLocale } from '../i18n'
import { uiModeMessages } from '../i18n/uiMode'
import { useAuthStore } from './auth'

// 账号的「使用方式」（极客模式 / 对话模式）。服务端权威、账号级；本 store 只是它的镜像。
//   · needsChoice：已读到服务端、且这个账号还没选过 → 首次登录的选择框出现。读不到（网络 / 服务暂时不可用）时不弹框、
//     也不挡任何界面——没读到不等于没选过。
//   · settled：第一次读取已经有了结果（成功或失败）。首登引导等它落定再决定要不要自动播放，免得选择框与引导抢屏。
//   · 智能体替用户切换后（setBy='agent'），回到页面时提示一次「已切到…（由智能体设置）」；用户自己改的永远不提示。
//   · 界面语言也记在这一份账号偏好里（locale）：账号里有值就以账号为准、同步到本机；账号里还没有（null）就把
//     本机当前的语言写上去一次；之后用户在哪里切语言（顶栏或设置页，都走 i18n 的 locale）都写回账号。
//     写回与使用方式共用同一个版本号，所以排成一队、一个接一个写。
const SEEN_PREFIX = 'kite.uimode.seen.'
// 回到页面时最多隔这么久再读一次，免得来回切标签页刷接口。
const REFRESH_MIN_GAP_MS = 15_000
const SETTLE_GIVE_UP_MS = 5_000

function newKey(): string {
  return globalThis.crypto?.randomUUID?.() ?? `k_${Date.now()}_${Math.round(Math.random() * 1e9)}`
}

export const useUiModeStore = defineStore('uiMode', () => {
  const mode = ref<UiMode | null>(null)
  const revision = ref(0)
  const setBy = ref<UiPrefsView['setBy']>('')
  // 默认模式（打开云鸢进入哪一边）：null = 还没选过；老账号也是 null，读作 developer、不写库。
  const focus = ref<Focus | null>(null)
  const focusSaving = ref(false)
  // 顶栏应用偏好（显示 / 顺序 / 首页）：null = 没设过。与智能体同一份，改完整体替换。
  const appNav = ref<AppNavPrefs | null>(null)
  const appNavSaving = ref(false)
  const loaded = ref(false)
  const settled = ref(false)
  const saving = ref(false)
  // '' | 'failed' | 'conflict'：最近一次保存没成功的原因（界面按码查文案）。
  const saveError = ref<'' | 'failed' | 'conflict'>('')
  // 账号里记着的界面语言：null = 账号还没选过；undefined = 服务端没给（旧版），这时不往账号里写。
  const serverLocale = ref<UiLocale | null | undefined>(undefined)
  // '' | 'failed' | 'invalid'：最近一次把语言写回账号没成功的原因（界面按码查文案）。
  const localeError = ref<'' | 'failed' | 'invalid'>('')

  const needsChoice = computed(() => loaded.value && mode.value === null)

  // 同一次选择的重试沿用同一个幂等键：第一次其实已经写进去只是回包丢了，重试也只写一次。
  let pending: { mode: UiMode; revision: number; key: string } | null = null
  let pendingLocale: { locale: UiLocale; revision: number; key: string } | null = null
  // 写回语言的队列；本机的语言和账号里的不一致、又还没写成功时 localeDirty 为真（下次读到服务端的值也不覆盖本机）。
  let localeQueue: Promise<void> = Promise.resolve()
  let localeDirty = false
  let lastLoadAt = 0
  // 本页已经见过的版本；刷新后靠 localStorage 接上。null = 还没见过任何一版（新浏览器），第一次读到时静默记下。
  let seenRevision: number | null = null
  let seenLoaded = false

  function seenKey(): string {
    return SEEN_PREFIX + (useAuthStore().user?.id ?? '')
  }
  function readSeen(): number | null {
    try {
      const raw = localStorage.getItem(seenKey())
      const n = raw === null ? NaN : Number(raw)
      return Number.isFinite(n) ? n : null
    } catch {
      return null
    }
  }
  function markSeen(rev: number): void {
    seenRevision = rev
    try {
      localStorage.setItem(seenKey(), String(rev))
    } catch {
      // 存不下也不影响本页：内存里的 seenRevision 照样生效。
    }
  }

  function noticeAgentChange(view: UiPrefsView): void {
    if (!seenLoaded) {
      seenRevision = readSeen()
      seenLoaded = true
    }
    if (seenRevision === null) {
      // 新浏览器第一次读到：过去的改动不补提示，只记下现在是哪一版。
      markSeen(view.revision)
      return
    }
    if (view.revision > seenRevision && view.setBy === 'agent' && view.uiMode) {
      const words = uiModeMessages[locale.value]
      toast(view.uiMode === 'easy' ? words.agentSetEasy : words.agentSetGeek)
    }
    if (view.revision > seenRevision) markSeen(view.revision)
  }

  function apply(view: UiPrefsView, notify: boolean): void {
    mode.value = view.uiMode
    revision.value = view.revision
    setBy.value = view.setBy
    focus.value = view.focus ?? null
    appNav.value = view.appNav ?? null
    serverLocale.value = view.locale
    loaded.value = true
    if (notify) noticeAgentChange(view)
    else {
      seenLoaded = true
      markSeen(view.revision)
    }
  }

  /** 读一次服务端的值。失败时保持原样（不当作「没选过」）。 */
  async function load(): Promise<void> {
    lastLoadAt = Date.now()
    // 读得慢也不能让首登引导一直等：超过这个时间就当第一次读取已有结果（读到了再补上选择框）。
    const giveUp = setTimeout(() => (settled.value = true), SETTLE_GIVE_UP_MS)
    try {
      const view = await getUiPrefs()
      apply(view, true)
      reconcileLocale(view)
    } catch {
      // 读不到：不弹选择框、不报错；回到页面时会再读。
    } finally {
      clearTimeout(giveUp)
      settled.value = true
    }
  }

  /** 回到页面时的轻量刷新（在别处——比如让智能体替自己切换之后——改过的会跟过来）。 */
  async function refresh(): Promise<void> {
    if (saving.value || Date.now() - lastLoadAt < REFRESH_MIN_GAP_MS) return
    await load()
  }

  /** 选 / 改使用方式。成功返回 true；失败原因在 saveError。 */
  async function choose(next: UiMode): Promise<boolean> {
    // 语言正在写回时先等它写完：两边共用一个版本号，抢着写只会互相撞冲突。
    await localeQueue
    if (saving.value) return false
    if (loaded.value && mode.value === next) return true
    saving.value = true
    saveError.value = ''
    const same = pending && pending.mode === next && pending.revision === revision.value
    const key = same && pending ? pending.key : newKey()
    pending = { mode: next, revision: revision.value, key }
    try {
      apply(await setUiPrefs({ uiMode: next, expectedRevision: revision.value, idempotencyKey: key }), false)
      pending = null
      return true
    } catch (e) {
      if (e instanceof UiPrefsApiError && e.code === 'ui_prefs_conflict' && e.current) {
        // 别处刚改过：以服务端当前值为准，不覆盖。
        apply(e.current, false)
        pending = null
        saveError.value = 'conflict'
      } else {
        saveError.value = 'failed'
      }
      return false
    } finally {
      saving.value = false
    }
  }

  /**
   * 改默认模式。首登选「创作」时一次写两项（focus 与对话模式）；落后一版时重读后重放一次。
   * 成功返回 true；失败时保持原值（调用方据此不跳页）。
   */
  async function chooseFocus(next: Focus, opts: { withEasy?: boolean } = {}): Promise<boolean> {
    await localeQueue
    if (focusSaving.value) return false
    const wantEasy = !!opts.withEasy && mode.value === null
    if (loaded.value && focus.value === next && !wantEasy) return true
    focusSaving.value = true
    try {
      for (let attempt = 0; attempt < 2; attempt++) {
        try {
          const change = { focus: next, ...(wantEasy ? { uiMode: 'easy' as UiMode } : {}) }
          apply(await setUiPrefs({ ...change, expectedRevision: revision.value, idempotencyKey: newKey() }), false)
          return true
        } catch (e) {
          if (!(e instanceof UiPrefsApiError) || e.code !== 'ui_prefs_conflict' || !e.current) return false
          // 别处刚改过：以服务端当前值为准；别处已经替我们选了同一个值就不必再写。
          apply(e.current, false)
          if (focus.value === next && !(wantEasy && mode.value === null)) return true
        }
      }
      return false
    } finally {
      focusSaving.value = false
    }
  }

  /** 改顶栏的应用偏好（整体替换）。落后一版时以服务端当前值为准重放一次；成功返回 true。 */
  async function saveAppNav(next: AppNavPrefs): Promise<boolean> {
    await localeQueue
    if (appNavSaving.value) return false
    appNavSaving.value = true
    try {
      for (let attempt = 0; attempt < 2; attempt++) {
        try {
          apply(await setUiPrefs({ appNav: next, expectedRevision: revision.value, idempotencyKey: newKey() }), false)
          return true
        } catch (e) {
          if (!(e instanceof UiPrefsApiError) || e.code !== 'ui_prefs_conflict' || !e.current) return false
          apply(e.current, false)
        }
      }
      return false
    } finally {
      appNavSaving.value = false
    }
  }

  /** 读到账号偏好之后对一次语言：账号有值以账号为准；账号还没有就把本机当前的写上去。 */
  function reconcileLocale(view: UiPrefsView): void {
    if (view.locale === undefined) return
    if (localeDirty) {
      // 上次写回没成功：本机的选择还没落到账号里，先补写，不拿账号里的旧值覆盖它。
      if (locale.value !== view.locale) void queueLocaleWrite(locale.value)
      else localeDirty = false
      return
    }
    if (view.locale === null) {
      void queueLocaleWrite(locale.value)
      return
    }
    // 先记下「这个值来自账号」再改本机，写回的监听据此知道不用再写。
    if (view.locale !== locale.value) setLocale(view.locale)
  }

  function queueLocaleWrite(next: UiLocale): Promise<void> {
    localeQueue = localeQueue.then(() => writeLocale(next)).catch(() => {})
    return localeQueue
  }

  async function writeLocale(next: UiLocale, retried = false): Promise<void> {
    // 排队期间用户又切了：只写最后这一次，前面的不必写。
    if (next !== locale.value) return
    if (loaded.value && serverLocale.value === next) {
      localeDirty = false
      return
    }
    localeError.value = ''
    const same = pendingLocale && pendingLocale.locale === next && pendingLocale.revision === revision.value
    const key = same && pendingLocale ? pendingLocale.key : newKey()
    pendingLocale = { locale: next, revision: revision.value, key }
    try {
      const view = await setUiPrefs({ locale: next, expectedRevision: revision.value, idempotencyKey: key })
      pendingLocale = null
      localeDirty = false
      apply(view, false)
    } catch (e) {
      if (e instanceof UiPrefsApiError && e.code === 'ui_prefs_conflict' && e.current) {
        // 别处刚改过：先采用服务端当前的版本号，本次选择再按新版本写一次（只重试一次）。
        apply(e.current, false)
        pendingLocale = null
        if (!retried) return writeLocale(next, true)
        localeDirty = true
        localeError.value = 'failed'
      } else if (e instanceof UiPrefsApiError && e.code === 'ui_prefs_locale_invalid') {
        pendingLocale = null
        localeDirty = false
        localeError.value = 'invalid'
      } else {
        localeDirty = true
        localeError.value = 'failed'
      }
    }
  }

  // 用户在任何地方切了语言（顶栏、设置页）：账号读到之后才写回；值与账号一致（比如刚从账号同步下来）时什么都不写。
  watch(
    locale,
    (next) => {
      if (!loaded.value || serverLocale.value === undefined || serverLocale.value === next) return
      void queueLocaleWrite(next)
    },
    { flush: 'sync' },
  )

  function reset(): void {
    mode.value = null
    revision.value = 0
    setBy.value = ''
    focus.value = null
    focusSaving.value = false
    appNav.value = null
    appNavSaving.value = false
    loaded.value = false
    settled.value = false
    saving.value = false
    saveError.value = ''
    serverLocale.value = undefined
    localeError.value = ''
    pending = null
    pendingLocale = null
    localeQueue = Promise.resolve()
    localeDirty = false
    lastLoadAt = 0
    seenRevision = null
    seenLoaded = false
  }

  return { mode, focus, focusSaving, appNav, appNavSaving, saveAppNav, revision, setBy, loaded, settled, saving, saveError, serverLocale, localeError, needsChoice, load, refresh, choose, chooseFocus, reset }
})
