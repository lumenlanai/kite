import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { pluginsApi, type PluginView } from '../api/plugins'
import { toast, toastError } from '../composables/useToast'
import { t } from '../i18n'
import type { AppNavPrefs } from '../wire/apps'
import type { PluginFileHandler } from '../wire/plugins'
import { lt } from '../util/opsFormat'
import { useUiModeStore } from './uiMode'

// 已安装的应用（带界面的插件）：顶栏、首页落点、设置 · 插件里的「应用」分节都从这一份派生。
// 数据就是插件列表里带 app 的那些项；顶栏的显示 / 顺序 / 首页是账号偏好 appNav（与智能体同一份）。
interface AppEntry {
  installId: string
  /** 插件名，也是地址里的 /apps/{name}。 */
  name: string
  title: string
  path: string
  source: PluginView['source']
  state: PluginView['state']
  navDefault: 'shown' | 'hidden'
  needsMachine?: string
  plugin: PluginView
}

export interface AppFileHandlerEntry {
  app: AppEntry
  handler: PluginFileHandler
}

function normalizeHandlerExt(ext: string): string {
  const clean = (ext ?? '').trim().toLowerCase()
  if (!clean) return ''
  return clean.startsWith('.') ? clean : `.${clean}`
}

function entryOf(p: PluginView): AppEntry | null {
  if (!p.app || p.kind !== 'package') return null
  return {
    installId: p.installId,
    name: p.name,
    title: lt(p.displayName) || p.name,
    path: p.app.opens || `/apps/${p.name}`,
    source: p.source,
    state: p.state,
    navDefault: p.app.navDefault,
    needsMachine: p.app.needsMachine,
    plugin: p,
  }
}

export const useAppsStore = defineStore('apps', () => {
  const plugins = ref<PluginView[] | null>(null)
  const loaded = ref(false)
  /** 真正读到过列表：读失败时的空表不算。 */
  const known = ref(false)
  /** 这个账号为各扩展名选定的处理器（服务端保存，与智能体同一份）。 */
  const handlerChoices = ref<Record<string, string>>({})
  /** 本机刚改过选择时，更早发出的读取不能盖掉它。 */
  let choiceGeneration = 0
  let loadingChoices: Promise<void> | null = null
  let saving: Promise<void> = Promise.resolve()
  let loading: Promise<void> | null = null
  let queuedForce = false
  /** 每次本地更新（setPlugins / replacePlugin）都推进代际：更早发出的 load 返回时不能盖掉它。 */
  let generation = 0

  /** 读一次；返回 true 表示途中列表被本地更新过，这次结果没采用，要再读。 */
  async function fetchOnce(): Promise<boolean> {
    const mine = generation
    try {
      const list = await pluginsApi.list({ kind: 'app' })
      if (mine !== generation) return true
      plugins.value = list
      known.value = true
    } catch {
      if (mine === generation) plugins.value ??= []
    } finally {
      loaded.value = true
    }
    return false
  }

  /** 读一次插件列表；读不到也算「已读过」（顶栏不出应用、首页走默认），回到页面后再读。
   *  在途时收到强刷只排队一次后续重取；旧请求的代际落后于本地更新时不采用，
   *  再读一次取服务端最新列表（本地更新可能来自更早发出的读取）；连续落后最多重读 3 次。 */
  function load(force = false): Promise<void> {
    if (loading) {
      if (force) queuedForce = true
      return loading
    }
    if (loaded.value && !force) return Promise.resolve()
    const run = (async () => {
      let again = true
      let staleRetries = 3
      while (again) {
        queuedForce = false
        const stale = await fetchOnce()
        again = queuedForce || (stale && staleRetries-- > 0)
      }
    })()
    const owned = run.finally(() => { if (loading === owned) loading = null })
    loading = owned
    return owned
  }
  /** 打开预览时读一次选定的处理器，读到了再挑；读不到时沿用上次的。别的设备与智能体也会改，所以每次都读。 */
  function loadPreferences(): Promise<void> {
    if (loadingChoices) return loadingChoices
    const mine = choiceGeneration
    // 刚选的还没存上时先等它，否则读回来的是旧选择。
    const run = saving.then(() => pluginsApi.fileHandlerPreferences()).then(
      (list) => { if (mine === choiceGeneration) handlerChoices.value = Object.fromEntries(list.map((p) => [p.extension, p.installId])) },
      () => {},
    )
    const owned = run.finally(() => { if (loadingChoices === owned) loadingChoices = null })
    loadingChoices = owned
    return owned
  }

  /** 插件页读到新列表（安装、停用、卸载、升级）时同步过来。 */
  function setPlugins(list: PluginView[]) {
    generation++
    plugins.value = list
    loaded.value = true
    known.value = true
  }

  /** 只换其中一项（刚改过权限的应用）。 */
  function replacePlugin(p: PluginView) {
    if (!plugins.value) return
    if (!plugins.value.some((x) => x.installId === p.installId)) return
    generation++
    plugins.value = plugins.value.map((x) => (x.installId === p.installId ? p : x))
  }

  const apps = computed(() => (plugins.value ?? []).map(entryOf).filter((a): a is AppEntry => !!a))
  const byName = (name: string) => apps.value.find((a) => a.name === name)
  const byInstall = (installId: string) => apps.value.find((a) => a.installId === installId)

  /** 所有活跃应用里能打开这个扩展名的处理器（按已装顺序）。 */
  function handlersForExt(ext: string): AppFileHandlerEntry[] {
    const wanted = normalizeHandlerExt(ext)
    if (!wanted) return []
    const out: AppFileHandlerEntry[] = []
    for (const app of apps.value) {
      if (app.state !== 'active') continue
      for (const handler of app.plugin.app?.fileHandlers ?? []) {
        if (handler.extensions.some((item) => item.toLowerCase() === wanted)) out.push({ app, handler })
      }
    }
    // 与服务端同一并列规则：最新安装的在前，再按安装号。
    return out.sort((a, b) => (b.app.plugin.createdAtMs ?? 0) - (a.app.plugin.createdAtMs ?? 0) || a.app.installId.localeCompare(b.app.installId))
  }

  /** 选定的处理器优先，其次官方与内置应用，再次其他。 */
  function handlerForExt(ext: string): AppFileHandlerEntry | undefined {
    const list = handlersForExt(ext)
    const chosen = handlerChoices.value[normalizeHandlerExt(ext)]
    return list.find((item) => item.app.installId === chosen)
      ?? list.find((item) => item.app.plugin.source === 'official' || item.app.plugin.source === 'builtin')
      ?? list[0]
  }

  /** 预览顶栏切换器：记住这个扩展名手动选的处理器；没存上就退回原来的选择。 */
  function setHandlerForExt(ext: string, installId: string): Promise<void> {
    const wanted = normalizeHandlerExt(ext)
    if (!wanted || !installId) return saving
    const before = handlerChoices.value[wanted]
    choiceGeneration++
    handlerChoices.value = { ...handlerChoices.value, [wanted]: installId }
    loadingChoices = null
    saving = saving.then(() => pluginsApi.setFileHandlerPreference(installId, wanted, true)).then(() => {}, () => {
      if (handlerChoices.value[wanted] === installId) {
        const next = { ...handlerChoices.value }
        if (before) next[wanted] = before
        else delete next[wanted]
        handlerChoices.value = next
      }
      toastError(t('apps.handler.failed'))
    })
    return saving
  }

  const prefs = computed(() => useUiModeStore().appNav ?? { order: [], hidden: [], home: '' })
  /** 顶栏上按偏好排好的应用：停用的不显示；默认隐藏的要用户在偏好里点过显示（列进 order）才出现。 */
  const ordered = computed(() => {
    const p = prefs.value
    const rank = (a: AppEntry) => { const i = p.order.indexOf(a.name); return i < 0 ? p.order.length : i }
    return apps.value.map((a, i) => ({ a, i })).sort((x, y) => rank(x.a) - rank(y.a) || x.i - y.i).map((x) => x.a)
  })
  const isShown = (a: AppEntry) =>
    a.state !== 'disabled' && a.state !== 'revoked' && !prefs.value.hidden.includes(a.name) && (a.navDefault === 'shown' || prefs.value.order.includes(a.name))
  const navApps = computed(() => ordered.value.filter(isShown))
  /** 首页：偏好里指向的应用此刻装着、没停用、没被隐藏时才算；否则落默认（读时忽略，不改库）。 */
  const homeApp = computed(() => {
    const a = prefs.value.home ? byName(prefs.value.home) : undefined
    return a && isShown(a) ? a : undefined
  })

  /** 把整份顶栏偏好写回账号（与智能体同一份）；成功 / 失败各一条浮层。 */
  async function saveNav(next: AppNavPrefs): Promise<boolean> {
    const ok = await useUiModeStore().saveAppNav(next)
    if (ok) toast(t('apps.nav.saved'))
    else toastError(t('apps.nav.failed'))
    return ok
  }
  /** 单个应用显示 / 不显示后的整份偏好：显示 = 列进 order、移出 hidden；不显示 = 进 hidden（首页同时清掉）。 */
  function navWithShown(name: string, shown: boolean): AppNavPrefs {
    const p = prefs.value
    const order = p.order.includes(name) ? p.order : [...p.order, name]
    return shown
      ? { order, hidden: p.hidden.filter((n) => n !== name), home: p.home }
      : { order, hidden: p.hidden.includes(name) ? p.hidden : [...p.hidden, name], home: p.home === name ? '' : p.home }
  }
  function navWithHome(name: string): AppNavPrefs {
    const p = navWithShown(name, true)
    return { ...p, home: name }
  }

  return { plugins, loaded, known, load, saveNav, navWithShown, navWithHome, setPlugins, replacePlugin, apps, ordered, navApps, homeApp, byName, byInstall, isShown, prefs, loadPreferences, handlersForExt, handlerForExt, setHandlerForExt }
})
