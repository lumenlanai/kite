// 插件页的状态与操作（D-PLUG v4.3 §6）：列表、两个页签、选中项、主区视图、深链与各项操作只写在这一处。
// 顶栏「插件」整页（views/PluginsView.vue）用它；设置弹框「插件」页签（settings/SettingsPlugins.vue）是给用户对照入口位置的另一个外壳，
// 用户定了入口后删掉没选中的那个外壳，本文件不动。
//
// 主区只有一列（v4.3 去掉了插件页自己的左栏）：列表页（「全部 | 已下载」两个页签），或某一项的详情，或某个流程
// （添加 / 安装确认 / 接入服务 / 写说明 / 登录 / 卸载与更新确认）。详情顶上是面包屑「插件 / 名称」，点「插件」回到进来前的页签；
// 流程的标题行带「‹ 返回」；不开任何弹框，提示一律浮层（useToast），出现前后任何行、卡片的位置与高度不变。
//
// 深链（读一次就从地址栏抹掉，刷新不重复触发）：
//   ?plugin=<编号> 选中（旧 ?mcp=<服务编号> 等价）；再带 &focus=egress 直接打开该服务的编辑并定位到「从哪里访问」；
//   ?add=find（&category=ops|product|other）回到「全部」页签并滚到那一类；?tab=installed 打开「已下载」页签；?add=url 打开从地址安装；
//   &confirm=official|third_party 直接到安装确认；?add=own 回到列表页；?own=service|guide 直接到接入表单；
//   ?open=edit|signin|upgrade|uninstall|runOn 对选中项打开对应视图。开发示例另有 ?plugins=empty 看空态。
import { computed, onMounted, ref, watch, type InjectionKey, type Ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { dismissToast, toast, useToasts } from '../../composables/useToast'
import { lt } from '../../util/opsFormat'
import type { OpsPolicy } from '../../wire/events'
import { pluginsApi, type PluginListing, type PluginView } from '../../api/plugins'
import type { AddCategory, AddTab } from './PluginAddFlow.vue'
import type { ConfirmKind } from './PluginConfirmPane.vue'
import type { PluginAct } from './PluginDetail.vue'
import { pluginStatus, pt } from './pluginText'

/** 整页外壳给流程视图的底栏挂载点（设置页签外壳用 settingsFootSlot）。 */
export const pluginPageFootSlot: InjectionKey<Ref<HTMLElement | null>> = Symbol('pluginPageFootSlot')

export type HubView =
  | { v: 'detail' }
  | { v: 'add'; tab: AddTab; confirm?: 'official' | 'third_party'; listing?: PluginListing; bare?: boolean }
  | { v: 'service'; id?: string; focus?: 'egress' }
  | { v: 'guide'; id?: string }
  | { v: 'signin'; id: string }
  | { v: 'confirm'; kind: ConfirmKind; id: string }

/** 「已下载」页签的分节：需要你处理的单列一节在最上，其余按形态分节。一项只进一节；停用的留在自己那一节、排在节末。 */
export type HubGroup = 'need' | 'package' | 'custom_tools' | 'custom_guide'
export const HUB_GROUPS: HubGroup[] = ['need', 'package', 'custom_tools', 'custom_guide']
export function groupOf(x: PluginView): HubGroup {
  if (x.state !== 'disabled') {
    const s = pluginStatus(x)
    if (s.cls === 'bad' || s.cls === 'warn') return 'need'
  }
  return x.kind
}
/** 列表页的两个页签：全部（官方目录，已下载的也列在里面）/ 已下载（本人已有的插件包、自建服务、自建说明）。 */
export type ListTab = 'all' | 'installed'

export function usePluginsHub(opts: { onSummary?: (v: { total: number; need: number } | 'error') => void; beforeLeave?: () => void; keepSelection?: boolean } = {}) {
  const route = useRoute()
  const router = useRouter()

  const list = ref<PluginView[] | null>(null)
  const failed = ref(false)
  /** 选中的编号；空串 = 列表页（整页外壳才有列表页，设置页签外壳总是选第一项）。 */
  const selId = ref('')
  const sel = computed(() => list.value?.find((x) => x.installId === selId.value) ?? null)
  const byId = (id?: string) => (id ? list.value?.find((x) => x.installId === id) : undefined)

  const view = ref<HubView>({ v: 'detail' })
  /** 列表页当前页签；从详情或流程回来时回到它，搜索词也保留。 */
  const tab = ref<ListTab>('all')
  const viewKey = ref(0)
  /** 窄宽度单栏时：右侧（详情或流程）是否盖住列表。 */
  const mainOpen = ref(false)
  function show(v: HubView) { view.value = v; viewKey.value++; mainOpen.value = true }
  function back() { show({ v: 'detail' }); mainOpen.value = !!sel.value }
  function pick(id: string) { selId.value = id; show({ v: 'detail' }) }
  function narrowBack() { mainOpen.value = false; view.value = { v: 'detail' } }

  // ── 搜索 + 分组 ──
  const query = ref('')
  const matched = computed(() => {
    const q = query.value.trim().toLowerCase()
    return (list.value ?? []).filter((x) => !q || `${lt(x.name)} ${lt(x.description)} ${x.custom?.endpointHost ?? ''}`.toLowerCase().includes(q))
  })
  // 分组在读取列表时定下，之后启用 / 停用 / 登录等状态变化只改这一项自己的状态点与副行，不在两组之间跳、不挤动别的行；下次读取列表再归位。
  const placed = ref<Record<string, HubGroup>>({})
  const placeOf = (x: PluginView) => placed.value[x.installId] ?? groupOf(x)
  const off = (x: PluginView) => (x.state === 'disabled' ? 1 : 0)
  const groups = computed(() => HUB_GROUPS.map((g) => ({ key: g, items: matched.value.filter((x) => placeOf(x) === g).sort((a, b) => off(a) - off(b)) })).filter((g) => g.items.length))
  /** 每一节全部的项（不受搜索影响），用来定节的计数与空节。停用的排在节末。 */
  const placedGroups = computed(() => HUB_GROUPS.map((g) => ({ key: g, items: (list.value ?? []).filter((x) => placeOf(x) === g) })))
  /** 「全部」页签的分类与「滚到那一类」的信号（深链 ?add=find 与运维页「添加服务」用）。 */
  const findCat = ref<AddCategory>('all')
  const findFocus = ref(0)
  const needCount = computed(() => (list.value ?? []).filter((x) => groupOf(x) === 'need').length)

  // ── 浮层提示：一次只留一条 ──
  const toasts = useToasts().items
  function say(msg: string, kind: 'info' | 'success' | 'error' = 'success') {
    for (const it of [...toasts.value]) dismissToast(it.id)
    toast(msg, kind === 'error' ? 5000 : 3500, kind)
  }

  function report() {
    if (list.value) opts.onSummary?.({ total: list.value.length, need: needCount.value })
  }
  async function load() {
    failed.value = false
    try {
      list.value = await pluginsApi.list()
      placed.value = Object.fromEntries(list.value.map((x) => [x.installId, groupOf(x)]))
      report()
    } catch {
      failed.value = true
      opts.onSummary?.('error')
    }
  }
  function replace(p: PluginView) {
    if (!list.value) return
    list.value = list.value.some((x) => x.installId === p.installId) ? list.value.map((x) => (x.installId === p.installId ? p : x)) : [p, ...list.value]
    report()
  }

  // ── 详情与「已下载」各项「更多」菜单里的操作：给了 id 就对那一项做（列表里的菜单），否则对选中项 ──
  async function act(a: PluginAct, id?: string) {
    const p = id ? byId(id) : sel.value
    if (!p) return
    // 从列表项菜单进的流程（卸载、更新、登录、编辑）不改选中项：「‹ 返回」与完成后都回到列表页。
    const name = lt(p.name)
    try {
      switch (a) {
        case 'enable':
        case 'disable':
          replace(await pluginsApi.setState(p.installId, a === 'enable' ? 'active' : 'disabled'))
          say(pt(a === 'enable' ? 'plugins.toast.enabled' : 'plugins.toast.disabled', { name }))
          return
        case 'uninstall': show({ v: 'confirm', kind: 'uninstall', id: p.installId }); return
        case 'upgrade': show({ v: 'confirm', kind: 'upgrade', id: p.installId }); return
        case 'changeRunOn': show({ v: 'confirm', kind: 'runOn', id: p.installId }); return
        case 'signin': show({ v: 'signin', id: p.installId }); return
        case 'edit': show(p.kind === 'custom_guide' ? { v: 'guide', id: p.installId } : { v: 'service', id: p.installId }); return
        case 'checkUpdate': say(pt('plugins.toast.upToDate', { name }), 'info'); return
        case 'refresh':
          if (p.unreachable) say(pt('plugins.toast.refreshFailed', { name }), 'error')
          else say(pt('plugins.toast.refreshed', { name }))
          return
        case 'records':
          opts.beforeLeave?.()
          void router.push({ path: '/trust', query: { section: 'audit' } })
          return
      }
    } catch {
      say(pt('plugins.toast.failed'), 'error')
    }
  }
  async function setPolicy(policy: OpsPolicy) {
    const p = sel.value
    if (!p) return
    replace({ ...p, policy })
    try {
      replace(await pluginsApi.setPolicy(p.installId, policy))
      say(pt('plugins.toast.policy', { name: lt(p.name) }))
    } catch {
      replace(p)
      say(pt('plugins.toast.failed'), 'error')
    }
  }

  // ── 各视图完成后：回到详情 + 浮层 ──
  async function onSaved(id: string, name: string, toastKey: 'plugins.toast.installed' | 'plugins.toast.saved' | 'plugins.toast.added') {
    await load()
    selId.value = id
    query.value = ''
    show({ v: 'detail' })
    say(pt(toastKey, { name }))
  }
  /** 回到列表页（进来前的那个页签，搜索词与滚动位置不变）。 */
  function toList() { selId.value = ''; show({ v: 'detail' }) }
  /** 卸载后：整页回到列表页「已下载」；设置页签外壳（对照用，K-FE 删）选同组的下一项。 */
  function nextAfter(id: string): string {
    const flat = groups.value.flatMap((g) => g.items.map((x) => x.installId))
    const i = flat.indexOf(id)
    return flat[i + 1] ?? flat[i - 1] ?? ''
  }
  function onConfirmed(kind: ConfirmKind, p: PluginView | null) {
    const before = byId(view.value.v === 'confirm' ? view.value.id : '')
    const name = before ? lt(before.name) : ''
    if (kind === 'uninstall' && before) {
      const next = opts.keepSelection ? nextAfter(before.installId) : ''
      list.value = (list.value ?? []).filter((x) => x.installId !== before.installId)
      report()
      selId.value = next
      if (!next) tab.value = 'installed'
      back()
      say(pt(before.kind === 'package' ? 'plugins.toast.uninstalled' : before.kind === 'custom_guide' ? 'plugins.toast.deleted' : 'plugins.toast.removed', { name }))
      return
    }
    if (p) replace(p)
    back()
    if (kind === 'upgrade' && p) say(pt('plugins.toast.upgraded', { name, v: p.version ?? '' }))
    else if (kind === 'runOn' && p) say(pt('plugins.toast.runOn', { name }))
  }
  function onSignedIn(p: PluginView) {
    replace(p)
    back()
    say(pt('plugins.toast.signedIn', { name: lt(p.name) }))
  }

  // ── 深链 ──
  const DEEP = ['plugin', 'mcp', 'focus', 'add', 'category', 'confirm', 'own', 'open', 'tab'] as const
  const q1 = (k: string) => { const v = route.query[k]; return Array.isArray(v) ? String(v[0] ?? '') : typeof v === 'string' ? v : '' }
  function land() {
    if (!DEEP.some((k) => k in route.query)) return
    const id = q1('plugin') || q1('mcp')
    if (id && byId(id)) pick(id)
    const add = q1('add')
    const own = q1('own')
    const open = q1('open')
    if (q1('tab') === 'installed' || q1('tab') === 'all') tab.value = q1('tab') as ListTab
    if (q1('focus') === 'egress' && byId(id)?.kind === 'custom_tools') show({ v: 'service', id, focus: 'egress' })
    else if (own === 'service' || own === 'guide') show({ v: own })
    else if (add === 'find' || add === 'url' || add === 'own') {
      const c = q1('confirm')
      const cat = q1('category')
      findCat.value = cat === 'ops' || cat === 'product' || cat === 'other' ? cat : 'all'
      if (c === 'official' || c === 'third_party') show({ v: 'add', tab: 'url', confirm: c, bare: true })
      else if (add === 'url') show({ v: 'add', tab: 'url', bare: true })
      else {
        selId.value = ''
        show({ v: 'detail' })
        if (add === 'find') { tab.value = 'all'; findFocus.value++ }
      }
    } else if (sel.value && ['edit', 'signin', 'upgrade', 'uninstall', 'runOn'].includes(open)) void act(open === 'runOn' ? 'changeRunOn' : (open as PluginAct))
    const rest = { ...route.query }
    for (const k of DEEP) delete rest[k]
    router.replace({ path: route.path, query: rest, hash: route.hash }).catch(() => {})
  }
  function mount(afterLoad?: () => void) {
    onMounted(async () => {
      await load()
      afterLoad?.()
      land()
    })
    watch(() => DEEP.map((k) => route.query[k]), () => { if (list.value) land() })
  }

  return {
    list, failed, selId, sel, byId, view, viewKey, mainOpen, show, back, pick, narrowBack, toList, tab,
    query, matched, groups, placedGroups, findCat, findFocus, needCount, say, load, act, setPolicy, onSaved, onConfirmed, onSignedIn, mount,
  }
}
