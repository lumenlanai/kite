// 应用 / 插件管理视图的状态与操作：列表、两个页签、选中项、主区视图、深链与各项操作只写在这一处。
// 设置弹框的「应用」「插件」两栏与独立路由 /apps 都用它，按 mode 隔离数据与缓存。
//
// 设置内容区就是一列（v4.3 去掉了插件页自己的左栏）：列表页（「全部 | 已下载」两个页签），或某一项的详情，或某个流程
// （添加 / 安装确认 / 接入服务 / 写说明 / 登录 / 卸载与更新确认）。详情顶上是面包屑「插件 / 名称」，点「插件」回到进来前的页签；
// 流程的标题行带返回按钮；不开任何弹框，提示一律浮层（useToast），出现前后任何行、卡片的位置与高度不变。
//
// 深链（读一次就从地址栏抹掉，刷新不重复触发）：
//   ?plugin=<编号> 选中（旧 ?mcp=<服务编号> 等价）；再带 &focus=egress 直接打开该服务的编辑并定位到「从哪里访问」；
//   ?add=find（&category=ops|product|other）回到「全部」页签并滚到那一类；?tab=installed 打开「已下载」页签；?add=url 打开从地址安装（可带 &url=<地址>）；
//   &confirm=third_party 带着 &url 直接读取并到安装确认；?add=own 回到列表页；?own=service|guide 直接到接入表单；
//   ?add=install&plugin=<目录里的名字> 直接到它的安装确认（应用缺它用到的插件时来）；
//   ?open=edit|signin|upgrade|uninstall|runOn 对选中项打开对应视图。
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { lt, opsList, RISK_KEY } from '../../util/opsFormat'
import type { LocalText, OpsPolicy } from '../../wire/events'
import type { PluginDependency } from '../../wire/plugins'
import { isContentUpdate, upgradeOutcome, pluginsApi, type PluginListing, type PluginView } from '../../api/plugins'
import { useAppsStore } from '../../stores/apps'
import { clearOpsPluginCache } from '../../apps/hostOpen'
import { onAppsChanged } from '../../apps/flowRuns'
import { useSettingsUiStore } from '../../stores/settingsUi'
import type { AddCategory } from './PluginAddFlow.vue'
import type { ConfirmKind } from './PluginConfirmPane.vue'
import type { PluginAct } from './PluginDetail.vue'
import { pluginSay } from './pluginToast'
import { PLUGIN_DEEP_KEYS } from '../../router/hostQuery'
import { depQuery, type DepAct } from './dependency'
import { appsLink, pluginsLink } from './pluginsLink'
import { policyEdit, queuePolicy } from './policyQueue'
import { dropConnectWindow } from './connectWindow'
import { usePluginKey } from './usePluginKey'
import { canMoveRun, connectTodo, failureText, pluginStatus, pname, pt, siteText, unreadable, updateShort } from './pluginText'

export type HubView =
  | { v: 'detail' }
  | { v: 'add'; confirm?: 'official' | 'third_party'; listing?: PluginListing; name?: string; url?: string }
  | { v: 'service'; id?: string; focus?: 'egress' }
  | { v: 'guide'; id?: string }
  | { v: 'signin'; id: string; auto?: boolean; /** 换过值的那一把：打开保管应用的框并预选它。 */ again?: string; method?: string }
  | { v: 'confirm'; kind: ConfirmKind; id: string }

/** 「已下载」页签的分节：需要你处理的单列一节在最上，其余按形态分节。一项只进一节；停用的留在自己那一节、排在节末。 */
export type HubMode = 'app' | 'plugin'
export type HubGroup = 'need' | 'package' | 'custom_tools' | 'custom_guide'
const PLUGIN_GROUPS: HubGroup[] = ['need', 'package', 'custom_tools', 'custom_guide']
const APP_GROUPS: HubGroup[] = ['need', 'package']
function groupOf(x: PluginView): HubGroup {
  if (x.state !== 'disabled') {
    const s = pluginStatus(x)
    if (s.cls === 'bad' || s.cls === 'warn') return 'need'
  }
  return x.kind === 'package' ? 'package' : x.kind
}
/** 列表页的两个页签：全部（官方目录，已下载的也列在里面）/ 已下载（本人已有的插件包、自建服务、自建说明）。 */
export type ListTab = 'all' | 'installed'

export function usePluginsHub(opts: { mode: HubMode; initialTab?: ListTab; onSummary?: (v: { total: number; need: number } | 'error') => void; beforeLeave?: () => void; /** 保险箱里的一份在这里换过了。 */ onVault?: () => void }) {
  const mode = opts.mode
  const HUB_GROUPS = mode === 'app' ? APP_GROUPS : PLUGIN_GROUPS
  const route = useRoute()
  const router = useRouter()

  const list = ref<PluginView[] | null>(null)
  /** 列表整份读过至少一次；只拣了一两项时仍是 false（不能拿它覆盖应用缓存）。 */
  const complete = ref(false)
  const failed = ref(false)
  let changes = 0
  /** 选中的编号；空串 = 列表页。 */
  const selId = ref('')
  const sel = computed(() => list.value?.find((x) => x.installId === selId.value) ?? null)
  /** 流程开着时悄悄重读了列表：流程手里的那一项留着原样，不在背后换掉或抽走；离开流程就放下。 */
  const held = shallowRef<PluginView | null>(null)
  const byId = (id?: string) => (!id ? undefined : held.value?.installId === id ? held.value : list.value?.find((x) => x.installId === id))

  const view = ref<HubView>({ v: 'detail' })
  /** 列表页当前页签；从详情或流程回来时回到它，搜索词也保留。应用默认看目录，插件默认看已下载。 */
  const initialTab = route.query.tab === 'installed' || route.query.tab === 'all'
    ? route.query.tab : (opts.initialTab ?? (mode === 'app' ? 'all' : 'installed'))
  const tab = ref<ListTab>(initialTab)
  const viewKey = ref(0)
  function show(v: HubView) { held.value = null; view.value = v; viewKey.value++ }
  function back() { show({ v: 'detail' }) }
  let pickSeq = 0
  async function pick(id: string) {
    const mine = ++pickSeq
    if (!byId(id)) {
      if (mode === 'app') await load()
      if (mine !== pickSeq) return
      if (!byId(id) && id) {
        try {
          const p = await pluginsApi.get(id)
          if (mine !== pickSeq) return
          if (mode === 'app' ? p.app : !p.app) {
            list.value = [...(list.value ?? []).filter((x) => x.installId !== p.installId), p]
            changes++
            placed.value = { ...placed.value, [p.installId]: groupOf(p) }
          }
        } catch { return }
      }
    }
    if (mine !== pickSeq) return
    if (!byId(id)) return
    selId.value = id
    show({ v: 'detail' })
    void hydrate()
  }

  // ── 搜索 + 分组 ──
  const query = ref('')
  const matched = computed(() => {
    const q = query.value.trim().toLowerCase()
    return (list.value ?? []).filter((x) => !q || `${pname(x)} ${lt(x.description)} ${x.custom?.endpointHost ?? ''}`.toLowerCase().includes(q))
  })
  // 分组在读取列表时定下，之后启用 / 停用 / 登录等状态变化只改这一项自己的状态点与副行，不在两组之间跳、不挤动别的行；下次读取列表再归位。
  const placed = ref<Record<string, HubGroup>>({})
  // 只有「需要你处理」的事办好了（连上账号等）例外：那一项当场归到自己的节，不留在里面等下次读取。
  function settlePlaces() {
    for (const x of list.value ?? []) {
      const at = placed.value[x.installId]
      if (!at || (at === 'need' && x.state !== 'disabled')) placed.value[x.installId] = groupOf(x)
    }
  }
  const placeOf = (x: PluginView) => placed.value[x.installId] ?? groupOf(x)
  const off = (x: PluginView) => (x.state === 'disabled' ? 1 : 0)
  const groups = computed(() => HUB_GROUPS.map((g) => ({ key: g, items: matched.value.filter((x) => placeOf(x) === g).sort((a, b) => off(a) - off(b)) })).filter((g) => g.items.length))
  /** 每一节全部的项（不受搜索影响），用来定节的计数与空节。停用的排在节末。 */
  const placedGroups = computed(() => HUB_GROUPS.map((g) => ({ key: g, items: (list.value ?? []).filter((x) => placeOf(x) === g) })))
  /** 「全部」页签的分类（深链 ?add=find 与运维页「添加服务」用）。 */
  const findCat = ref<AddCategory>('all')
  const needCount = computed(() => (list.value ?? []).filter((x) => groupOf(x) === 'need').length)

  // ── 浮层提示：一次只留一条 ──
  const say = pluginSay

  const appsStore = useAppsStore()
  const settingsUi = useSettingsUiStore()
  function report() {
    if (!list.value) return
    // 只有应用页签 / 应用全页能写应用缓存；插件页签绝不覆盖它。
    if (mode === 'app' && complete.value) appsStore.setPlugins(list.value)
    opts.onSummary?.({ total: list.value.length, need: needCount.value })
  }
  /** 列表里说明只有摘要；选中一份说明时取回完整正文，只认最后一次选中的那份。 */
  let hydrating = ''
  async function hydrate() {
    const p = sel.value
    if (!p || p.kind !== 'custom_guide' || p.custom?.body) return
    hydrating = p.installId
    try {
      const full = await pluginsApi.get(p.installId)
      if (hydrating === p.installId && list.value) replace(full)
    } catch { /* 取不到就先显示摘要 */ }
  }
  let running: Promise<void> | null = null
  let pending: 'load' | 'refresh' | null = null
  /** 应用变了、还没有一次读取接手：每次读取开始时取走；这次因本地又改过而作废就放回来补读。读取途中才到的变化留给下一次。 */
  let appsStale = false
  async function fetchOnce(purpose: 'load' | 'refresh') {
    const mine = ++changes
    const stale = appsStale
    appsStale = false
    if (purpose === 'load' && !list.value) {
      failed.value = false
    }
    try {
      const next = await pluginsApi.list({ kind: mode })
      if (mine !== changes) {
        if (stale) { appsStale = true; pending ??= 'refresh' }
        return
      }
      if (purpose === 'refresh' && 'id' in view.value) held.value = byId(view.value.id) ?? null
      list.value = next
      complete.value = true
      if (purpose === 'load') placed.value = Object.fromEntries(next.map((x) => [x.installId, groupOf(x)]))
      else settlePlaces()
      report()
      void hydrate()
    } catch {
      if (mine !== changes) return
      if (purpose === 'load' && !list.value) {
        failed.value = true
        opts.onSummary?.('error')
      }
    }
  }
  /** 同一时刻只跑一次列表请求；在途时再来的强刷只挂起一次后续重取，不吞掉最新装卸。 */
  function request(purpose: 'load' | 'refresh'): Promise<void> {
    if (running) {
      if (!pending || purpose === 'load') pending = purpose
      return running
    }
    const run = (async () => {
      let next: 'load' | 'refresh' | null = purpose
      while (next) {
        pending = null
        await fetchOnce(next)
        next = pending
      }
    })()
    const owned = run.finally(() => { if (running === owned) running = null })
    running = owned
    return owned
  }
  function load() { return request('load') }
  function replace(p: PluginView) {
    if (!list.value) return
    const previous = list.value.find((x) => x.installId === p.installId)
    changes++
    if (held.value?.installId === p.installId) held.value = p
    list.value = previous ? list.value.map((x) => (x.installId === p.installId ? p : x)) : [p, ...list.value]
    settlePlaces()
    report()
    // 插件页改了被应用用着的插件（启停 / 连接 / 更新 / 策略）后，应用缓存里的依赖状态也跟着变。
    if (mode === 'plugin' && (p.usedBy?.length || previous?.usedBy?.length)) void appsStore.load(true)
  }

  /** 启停、连接、更新一个插件，会改变用到它的应用的状态：有这样的应用时悄悄重读一次列表。 */
  async function refreshApps() {
    if (list.value?.some((x) => x.dependencies?.length)) await refresh()
  }
  /** 悄悄重读列表：别处（对话里、另一台设备上）装上或卸载的也对得上。读的时候这里又改过，这一份就作废。 */
  async function refresh() {
    if (!list.value) return
    await request('refresh')
  }
  // 流程开着时不在背后换掉它手里的那一项（等授权的那一步自己会看结果）。
  const onBack = () => { if (document.visibilityState === 'visible' && view.value.v === 'detail') void refresh() }
  onMounted(() => { window.addEventListener('focus', onBack); document.addEventListener('visibilitychange', onBack) })
  onBeforeUnmount(() => { window.removeEventListener('focus', onBack); document.removeEventListener('visibilitychange', onBack) })
  // 应用在后台装好或卸载：停在应用页也当场跟上。列表还没读过时也读，「全部」里的那一项才会变成已装。
  if (mode === 'app') onBeforeUnmount(onAppsChanged(() => { appsStale = true; void request('refresh') }))
  /** 应用用到的插件那一行上的按钮：启用当场办（应用页列表里没有这项依赖，不能走 act 的按列表找），其余去那个插件自己的界面。 */
  async function onDep(d: PluginDependency, a: DepAct) {
    if (a === 'enable' && d.installId) {
      try {
        const updated = await pluginsApi.setState(d.installId, 'active')
        if (byId(updated.installId)) replace(updated)
        await load()
        say(pt('plugins.toast.enabled', { name: pname(updated) }))
      } catch (e) {
        say(failureText(e) || pt('plugins.toast.failed'), 'error')
      }
      return
    }
    router.push(pluginsLink(depQuery(d, a as Exclude<DepAct, 'enable'>), { path: route.path, query: route.query })).catch(() => {})
  }

  const key = usePluginKey({ where: () => `${selId.value} ${viewKey.value}`, replace, changed: () => opts.onVault?.(), allowAgain: (id, again) => show({ v: 'signin', id, again }) })

  // ── 详情与「已下载」各项「更多」菜单里的操作：给了 id 就对那一项做（列表里的菜单），否则对选中项 ──
  async function act(a: PluginAct, id?: string) {
    const p = id ? byId(id) : sel.value
    if (!p) return
    // 从列表项菜单进的流程（卸载、更新、登录、编辑）不改选中项：返回按钮与完成后都回到列表页。
    const name = pname(p)
    try {
      switch (a) {
        case 'disable':
        case 'enable':
          // 有应用用着它：先列出受影响的应用，确认后才停用。
          if (a === 'disable' && p.usedBy?.length) { show({ v: 'confirm', kind: 'disable', id: p.installId }); return }
          replace(await pluginsApi.setState(p.installId, a === 'enable' ? 'active' : 'disabled'))
          say(pt(a === 'enable' ? 'plugins.toast.enabled' : 'plugins.toast.disabled', { name }))
          void refreshApps()
          return
        case 'retry':
          // 重新准备：再启动一次，结果由状态自己说话。
          say(pt('plugins.toast.retrying', { name }), 'info')
          replace(await pluginsApi.setState(p.installId, 'active'))
          return
        case 'uninstall': show({ v: 'confirm', kind: 'uninstall', id: p.installId }); return
        case 'upgrade':
          if (p.upgrading) { upgrading.value = p; say(pt('plugins.toast.upgrading', { name }), 'info'); return }
          if (!p.availableVersion) {
            // 从应用那边过来更新它，手里还没有新版本：先去看一次。
            const next = await pluginsApi.checkUpdate(p)
            replace(next)
            if (!next.availableVersion) { say(pt('plugins.toast.upToDate', { name }), 'info'); return }
          }
          show({ v: 'confirm', kind: 'upgrade', id: p.installId })
          return
        case 'moveRun':
        case 'changeRunOn': if (canMoveRun(p)) show({ v: 'confirm', kind: 'runOn', id: p.installId }); return
        case 'signin': show({ v: 'signin', id: p.installId }); return
        case 'replaceKey': await key.open(p); return
        case 'updateHost':
          opts.beforeLeave?.()
          void router.push('/devices')
          return
        case 'disconnect': {
          // 断开后留在详情，状态就地变成「还没连接」；对方网站那边有没有一并取消，照实说。
          const r = await pluginsApi.disconnect(p.installId)
          key.forget(p.installId)
          replace(r.plugin ?? await pluginsApi.get(p.installId))
          const left = r.remoteRevoked === 'kept' ? 'Kept' : r.remoteRevoked === 'failed' ? 'Left' : ''
          say(siteText(`plugins.toast.disconnected${left}`, p), left ? 'info' : 'success')
          void refreshApps()
          return
        }
        case 'edit': show(p.kind === 'custom_guide' ? { v: 'guide', id: p.installId } : { v: 'service', id: p.installId }); return
        case 'checkUpdate': {
          const next = await pluginsApi.checkUpdate(p)
          replace(next)
          say(next.availableVersion ? pt('plugins.toast.checked', { name, what: updateShort(next) }) : pt('plugins.toast.upToDate', { name }), 'info')
          return
        }
        case 'refresh': {
          const next = p.kind === 'custom_tools' ? await pluginsApi.refreshService(p.installId) : p
          replace(next)
          if (unreadable(next)) say(pt('plugins.toast.refreshFailed', { name }), 'error')
          else say(pt('plugins.toast.refreshed', { name }))
          return
        }
        case 'records':
          opts.beforeLeave?.()
          void router.push({ path: '/trust', query: { section: 'audit' } })
          return
        case 'ops':
          // 「运维」应用按服务号选中这一家（?service=）。
          opts.beforeLeave?.()
          void router.push({ path: '/apps/ops', query: p.serviceId ? { service: p.serviceId } : {} })
          return
      }
    } catch (e) {
      say(failureText(e) || pt('plugins.toast.failed'), 'error')
    }
  }
  function setPolicy(policy: OpsPolicy) {
    const p = sel.value
    if (!p) return
    const edit = policyEdit(p.policy, policy)
    if (!Object.keys(edit).length) return
    clearOpsPluginCache()
    replace({ ...p, policy })
    void queuePolicy(p, edit, (now, { failed, done }) => {
      if (byId(now.installId)) replace(now)
      if (failed.length) say(pt('plugins.toast.policyFailed', { risk: opsList(failed.map((r) => pt(RISK_KEY[r]))) }), 'error')
      else if (done) { clearOpsPluginCache(); say(pt('plugins.toast.policy', { name: pname(now) })) }
    })
  }

  // ── 各视图完成后：回到详情 + 浮层 ──
  async function onSaved(id: string, name: string, toastKey: 'plugins.toast.installed' | 'plugins.toast.saved' | 'plugins.toast.added') {
    const from = `${route.fullPath} ${viewKey.value}`
    await load()
    selId.value = id
    query.value = ''
    // 要连接账号的插件：装好接着到「连接账号」，授权登录的把等着的窗口换成授权页。
    const needsConnect = (x: PluginView) => toastKey === 'plugins.toast.installed' && !!x.permissions.connect?.length && x.connection?.status === 'not_connected'
    const p = byId(id)
    // 装到了另一类（插件页装了应用，或反过来）：本页列表里没有它，单条读回类型后带去那一边。
    const other = p ? undefined : await pluginsApi.get(id).catch(() => undefined)
    if (other && !!other.app !== (mode === 'app')) {
      await appsStore.load(true)
      dropConnectWindow()
      say(pt(toastKey, { name }))
      // 等的这会儿用户已经走开，就只提示，不把人拽走。
      if (`${route.fullPath} ${viewKey.value}` !== from) return
      toList()
      const q = needsConnect(other) ? { open: 'connect' } : {}
      const here = { path: route.path, query: route.query }
      void router.push(other.app ? appsLink({ item: id, ...q }, here) : pluginsLink({ plugin: id, ...q }, here))
      return
    }
    if (p && needsConnect(p)) { show({ v: 'signin', id, auto: true }); return }
    dropConnectWindow()
    show({ v: 'detail' })
    say(pt(toastKey, { name }))
  }
  /** 回到列表页（进来前的那个页签，搜索词与滚动位置不变）。 */
  function toList() { selId.value = ''; show({ v: 'detail' }) }
  function onConfirmed(kind: ConfirmKind, p: PluginView | null, kept: LocalText[] = []) {
    const before = byId(view.value.v === 'confirm' ? view.value.id : '')
    const name = before ? pname(before) : ''
    if (kind === 'uninstall' && before) {
      // 卸载后回到列表页「已下载」。
      changes++
      list.value = (list.value ?? []).filter((x) => x.installId !== before.installId)
      clearOpsPluginCache()
      report()
      selId.value = ''
      tab.value = 'installed'
      back()
      void refreshApps()
      if (mode === 'plugin' && before.usedBy?.length) void appsStore.load(true)
      if (kept.length) say(pt('plugins.toast.uninstalledKept', { name, names: opsList(kept.map(lt)) }))
      else say(pt(before.kind === 'package' ? 'plugins.toast.uninstalled' : before.kind === 'custom_guide' ? 'plugins.toast.deleted' : 'plugins.toast.removed', { name }))
      return
    }
    if (p) replace(p)
    back()
    void refreshApps()
    if (kind === 'upgrade' && p?.upgrading && before) {
      upgrading.value = before
      say(pt('plugins.toast.upgrading', { name }), 'info')
    } else if (kind === 'upgrade' && p) say(pt(before && isContentUpdate(before) ? 'plugins.toast.upgradedContent' : 'plugins.toast.upgraded', { name, v: p.version ?? '' }))
    else if (kind === 'disable') say(pt('plugins.toast.disabled', { name }))
    else if (kind === 'runOn' && p) say(pt('plugins.toast.runOn', { name }))
  }
  /** 第三方新版本在确认时已经换了：换成最新内容；还有更新就留在确认视图让用户再看一遍，没有了就回去。 */
  function onUpdateChanged(p: PluginView) {
    replace(p)
    if (!p.availableVersion) back()
    sayChanged(p)
  }
  function sayChanged(p: PluginView) {
    const changed = isContentUpdate(p) ? 'plugins.toast.contentChanged' : 'plugins.toast.updateChanged'
    say(pt(p.availableVersion ? changed : 'plugins.toast.upToDate', { name: pname(p), v: p.availableVersion ?? '' }), 'info')
  }
  function onSignedIn(p: PluginView) {
    key.forget(p.installId)
    replace(p)
    back()
    void refreshApps()
    say(p.connection ? siteText('plugins.toast.connected', p) : pt('plugins.toast.signedIn', { name: pname(p) }))
  }

  // ── 深链 ──
  // 两个页签可能同时挂载（设置弹框用 v-show 切换）：各自只读并清理自己的深链键，
  // 免得隐藏的插件页把应用页的 ?item= 当成自己的参数抹掉（反之亦然）。
  const deepKeys = () => (mode === 'app'
    ? ['item', 'open', 'cred', 'method', ...(route.path === '/apps' ? ['tab'] : [])]
    : PLUGIN_DEEP_KEYS.filter((k) => k !== 'item'))
  /** 设置弹框里两个页签都常驻挂载：只有当前可见的页签才读深链，隐藏页签不碰不属于自己的 open/tab。 */
  function paneActive(): boolean {
    if (settingsUi.open) return settingsUi.activeTab === (mode === 'app' ? 'apps' : 'plugins')
    return mode === 'app' && route.path === '/apps'
  }
  let landSeq = 0
  async function land() {
    const DEEP = deepKeys()
    // 设置类深链先由 App.vue 确认归属（旧插件深链可能指向应用），落定后再由页签读取。
    if (settingsUi.intentPending || !paneActive()) return
    if (!DEEP.some((k) => k in route.query)) return
    const mine = ++landSeq
    const snapshot = route.fullPath
    const path = route.path
    const hash = route.hash
    const query = { ...route.query }
    const q1 = (k: string) => { const v = query[k]; return Array.isArray(v) ? String(v[0] ?? '') : typeof v === 'string' ? v : '' }
    const stale = () => mine !== landSeq || route.fullPath !== snapshot || settingsUi.intentPending || !paneActive()
    const add = q1('add')
    const own = q1('own')
    // 运维页按服务号来（?plugin=<serviceId>），插件包的编号是 installId，两种都认；应用页签用 ?item=<installId>。
    const raw = q1('plugin') || q1('mcp')
    const id = byId(raw)?.installId ?? list.value?.find((x) => x.serviceId === raw)?.installId ?? raw
    const explicit = q1('item') || (!add ? raw : '')
    if (explicit) {
      await pick(mode === 'app' ? explicit : id)
      if (stale()) return
    }
    const open = q1('open')
    if (q1('tab') === 'installed' || q1('tab') === 'all') tab.value = q1('tab') as ListTab
    if (q1('focus') === 'egress' && byId(id)?.kind === 'custom_tools') show({ v: 'service', id, focus: 'egress' })
    else if (own === 'service' || own === 'guide') show({ v: own })
    // 要装的已经装着就停在它的详情。
    else if (add === 'install' && raw) {
      const had = list.value?.find((x) => x.name === raw && x.kind === 'package')
      if (had) { await pick(had.installId); if (stale()) return }
      else show({ v: 'add', confirm: 'official', name: raw })
    } else if (add === 'find' || add === 'url' || add === 'own') {
      const c = q1('confirm')
      const cat = q1('category')
      findCat.value = cat === 'ops' || cat === 'product' || cat === 'other' ? cat : 'all'
      if (c === 'third_party' && q1('url')) show({ v: 'add', confirm: c, url: q1('url') })
      else if (add === 'url') show({ v: 'add', url: q1('url') })
      else {
        selId.value = ''
        show({ v: 'detail' })
        if (add === 'find') tab.value = 'all'
      }
    } else if (sel.value && open === 'connect') {
      // 连接卡带过来的：点名了一把就在「连接账号」里预选它；要换一把新的就原地开更换框。
      if (q1('cred') || q1('method')) show({ v: 'signin', id: sel.value.installId, again: q1('cred') || undefined, method: q1('method') || undefined })
      else void act(connectTodo(sel.value)?.act === 'replaceKey' ? 'replaceKey' : 'signin')
    } else if (sel.value && ['edit', 'signin', 'upgrade', 'uninstall', 'runOn'].includes(open)) void act(open === 'runOn' ? 'changeRunOn' : (open as PluginAct))
    if (stale()) return
    const rest = { ...query }
    for (const k of DEEP) delete rest[k]
    router.replace({ path, query: rest, hash }).catch(() => {})
  }
  /** 正在更新、页面接着看的那一项：存的是提交更新前的样子。 */
  const upgrading = ref<PluginView | null>(null)
  // 正在安装或更新的那一项好了没有推送：安装的详情开着时、更新的在列表页也一样，每隔几秒看一次，好了或没办成就地换过来。
  const installing = computed(() => (sel.value?.state === 'installing' && pluginStatus(sel.value).dot === 'running' ? sel.value.installId : byId(upgrading.value?.installId)?.installId ?? ''))
  let timer: ReturnType<typeof setInterval> | undefined
  watch(installing, (id) => {
    clearInterval(timer)
    if (!id) return
    timer = setInterval(async () => {
      try {
        const p = await pluginsApi.get(id)
        if (installing.value !== id) return
        replace(p)
        const up = upgrading.value
        if (up?.installId !== id) return
        const outcome = upgradeOutcome(up, p)
        if (outcome === 'underway') return
        upgrading.value = null
        if (outcome === 'failed') say(pt('plugins.toast.failed'), 'error')
        else if (outcome === 'changed') sayChanged(p)
      } catch { /* 这次没读到，下次再看 */ }
    }, 2000)
  })
  onBeforeUnmount(() => clearInterval(timer))
  function mount(afterLoad?: () => void) {
    onMounted(async () => {
      // 应用默认看目录：首屏只取目录一页，不拉已下载列表；插件默认看已下载：首屏只取列表。
      if (tab.value === 'installed') await load()
      afterLoad?.()
      await land()
    })
    watch(() => deepKeys().map((k) => route.query[k]), () => { void land() })
    watch(() => settingsUi.intentPending, (pending) => { if (!pending) void land() })
    watch(() => [settingsUi.open, settingsUi.activeTab] as const, ([open, active]) => {
      if (open && active === (mode === 'app' ? 'apps' : 'plugins')) void land()
    })
    watch(tab, (t) => { if (t === 'installed' && !list.value && !failed.value) void load() })
  }

  return {
    list, complete, failed, selId, sel, byId, view, viewKey, show, back, pick, toList, tab,
    query, matched, groups, placedGroups, findCat, needCount, say, load, refresh, act, onDep, setPolicy, replace, key, onSaved, onConfirmed, onUpdateChanged, onSignedIn, mount,
  }
}
