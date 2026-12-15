<script setup lang="ts">
// 设置 · 插件：智能体能力的唯一管理入口（D-PLUG §6）。插件包、自建 · 服务（原「MCP 服务」）、自建 · 说明（原「Skills」）都在这里。
//
// 页签内两栏：左栏 = 搜索 + 筛选（全部 / 运维 / 自建 / 已停用，带计数）+ 列表；右栏 = 选中那一项的详情。
// 设置本身已经是一层弹框，所以添加、安装确认、接入表单、编辑说明、登录、卸载与更新确认**都不再叠弹框**：
// 一律把右栏换成对应视图，标题行带「‹ 返回」，主操作进设置弹框底栏（一行一个主按钮，「关闭」固定在最右）。
// 左栏始终在，换视图时列表与选中项不动。窄宽度（容器 < 640px）收成单栏：列表 ↔ 右栏视图，右栏顶上给「‹ 全部插件」。
// 结果提示一律浮层（useToast），出现前后任何行、卡片的位置与高度不变。
//
// 深链（设置弹框由 ?settings=plugins 打开后由本页签读取并抹掉）：
//   ?plugin=<编号> 选中（旧 ?mcp=<服务编号> 等价）；再带 &focus=egress 直接打开该服务的编辑并定位到「从哪里访问」；
//   ?add=find|url|own（&category=ops，&confirm=official|third_party）打开添加；?own=service|guide 直接到接入表单；
//   ?open=edit|signin|upgrade|uninstall|runOn 对选中项打开对应视图。开发示例另有 ?plugins=empty 看空态。
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { dismissToast, toast, useToasts } from '../../composables/useToast'
import { lt } from '../../util/opsFormat'
import type { OpsPolicy } from '../../wire/events'
import { pluginsApi, type PluginView } from '../../api/plugins'
import { useSettingsUiStore } from '../../stores/settingsUi'
import PluginAddFlow, { type AddCategory, type AddTab } from '../plugins/PluginAddFlow.vue'
import PluginConfirmPane, { type ConfirmKind } from '../plugins/PluginConfirmPane.vue'
import PluginDetail, { type PluginAct } from '../plugins/PluginDetail.vue'
import PluginGuideDetail from '../plugins/PluginGuideDetail.vue'
import PluginGuideForm from '../plugins/PluginGuideForm.vue'
import PluginServiceForm from '../plugins/PluginServiceForm.vue'
import PluginSignIn from '../plugins/PluginSignIn.vue'
import { pluginStatus, pt, railMeta } from '../plugins/pluginText'

const emit = defineEmits<{ summary: [v: { total: number; need: number } | 'error'] }>()
const route = useRoute()
const router = useRouter()
const ui = useSettingsUiStore()

const list = ref<PluginView[] | null>(null)
const failed = ref(false)
const selId = ref('')
const sel = computed(() => list.value?.find((x) => x.installId === selId.value) ?? null)

// ── 右栏视图：详情，或换成某个流程；返回一律回到详情 ──
type View =
  | { v: 'detail' }
  | { v: 'add'; tab: AddTab; category: AddCategory; confirm?: 'official' | 'third_party' }
  | { v: 'service'; id?: string; focus?: 'egress' }
  | { v: 'guide'; id?: string }
  | { v: 'signin'; id: string }
  | { v: 'confirm'; kind: ConfirmKind; id: string }
const view = ref<View>({ v: 'detail' })
const viewKey = ref(0)
function show(v: View) { view.value = v; viewKey.value++; mainOpen.value = true }
function back() { show({ v: 'detail' }); mainOpen.value = !!sel.value && narrowPicked.value }
const byId = (id?: string) => (id ? list.value?.find((x) => x.installId === id) : undefined)

// ── 左栏：搜索 + 筛选 + 列表 ──
type Filter = 'all' | 'ops' | 'custom' | 'off'
const FILTERS: Filter[] = ['all', 'ops', 'custom', 'off']
const filter = ref<Filter>('all')
const query = ref('')
const inFilter = (x: PluginView, f: Filter) =>
  f === 'all' ? true : f === 'off' ? x.state === 'disabled' : f === 'custom' ? x.kind !== 'package' : x.kind === 'package' && x.category === 'ops'
const count = (f: Filter) => (list.value ?? []).filter((x) => inFilter(x, f)).length
/** 排序：需要你处理的在前，其次插件包、自建服务、自建说明，停用的沉底；同组保持原顺序。 */
const rank = (x: PluginView) => {
  const s = pluginStatus(x)
  if (x.state === 'disabled') return 9
  if (s.cls === 'bad' || s.cls === 'warn') return 0
  return x.kind === 'package' ? 1 : x.kind === 'custom_tools' ? 2 : 3
}
const shown = computed(() => {
  const q = query.value.trim().toLowerCase()
  return (list.value ?? [])
    .map((x, i) => ({ x, i }))
    .filter(({ x }) => inFilter(x, filter.value) && (!q || `${lt(x.name)} ${lt(x.description)}`.toLowerCase().includes(q)))
    .sort((a, b) => rank(a.x) - rank(b.x) || a.i - b.i)
    .map(({ x }) => x)
})
const iconOf = (p: PluginView) => (p.kind === 'custom_guide' ? '/icons/wb/doc.svg' : p.kind === 'custom_tools' ? '/icons/wb/plug-own.svg' : '/icons/wb/plugin.svg')

// 窄宽度单栏：点了列表里的一项（或进了某个流程）才显示右栏。
const mainOpen = ref(false)
const narrowPicked = ref(false)
function pick(id: string) {
  selId.value = id
  narrowPicked.value = true
  show({ v: 'detail' })
}
function narrowBack() { mainOpen.value = false; narrowPicked.value = false; view.value = { v: 'detail' } }

// ── 浮层提示：一次只留一条 ──
const toasts = useToasts().items
function say(msg: string, kind: 'info' | 'success' | 'error' = 'success') {
  for (const it of [...toasts.value]) dismissToast(it.id)
  toast(msg, kind === 'error' ? 5000 : 3500, kind)
}

function report() {
  if (!list.value) return
  emit('summary', { total: list.value.length, need: list.value.filter((x) => ['warn', 'bad'].includes(pluginStatus(x).cls) && x.state !== 'disabled').length })
}
async function load() {
  failed.value = false
  try {
    list.value = await pluginsApi.list()
    if (!sel.value) selId.value = shown.value[0]?.installId ?? ''
    report()
  } catch {
    failed.value = true
    emit('summary', 'error')
  }
}
function replace(p: PluginView) {
  if (!list.value) return
  list.value = list.value.some((x) => x.installId === p.installId) ? list.value.map((x) => (x.installId === p.installId ? p : x)) : [p, ...list.value]
  report()
}

// ── 详情里的操作 ──
async function act(a: PluginAct) {
  const p = sel.value
  if (!p) return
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
        ui.close()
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
  filter.value = 'all'
  narrowPicked.value = true
  show({ v: 'detail' })
  say(pt(toastKey, { name }))
}
function onConfirmed(kind: ConfirmKind, p: PluginView | null) {
  const before = byId(view.value.v === 'confirm' ? view.value.id : '')
  const name = before ? lt(before.name) : ''
  if (kind === 'uninstall' && before) {
    list.value = (list.value ?? []).filter((x) => x.installId !== before.installId)
    report()
    selId.value = shown.value[0]?.installId ?? ''
    narrowPicked.value = false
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

const empty = computed(() => !!list.value && list.value.length === 0 && view.value.v === 'detail')
const emptyLines = computed(() => { const x = pt('plugins.empty'); const i = x.search(/[。.]\s*/); return i < 0 ? [x] : [x.slice(0, i + 1), x.slice(i + 1).trim()] })

// ── 深链：读一次就从地址栏抹掉，刷新不重复 ──
const DEEP = ['plugin', 'mcp', 'focus', 'add', 'category', 'confirm', 'own', 'open'] as const
const q1 = (k: string) => { const v = route.query[k]; return Array.isArray(v) ? String(v[0] ?? '') : typeof v === 'string' ? v : '' }
function land() {
  if (!DEEP.some((k) => k in route.query)) return
  const id = q1('plugin') || q1('mcp')
  if (id && byId(id)) { selId.value = id; narrowPicked.value = true; show({ v: 'detail' }) }
  const add = q1('add')
  const own = q1('own')
  const open = q1('open')
  if (q1('focus') === 'egress' && byId(id)?.kind === 'custom_tools') show({ v: 'service', id, focus: 'egress' })
  else if (own === 'service' || own === 'guide') show({ v: own })
  else if (add === 'find' || add === 'url' || add === 'own') {
    const c = q1('confirm')
    show({ v: 'add', tab: add, category: q1('category') === 'ops' ? 'ops' : 'all', confirm: c === 'official' || c === 'third_party' ? c : undefined })
  } else if (sel.value && ['edit', 'signin', 'upgrade', 'uninstall', 'runOn'].includes(open)) void act(open === 'runOn' ? 'changeRunOn' : (open as PluginAct))
  const rest = { ...route.query }
  for (const k of DEEP) delete rest[k]
  router.replace({ path: route.path, query: rest, hash: route.hash }).catch(() => {})
}
onMounted(async () => {
  await load()
  land()
})
watch(() => DEEP.map((k) => route.query[k]), () => { if (list.value) land() })
</script>

<template>
  <div class="sp" data-testid="settings-plugins" :class="{ 'main-open': mainOpen }">
    <section class="sp-intro">
      <div class="sp-titlebar">
        <h3>{{ pt('plugins.nav') }}</h3>
        <!-- 次要按钮样式：主按钮留给右栏当前视图，任一时刻整页只有一个主按钮（空态时空态里那个是唯一的主按钮）。 -->
        <button v-if="list?.length" type="button" class="wb-btn sp-add" :aria-pressed="view.v === 'add'" data-testid="plugins-add" @click="show({ v: 'add', tab: 'find', category: 'all' })"><span class="sp-plus" aria-hidden="true">+</span>{{ pt('plugins.add') }}</button>
      </div>
      <p>{{ pt('plugins.intro') }}</p>
    </section>

    <div v-if="!list && !failed" class="sp-skel" aria-busy="true" :aria-label="pt('plugins.loading')"><span v-for="i in 4" :key="i" class="sp-skel-row" /></div>
    <div v-else-if="failed" class="sp-fail" role="alert" data-testid="plugins-load-failed">
      <span>{{ pt('plugins.loadFailed') }}</span>
      <button type="button" class="wb-btn" @click="load">{{ pt('plugins.retry') }}</button>
    </div>

    <!-- 空态：替换两栏本身（不是插入的提示） -->
    <div v-else-if="empty" class="sp-empty" data-testid="plugins-empty">
      <span class="sp-empty-ico" style="--src: url(/icons/wb/plugin.svg)" aria-hidden="true"></span>
      <p><span v-for="(l, i) in emptyLines" :key="i" class="sp-line">{{ l }}</span></p>
      <button type="button" class="wb-btn primary" @click="show({ v: 'add', tab: 'find', category: 'all' })">{{ pt('plugins.add') }}</button>
    </div>

    <div v-else class="sp-cols">
      <aside class="sp-side" :aria-label="pt('plugins.listLabel')">
        <label class="sp-search"><span class="wb-ico" style="--src: url(/icons/wb/search.svg)" aria-hidden="true"></span><input v-model="query" type="search" :placeholder="pt('plugins.search')" :aria-label="pt('plugins.search')" data-testid="plugins-search" /></label>
        <div class="sp-chips" role="group" :aria-label="pt('plugins.filter.label')">
          <button v-for="f in FILTERS" :key="f" type="button" class="sp-chip" :aria-pressed="filter === f" :data-testid="`plugins-filter-${f}`" @click="filter = f">{{ pt(`plugins.filter.${f}`) }} {{ count(f) }}</button>
        </div>
        <ul class="sp-list" data-testid="plugins-list">
          <li v-for="x in shown" :key="x.installId">
            <button type="button" class="sp-item" :class="{ on: selId === x.installId }" :aria-current="selId === x.installId ? 'true' : undefined" :data-testid="`plugins-item-${x.installId}`" @click="pick(x.installId)">
              <span class="sp-ico" :style="{ '--src': `url(${iconOf(x)})` }" aria-hidden="true"></span>
              <span class="sp-txt">
                <span class="sp-name"><b>{{ lt(x.name) }}</b><span v-if="pluginStatus(x).cls !== 'ok'" class="wb-tag sp-tag" :class="pluginStatus(x).cls">{{ pluginStatus(x).text }}</span></span>
                <span class="sp-meta">{{ railMeta(x) }}</span>
              </span>
            </button>
          </li>
          <li v-if="!shown.length" class="sp-none">{{ pt('plugins.noMatch') }}</li>
        </ul>
      </aside>

      <section class="sp-main" data-testid="plugins-main" :data-view="view.v">
        <button type="button" class="sp-narrow-back" @click="narrowBack"><span aria-hidden="true">‹</span>{{ pt('plugins.all') }}</button>
        <PluginAddFlow
          v-if="view.v === 'add'" :key="`a${viewKey}`" :tab="view.tab" :category="view.category" :confirm="view.confirm"
          @back="back" @installed="(id, name) => onSaved(id, name, 'plugins.toast.installed')" @own="(w) => show({ v: w })"
        />
        <PluginServiceForm
          v-else-if="view.v === 'service'" :key="`s${viewKey}`" :plugin="byId(view.id)" :focus="view.focus"
          @back="back" @saved="(id, name) => onSaved(id, name, view.v === 'service' && view.id ? 'plugins.toast.saved' : 'plugins.toast.added')"
        />
        <PluginGuideForm
          v-else-if="view.v === 'guide'" :key="`g${viewKey}`" :plugin="byId(view.id)"
          @back="back" @saved="(id, name) => onSaved(id, name, view.v === 'guide' && view.id ? 'plugins.toast.saved' : 'plugins.toast.added')"
        />
        <PluginSignIn v-else-if="view.v === 'signin' && byId(view.id)" :key="`i${viewKey}`" :plugin="byId(view.id)!" @back="back" @done="onSignedIn" />
        <PluginConfirmPane v-else-if="view.v === 'confirm' && byId(view.id)" :key="`c${viewKey}`" :kind="view.kind" :plugin="byId(view.id)!" @back="back" @done="onConfirmed" />
        <template v-else-if="sel">
          <PluginGuideDetail v-if="sel.kind === 'custom_guide'" :key="`dg${sel.installId}`" :plugin="sel" @act="act" />
          <PluginDetail v-else :key="`d${sel.installId}`" :plugin="sel" @act="act" @policy="setPolicy" @card="(l) => say(pt('plugins.toast.cardAction', { action: l }), 'info')" />
        </template>
        <p v-else class="sp-pick">{{ pt('plugins.pickOne') }}</p>
      </section>
    </div>
  </div>
</template>

<style scoped>
/* 占满设置弹框右侧内容区的高度：两栏各自滚动，标题行不动。 */
.sp { display: flex; flex-direction: column; gap: 12px; height: 100%; min-height: 0; min-width: 0; container-type: inline-size; }
.sp-intro { flex: none; }
/* 标题行与说明：与设置 · 守则（.sr-titlebar / .sr-intro）同一种 */
.sp-titlebar { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 4px; }
.sp-intro h3 { margin: 0; color: var(--ink); font-size: 15px; }
.sp-add { display: inline-flex; align-items: center; gap: 4px; }
.sp-add[aria-pressed='true'] { border-color: var(--azure); color: var(--azure-ink); background: var(--azure-wash); }
.sp-plus { font-size: 15px; line-height: 1; }
.sp-intro p { margin: 0; color: var(--ink-2); font-size: 13px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.sp-skel { display: grid; gap: 8px; max-width: 300px; }
.sp-skel-row { height: 46px; border-radius: 8px; background: linear-gradient(90deg, var(--paper-2), var(--line-2), var(--paper-2)); background-size: 200% 100%; animation: sp-shimmer 1.4s ease-in-out infinite; }
@keyframes sp-shimmer { from { background-position: 100% 0; } to { background-position: -100% 0; } }
@media (prefers-reduced-motion: reduce) { .sp-skel-row { animation: none; } }
.sp-fail { display: flex; align-items: center; gap: 10px; color: var(--ink-2); font-size: 13px; }

.sp-empty { flex: 1; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 12px; min-height: 280px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); color: var(--ink-2); font-size: 13px; text-align: center; }
.sp-empty p { max-width: 24em; margin: 0; line-height: 1.7; line-break: strict; text-wrap: pretty; }
.sp-line { display: block; }
.sp-empty-ico { width: 40px; height: 40px; background: var(--azure); opacity: .8; -webkit-mask: var(--src) center/contain no-repeat; mask: var(--src) center/contain no-repeat; }

.sp-cols { flex: 1 1 auto; min-height: 0; display: grid; grid-template-columns: 280px minmax(0, 1fr); gap: 14px; }
.sp-side { display: flex; flex-direction: column; gap: 10px; min-height: 0; }
.sp-search { flex: none; display: flex; align-items: center; gap: 8px; height: 32px; padding: 0 10px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); color: var(--ink-faint); box-sizing: border-box; }
.sp-search:focus-within { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.sp-search input { flex: 1; min-width: 0; border: 0; outline: 0; background: none; font: inherit; font-size: 13px; color: var(--ink); }
/* 筛选胶囊：与设置 · 守则的场景筛选（.sr-chip）同一种 */
.sp-chips { flex: none; display: flex; flex-wrap: wrap; gap: 6px; }
.sp-chip { padding: 3px 10px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper); color: var(--ink-2); font: inherit; font-size: 12px; white-space: nowrap; cursor: pointer; font-variant-numeric: tabular-nums; transition: border-color .15s ease, background-color .15s ease; }
.sp-chip:hover { border-color: var(--azure-soft); }
.sp-chip[aria-pressed='true'] { border-color: var(--azure); background: var(--azure-wash); color: var(--azure-ink); }
.sp-chip:focus-visible, .sp-item:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
/* 列表：外框与设置 · 守则的列表（.sr-list）同一种；选中态与设置左导航（.sd-nav-item.on）同一种淡蓝底 */
.sp-list { flex: 1 1 auto; min-height: 0; overflow-y: auto; margin: 0; padding: 4px; list-style: none; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); }
.sp-item { display: flex; align-items: flex-start; gap: 10px; width: 100%; padding: 8px 10px; border: 0; border-radius: 8px; background: none; font: inherit; color: var(--ink); text-align: left; cursor: pointer; }
.sp-item:hover { background: var(--paper-3); }
.sp-item.on { background: var(--azure-wash); }
.sp-ico { flex: none; width: 15px; height: 15px; margin-top: 2px; background: var(--ink-2); -webkit-mask: var(--src) center/contain no-repeat; mask: var(--src) center/contain no-repeat; }
.sp-item.on .sp-ico { background: var(--azure-strong); }
.sp-txt { display: flex; flex-direction: column; gap: 2px; min-width: 0; flex: 1; }
.sp-name { display: flex; align-items: center; gap: 6px; min-width: 0; }
.sp-name b { flex: 1; min-width: 0; font-size: 13px; font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sp-item.on .sp-name b { color: var(--azure-strong); }
.sp-tag { flex: none; font-size: 11px; padding: 0 7px; }
.sp-meta { font-size: 12px; color: var(--ink-faint); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sp-none { padding: 18px 8px; color: var(--ink-faint); font-size: 12.5px; text-align: center; }

/* 右栏：一张卡，自己滚动；标题行在卡内 */
.sp-main { min-height: 0; overflow-y: auto; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); }
.sp-pick { margin: 40px 0; text-align: center; color: var(--ink-faint); font-size: 13px; }
.sp-narrow-back { display: none; }

/* 窄宽度：单栏。列表 ↔ 右栏视图 */
@container (max-width: 640px) {
  .sp-cols { grid-template-columns: minmax(0, 1fr); }
  .sp:not(.main-open) .sp-main { display: none; }
  .sp.main-open .sp-side { display: none; }
  .sp-narrow-back { display: inline-flex; align-items: center; gap: 4px; margin: 10px 12px 0; padding: 2px 8px 2px 4px; border: 0; border-radius: 7px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; cursor: pointer; }
  .sp-narrow-back:hover { background: var(--paper-3); }
}
</style>
