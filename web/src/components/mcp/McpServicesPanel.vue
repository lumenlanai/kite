<script setup lang="ts">
// 「MCP / Skills」页里的「MCP 服务」区块（MCS-UX 改版）。
// 成员来这里只做三件事：看哪些服务要自己动手、动手（绑定账号 / 修改设置）、登记自己的服务。所以：
//   · 每个服务只落进三类之一——需要你处理 / 可以使用 / 用不了（mcpLabels.rowState），按这个顺序分组，「用不了」默认收起；
//   · 行内最多一个主动作，同一类事情同一个词（「绑定账号」「修改设置」）；原因只写一句在副行；
//   · 来源只给组织 / 团队条目打标签（我登记的不打）；工具、登录方式、地址等收进点开后的详情；
//   · 服务多了（≥ 8）才出搜索与来源筛选；区块内分页（每页 20 行），不另出滚动条；
//   · 「调用上限」是部署管理员偶尔用的设置，放在区块底部一行，不和「登记服务」并排。
// 所有操作结果走顶部浮层；任何行、分组、区块的位置与高度不因提示出现或消失而变。
import { computed, getCurrentInstance, nextTick, ref, watch } from 'vue'
import { t } from '../../i18n'
import { toast, toastError } from '../../composables/useToast'
import { mcpApi, mcpErrorText } from '../../api/mcpServicesApi'
import type { MCPLimitsView, MCPServiceView } from '../../api/mcpServices'
import { useMcpServicesStore } from '../../stores/mcpServices'
import { useWebCapsStore } from '../../stores/webCaps'
import { useSettingsUiStore } from '../../stores/settingsUi'
import { RISK_KEY } from '../../util/opsFormat'
import { OPS_PATH } from '../ops/opsEntry'
import { agoText } from '../../util/agoText'
import AnchoredPopover from '../AnchoredPopover.vue'
import ConfirmDialog from '../ConfirmDialog.vue'
import CursorPageNav from '../CursorPageNav.vue'
import PopupMenu, { type PopupMenuItem } from '../PopupMenu.vue'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import PhraseText from '../PhraseText.vue'
import './mcpSurface.css'
import McpBindDialog from './McpBindDialog.vue'
import McpLimitsDialog from './McpLimitsDialog.vue'
import McpServiceDialog, { type ScopeOption } from './McpServiceDialog.vue'
import { bySourceThenName, layerKey, ROW_CLASS_ORDER, rowState, SOURCE_KEY, TOOL_MINE_KEY, toolTone, type RowClass, type RowState, type SettingsFocus } from './mcpLabels'
import { timeText } from './mcpLabels'

const props = withDefaults(defineProps<{
  /** 深链 `?mcp=<服务 id>`：数据到了就展开所在组、翻到所在页、滚到那一行并展开详情；主动作是「绑定账号」的同时打开绑定弹框。 */
  focusId?: string
  focusEgress?: boolean
  /** 团队版可登记的归属（组织 / 某团队）；个人版不给，只能登记在我名下。 */
  scopeOptions?: ScopeOption[]
}>(), { focusId: '', scopeOptions: undefined })
const emit = defineEmits<{ focused: [] }>()

const PAGE = 20
/** 服务达到这个数才出搜索与筛选；少的时候一眼就能看完，不要工具条。 */
const TOOLBAR_AT = 8
const store = useMcpServicesStore()
store.ensure()
const caps = useWebCapsStore()
const settingsUi = useSettingsUiStore()
void caps.load()
// 「在运维里看」：路由跳转（面板放在没有路由的环境里时什么都不做）。
const appRouter = getCurrentInstance()?.appContext.config.globalProperties.$router
function openOps() {
  void appRouter?.push(OPS_PATH)
}

const ago = (ms?: number) => (ms ? agoText(new Date(ms).toISOString()) : '')
const states = computed(() => new Map(store.services.map((s) => [s.id, rowState(s, ago)])))
const stateOf = (s: MCPServiceView): RowState => states.value.get(s.id) ?? { cls: 'ok' }
function whyText(s: MCPServiceView): string {
  const w = stateOf(s).why
  if (!w) return ''
  const params = { ...(w.params ?? {}) }
  if (w.key === 'mcp.sub.shadowed') params.layer = t(layerKey(params.layer === 'team' ? 'team' : 'org'))
  return t(w.key, params)
}

// —— 搜索与来源筛选 ——
const query = ref('')
const source = ref('')
const showToolbar = computed(() => store.services.length >= TOOLBAR_AT)
// 来源只有「我的 / 团队 / 组织」三种叫法（与 Skill 区块、待决卡的「归属」同一套）；成员只属一个团队，不显示团队名。
const sourceText = (s: MCPServiceView) => t(SOURCE_KEY[s.source])
const sourceOptions = computed<KOption[]>(() => {
  const have = new Set(store.services.map((s) => s.source))
  return [{ value: '', label: t('mcp.filter.all') }, ...(['user', 'team', 'org'] as const).filter((k) => have.has(k)).map((k) => ({ value: k, label: t(SOURCE_KEY[k]) }))]
})
const showSourceFilter = computed(() => sourceOptions.value.length > 2)
const filtered = computed(() => {
  const q = query.value.trim().toLowerCase()
  return store.services.filter((s) => (!source.value || s.source === source.value) && (!q || `${s.displayName} ${s.name} ${sourceText(s)}`.toLowerCase().includes(q)))
})
const searching = computed(() => !!query.value.trim() || !!source.value)

// —— 分组（需要你处理 → 可以使用 → 用不了）与分页 ——
const OFF_OPEN_KEY = 'kite.mcp.offOpen'
const offOpen = ref((() => { try { return localStorage.getItem(OFF_OPEN_KEY) === '1' } catch { return false } })())
function toggleOff() {
  offOpen.value = !offOpen.value
  try { localStorage.setItem(OFF_OPEN_KEY, offOpen.value ? '1' : '0') } catch { /* 记不住也不影响 */ }
}
const groups = computed(() => {
  const by: Record<RowClass, MCPServiceView[]> = { act: [], ok: [], off: [] }
  for (const s of filtered.value) by[stateOf(s).cls].push(s)
  for (const k of ROW_CLASS_ORDER) by[k].sort(bySourceThenName)
  // 需要你处理的组里，有按钮能当场处理的排前面，只能去别处处理的（电脑离线、要更新）排后面。
  by.act.sort((a, b) => Number(!stateOf(a).action) - Number(!stateOf(b).action))
  return by
})
/** 只有「用不了」一组时没有可收起的意义：照常展开。搜索时也展开，免得搜到了却看不见。 */
const offCollapsible = computed(() => !searching.value && groups.value.act.length + groups.value.ok.length > 0)
const offCollapsed = computed(() => !offOpen.value && offCollapsible.value)
// 分页只数前两组（需要你处理、可以使用）；「用不了」整组跟在每一页之后、不计入分页，展开收起都不改页数和所在页。
const pagedRows = computed(() => [...groups.value.act, ...groups.value.ok])
const page = ref(1)
const pageCount = computed(() => Math.max(1, Math.ceil(pagedRows.value.length / PAGE)))
watch([query, source], () => { page.value = 1 })
watch(pageCount, (n) => { if (page.value > n) page.value = n })
type Item = { kind: 'group'; cls: RowClass; count: number } | { kind: 'row'; s: MCPServiceView } | { kind: 'pager' }
/** 当前页要画的：每组在本页第一行前放组头。 */
const items = computed<Item[]>(() => {
  const out: Item[] = []
  let last: RowClass | '' = ''
  for (const s of pagedRows.value.slice((page.value - 1) * PAGE, page.value * PAGE)) {
    const cls = stateOf(s).cls
    if (cls !== last) out.push({ kind: 'group', cls, count: groups.value[cls].length })
    out.push({ kind: 'row', s })
    last = cls
  }
  return out
})
const offItems = computed<Item[]>(() => (groups.value.off.length ? [{ kind: 'group', cls: 'off', count: groups.value.off.length }, ...(offCollapsed.value ? [] : groups.value.off.map((s) => ({ kind: 'row' as const, s })))] : []))
/** 画在列表里的全部：当前页 → 翻页条（多于一页时）→「用不了」一组。 */
const allItems = computed<Item[]>(() => [...items.value, ...(pageCount.value > 1 ? [{ kind: 'pager' as const }] : []), ...offItems.value])
const itemKey = (it: Item) => (it.kind === 'pager' ? 'pager' : it.kind === 'group' ? `g-${it.cls}` : it.s.id)
// 翻页后把列表开头滚回可视区顶部，免得停在新一页的末尾。
const root = ref<HTMLElement | null>(null)
const listTop = ref<HTMLElement | null>(null)
async function goPage(n: number) {
  page.value = n
  await nextTick()
  listTop.value?.scrollIntoView({ block: 'start' })
}

// —— 行内动作 ——
const open = ref<Record<string, boolean>>({})
const busy = ref<Record<string, boolean>>({})
const editing = ref<{ mode: 'add' } | { mode: 'edit'; service: MCPServiceView; focus?: SettingsFocus } | null>(null)
const binding = ref<MCPServiceView | null>(null)
const removing = ref<MCPServiceView | null>(null)
const limitsOpen = ref(false)
function runAction(s: MCPServiceView) {
  const a = stateOf(s).action
  if (a === 'bind' && s.catalogId) {
    settingsUi.close()
    void appRouter?.push({ path: OPS_PATH, query: { connect: s.catalogId } })
  }
  else if (a === 'bind') binding.value = s
  else if (a === 'settings') editing.value = { mode: 'edit', service: s, focus: stateOf(s).focus }
}
const actionLabel = (s: MCPServiceView) => (stateOf(s).action === 'bind' ? t(s.catalogId ? 'mcp.btn.connectOps' : 'mcp.btn.connect') : t('mcp.btn.settings'))

// 到达每人可登记的服务数上限：「登记服务」置灰，悬停或点按出一个贴附气泡说明；气泡是浮层，出现前后面板不动。
const limitReached = computed(() => !!store.serviceLimit && store.serviceLimit.used >= store.serviceLimit.max)
const addBtn = ref<HTMLElement | null>(null)
const bubble = ref(false)
const showBubble = (on: boolean) => { bubble.value = on && limitReached.value }
function onAdd() {
  if (limitReached.value) bubble.value = true
  else editing.value = { mode: 'add' }
}

async function act(s: MCPServiceView, run: () => Promise<unknown>, done: () => string) {
  if (busy.value[s.id]) return
  busy.value = { ...busy.value, [s.id]: true }
  try {
    await run()
    toast(done())
    await store.load()
  } catch (e) {
    toastError(mcpErrorText(e))
  } finally {
    const next = { ...busy.value }
    delete next[s.id]
    busy.value = next
  }
}
const toggleState = (s: MCPServiceView) => act(s, () => mcpApi.patch(s.id, { state: s.state === 'enabled' ? 'disabled' : 'enabled' }), () => t(s.state === 'enabled' ? 'mcp.toast.disabled' : 'mcp.toast.enabled', { name: s.displayName }))
const refresh = (s: MCPServiceView) => act(s, () => mcpApi.refresh(s.id), () => t('mcp.toast.refreshed', { name: s.displayName }))
const disconnect = (s: MCPServiceView) => act(s, () => mcpApi.unbind(s.id), () => t('mcp.toast.disconnected', { name: s.displayName }))
async function confirmRemove() {
  const s = removing.value
  if (!s) return
  removing.value = null
  await act(s, () => mcpApi.remove(s.id), () => t('mcp.toast.removed', { name: s.displayName }))
}

// 「⋯」菜单：修改设置、刷新工具列表、解除绑定 | 停用 / 启用、删除。只列这个人此刻能做的项。
const menuFor = ref<MCPServiceView | null>(null)
const menuAnchor = ref<HTMLElement | null>(null)
const menuItems = computed<PopupMenuItem[]>(() => {
  const s = menuFor.value
  if (!s) return []
  const list: PopupMenuItem[] = []
  if (s.manageable) list.push({ label: t('mcp.menu.edit'), testid: 'mcp-menu-edit', onClick: () => (editing.value = { mode: 'edit', service: s }) })
  if (s.manageable && s.state === 'enabled') list.push({ label: t('mcp.menu.refresh'), testid: 'mcp-menu-refresh', onClick: () => void refresh(s) })
  if (s.access === 'authorized') list.push({ label: t('mcp.menu.disconnect'), testid: 'mcp-menu-disconnect', onClick: () => void disconnect(s) })
  if (s.manageable) {
    list.push(
      { label: t(s.state === 'enabled' ? 'mcp.menu.disable' : 'mcp.menu.enable'), testid: 'mcp-menu-toggle', separatorBefore: list.length > 0, onClick: () => void toggleState(s) },
      { label: t('mcp.menu.remove'), danger: true, testid: 'mcp-menu-remove', onClick: () => (removing.value = s) },
    )
  }
  return list
})
const hasMenu = (s: MCPServiceView) => s.access === 'authorized' || s.manageable
function openMenu(s: MCPServiceView, e: Event) {
  menuFor.value = s
  menuAnchor.value = e.currentTarget as HTMLElement
}

// —— 详情（点行展开）——
// 「登录方式」与登记弹框同名：写方式，再写你绑了没有。
function signinText(s: MCPServiceView): string {
  if (s.authKind === 'none') return t('mcp.d.signin.none')
  const kind = t(`mcp.dlg.auth.${s.authKind}` as 'mcp.dlg.auth.token')
  return t(s.access === 'authorized' ? 'mcp.d.signin.bound' : 'mcp.d.signin.unbound', { kind })
}
/** 电脑已移除时服务端给的电脑名是空的：写「一台已移除的电脑」，不能落成「云鸢」。 */
const viaText = (s: MCPServiceView) => (s.egress ? s.egress.machineName || t('mcp.d.via.gone') : t('mcp.d.via.cloud'))

// —— 管理员设置行：调用上限 ——
const limits = ref<MCPLimitsView | null>(null)
const limitsSummary = computed(() => {
  const v = limits.value?.values
  if (!v) return ''
  const n = Object.values(v).filter((x) => x > 0).length
  return n ? t('mcp.limits.some', { n }) : t('mcp.limits.none')
})
async function loadLimits() {
  try { limits.value = await mcpApi.getLimits() } catch { limits.value = null }
}
watch(() => store.limitsManageable, (on) => { if (on) void loadLimits() }, { immediate: true })
function onLimitsSaved() {
  limitsOpen.value = false
  void store.load()
  void loadLimits()
}
function onSaved() {
  editing.value = null
  void store.load()
}
function onBound() {
  void store.load()
}

// 深链：数据到了才处理，且只处理一次。展开所在组 → 翻到所在页 → 滚到那一行并展开详情；
// 主动作是「绑定账号」的同时打开绑定弹框（被拒时智能体给的就是这个地址）；不自动打开编辑弹框。
let focused = ''
watch(
  () => [props.focusId, store.phase] as const,
  async ([id, phase]) => {
    if (!id || phase !== 'ready' || focused === id) return
    focused = id
    const s = store.serviceById(id)
    if (s) {
      query.value = ''
      source.value = ''
      await nextTick()
      const st = stateOf(s)
      if (st.cls === 'off') offOpen.value = true
      else page.value = Math.floor(pagedRows.value.indexOf(s) / PAGE) + 1
      open.value = { ...open.value, [id]: true }
      await nextTick()
      root.value?.querySelector(`[data-testid="mcp-row-${id}"]`)?.scrollIntoView({ block: 'center' })
      if (props.focusEgress && s.manageable) editing.value = { mode: 'edit', service: s, focus: 'egress' }
      else if (st.action === 'bind') runAction(s)
    }
    emit('focused')
  },
  { immediate: true },
)
</script>

<template>
  <section v-if="store.phase !== 'off'" ref="root" class="msp" :aria-label="t('mcp.title')" data-testid="mcp-services-panel">
    <header class="mcs-head">
      <p class="mcs-desc"><PhraseText :text="t('mcp.desc')" /></p>
      <button ref="addBtn" type="button" class="mcs-primary msp-add" :class="{ 'msp-btn-off': limitReached }" :aria-disabled="limitReached || undefined" data-testid="mcp-add" @click="onAdd" @mouseenter="showBubble(true)" @mouseleave="showBubble(false)" @focus="showBubble(true)" @blur="showBubble(false)">{{ t('mcp.add') }}</button>
    </header>
    <AnchoredPopover :open="bubble" :anchor="addBtn" placement="bottom-end" role="tooltip" initial-focus="none" :restore-focus="false" testid="mcp-limit-bubble" @close="bubble = false">
      <p class="msp-bubble"><PhraseText :text="t('mcp.limit.reached', { max: store.serviceLimit?.max ?? 0 })" /></p>
    </AnchoredPopover>

    <div ref="listTop" class="msp-anchor" aria-hidden="true" />
    <div v-if="showToolbar && store.phase === 'ready'" class="msp-bar" data-testid="mcp-toolbar">
      <input v-model="query" class="msp-search" type="search" :placeholder="t('mcp.search')" :aria-label="t('mcp.search')" data-testid="mcp-search" />
      <KSelect v-if="showSourceFilter" v-model="source" class="msp-filter" :label="t('mcp.filter.label')" :options="sourceOptions" :searchable="false" testid="mcp-filter" />
    </div>

    <p v-if="store.phase === 'loading' || store.phase === 'idle'" class="msp-state" role="status" data-testid="mcp-loading">{{ t('common.loading') }}</p>
    <p v-else-if="store.phase === 'failed'" class="msp-state" role="alert" data-testid="mcp-failed">
      {{ t('mcp.loadFailed') }}
      <button type="button" class="msp-link" @click="store.load()">{{ t('mcp.retry') }}</button>
    </p>
    <p v-else-if="!store.services.length" class="msp-state msp-empty" data-testid="mcp-empty"><PhraseText :text="t('mcp.empty')" /></p>
    <p v-else-if="!filtered.length" class="msp-state msp-empty" data-testid="mcp-nomatch">{{ t('mcp.noMatch') }}</p>

    <template v-else>
      <ul class="msp-list mcs-card" data-testid="mcp-list">
        <template v-for="it in allItems" :key="itemKey(it)">
          <li v-if="it.kind === 'pager'" class="msp-pagerrow">
            <CursorPageNav class="msp-pager" :page="page" :has-prev="page > 1" :has-next="page < pageCount" @prev="goPage(page - 1)" @next="goPage(page + 1)" />
          </li>
          <li v-else-if="it.kind === 'group'" class="msp-group" :data-cls="it.cls" :data-testid="`mcp-group-${it.cls}`">
            <button v-if="it.cls === 'off' && offCollapsible" type="button" class="msp-gbtn" :aria-expanded="!offCollapsed" data-testid="mcp-group-toggle" @click="toggleOff">
              <span class="msp-chev" :class="{ 'msp-chev-open': !offCollapsed }" aria-hidden="true">›</span>{{ t('mcp.grp.off') }}<span class="msp-gcount">{{ it.count }}</span>
            </button>
            <span v-else class="msp-glabel">{{ t(`mcp.grp.${it.cls}` as 'mcp.grp.act') }}<span class="msp-gcount">{{ it.count }}</span></span>
          </li>
          <li v-else class="msp-row" :data-cls="stateOf(it.s).cls" :data-testid="`mcp-row-${it.s.id}`" :data-access="it.s.access">
            <span class="msp-dot" aria-hidden="true" />
            <button type="button" class="msp-main" :aria-expanded="!!open[it.s.id]" data-testid="mcp-row-main" @click="open = { ...open, [it.s.id]: !open[it.s.id] }">
              <span class="msp-line1">
                <span class="msp-name">{{ it.s.displayName }}</span>
                <span v-if="it.s.source !== 'user'" class="msp-src" :data-source="it.s.source">{{ sourceText(it.s) }}</span>
              </span>
              <span v-if="whyText(it.s)" class="msp-sub" :title="stateOf(it.s).at ? timeText(stateOf(it.s).at) : undefined" data-testid="mcp-sub"><PhraseText :text="whyText(it.s)" /></span>
            </button>
            <span class="msp-act">
              <button v-if="stateOf(it.s).action" type="button" class="msp-btn" :disabled="busy[it.s.id]" data-testid="mcp-primary" @click="runAction(it.s)">{{ actionLabel(it.s) }}</button>
            </span>
            <span class="msp-moreslot">
              <button v-if="hasMenu(it.s)" type="button" class="msp-more" :aria-label="t('mcp.more')" :disabled="busy[it.s.id]" data-testid="mcp-more" @click="openMenu(it.s, $event)">⋯</button>
            </span>
            <div v-if="open[it.s.id]" class="msp-detail" data-testid="mcp-detail">
              <dl class="msp-dl">
                <dt>{{ t('mcp.d.source') }}</dt><dd>{{ sourceText(it.s) }}</dd>
                <dt>{{ t('mcp.d.signin') }}</dt><dd>{{ signinText(it.s) }}</dd>
                <template v-if="it.s.source === 'user'"><dt>{{ t('mcp.d.via') }}</dt><dd>{{ viaText(it.s) }}</dd></template>
                <template v-if="it.s.catalogId && caps.ops"><dt>{{ t('mcp.d.ops') }}</dt><dd><a :href="OPS_PATH" data-testid="mcp-open-ops" @click.prevent="openOps">{{ t('mcp.d.opsLink') }}</a></dd></template>
                <template v-if="it.s.endpoint"><dt>{{ t('mcp.d.endpoint') }}</dt><dd class="msp-mono">{{ it.s.endpoint }}</dd></template>
                <dt>{{ t('mcp.d.tools') }}</dt>
                <dd>
                  <ul v-if="it.s.tools.length" class="msp-tools" data-testid="mcp-tools">
                    <li v-for="x in it.s.tools" :key="x.name" class="msp-tool">
                      <span class="msp-tname">{{ x.exposedName }}</span>
                      <span v-if="x.readOnly" class="msp-ro">{{ t('mcp.readonly') }}</span>
                      <span v-else-if="caps.ops" class="msp-risk" :data-r="x.risk ?? 'unrated'" data-testid="mcp-tool-risk">{{ t(RISK_KEY[x.risk ?? 'unrated']) }}</span>
                      <span v-if="x.mine !== 'usable'" class="msp-tmine" :data-tone="toolTone(x.mine)">{{ t(TOOL_MINE_KEY[x.mine]) }}</span>
                    </li>
                  </ul>
                  <span v-else class="msp-faint">{{ t('mcp.noTools') }}</span>
                </dd>
              </dl>
            </div>
          </li>
        </template>
      </ul>
    </template>

    <div v-if="store.limitsManageable" class="msp-admin" data-testid="mcp-admin-row">
      <span class="msp-admin-name">{{ t('mcp.limits.row') }}</span>
      <span class="msp-admin-tag">{{ t('mcp.limits.admin') }}</span>
      <span class="msp-admin-val" data-testid="mcp-limits-summary">{{ limitsSummary }}</span>
      <button type="button" class="msp-link msp-admin-btn" data-testid="mcp-limits" @click="limitsOpen = true">{{ t('mcp.limits.adjust') }}</button>
    </div>

    <PopupMenu :open="!!menuFor" :anchor="menuAnchor" :items="menuItems" :label="t('mcp.more')" testid="mcp-menu" @close="menuFor = null" />
    <McpServiceDialog v-if="editing" :mode="editing.mode" :service="editing.mode === 'edit' ? editing.service : undefined" :focus="editing.mode === 'edit' ? editing.focus : undefined" :scope-options="scopeOptions" @close="editing = null" @saved="onSaved" />
    <McpLimitsDialog v-if="limitsOpen" @close="limitsOpen = false" @saved="onLimitsSaved" />
    <McpBindDialog v-if="binding" :service="binding" @close="binding = null" @bound="onBound" />
    <ConfirmDialog :open="!!removing" :title="t('mcp.remove.title', { name: removing?.displayName ?? '' })" :message="t('mcp.remove.message')" :confirm-label="t('mcp.menu.remove')" danger @confirm="confirmRemove" @cancel="removing = null" />
  </section>
</template>

<style scoped>
/* 版面（说明句 + 主按钮的头部行、圆角描边的列表卡片）与另两个页签共用 mcpSurface.css，与「守则」页同款。 */
.msp { margin: 0 0 24px; min-width: 0; }
.msp-btn-off { opacity: .5; cursor: default; }
.msp-bubble { max-width: 260px; margin: 0; padding: 8px 12px; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); text-wrap: pretty; line-break: strict; }

.msp-bar { display: flex; align-items: center; gap: 8px; height: 32px; margin-top: 12px; }
.msp-search { box-sizing: border-box; width: 240px; max-width: 100%; height: 32px; padding: 0 10px; font: inherit; font-size: 13px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; }
.msp-search:focus { border-color: var(--azure); }
.msp-filter { width: 160px; }

.msp-state { margin: 16px 0 0; font-size: 13px; line-height: 20px; color: var(--ink-2); overflow-wrap: anywhere; }
.msp-empty { padding: 20px 0; text-align: center; text-wrap: pretty; line-break: strict; }

/* 组头：卡片里一条浅底的 32px 横条，与行之间用同款分隔线。 */
.msp-group { display: flex; align-items: center; height: 32px; padding: 0 14px; box-sizing: border-box; font-size: 12px; font-weight: 600; color: var(--ink-2); background: var(--paper-2); }
.msp-group:hover { background: var(--paper-2); }
.msp-glabel, .msp-gbtn { display: inline-flex; align-items: center; gap: 6px; }
.msp-gbtn { padding: 0; font: inherit; color: inherit; background: none; border: 0; cursor: pointer; }
.msp-gbtn:hover { color: var(--ink); }
.msp-gcount { font-weight: 400; color: var(--ink-faint); }
.msp-chev { display: inline-block; width: 10px; transition: transform .15s; }
.msp-chev-open { transform: rotate(90deg); }

/* 一行：状态点 · 名称与副行 · 主动作（固定 112px 槽，右对齐）· ⋯（32px 槽，没有菜单也占位），右缘逐行对齐。 */
.msp-row { display: grid; grid-template-columns: 8px minmax(0, 1fr) 112px 32px; column-gap: 12px; align-items: center; padding: 10px 10px 10px 14px; }
.msp-dot { width: 8px; height: 8px; border-radius: 50%; background: var(--ink-faint); align-self: start; margin-top: 12px; } /* 第一行（32px）的竖直中线 */
.msp-row[data-cls='act'] .msp-dot { background: var(--gold); }
.msp-row[data-cls='ok'] .msp-dot { background: var(--teal); }
.msp-row[data-cls='off'] .msp-dot { background: transparent; box-shadow: inset 0 0 0 1.5px var(--ink-faint); }
.msp-main { box-sizing: border-box; display: flex; flex-direction: column; justify-content: center; gap: 2px; min-width: 0; min-height: 32px; margin: 0 -8px; padding: 4px 8px; text-align: left; font: inherit; color: inherit; background: none; border: 0; border-radius: 8px; cursor: pointer; }
.msp-main:hover { background: var(--paper-3); }
.msp-line1 { display: flex; align-items: center; flex-wrap: wrap; gap: 4px 8px; min-width: 0; min-height: 24px; }
.msp-name { font-size: 14px; font-weight: 600; line-height: 22px; overflow-wrap: anywhere; }
.msp-row[data-cls='off'] .msp-name { font-weight: 500; color: var(--ink-2); }
.msp-src { padding: 0 7px; font-size: 11.5px; line-height: 18px; color: var(--ink-2); background: var(--paper-3); border-radius: 999px; white-space: nowrap; }
.msp-src[data-source='org'] { color: var(--azure-strong); background: var(--azure-wash); }
.msp-sub { font-size: 12.5px; line-height: 18px; color: var(--ink-faint); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.msp-row[data-cls='act'] .msp-sub { color: var(--ink-2); }
.msp-act { display: flex; justify-content: flex-end; align-self: start; }
.msp-moreslot { display: flex; justify-content: center; align-self: start; }
.msp-btn { box-sizing: border-box; height: 32px; padding: 0 14px; font: inherit; font-size: 13px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; white-space: nowrap; }
.msp-btn:hover:not(:disabled):not(.msp-btn-off) { border-color: var(--ink-faint); }
.msp-btn:disabled, .msp-more:disabled { opacity: .55; cursor: default; }
.msp-more { width: 32px; height: 32px; padding: 0; font: inherit; font-size: 16px; line-height: 1; color: var(--ink-2); background: transparent; border: 1px solid transparent; border-radius: 8px; cursor: pointer; }
.msp-more:hover:not(:disabled) { background: var(--paper-3); }
.msp-link { padding: 0; font: inherit; color: var(--azure-strong); background: none; border: 0; cursor: pointer; }
.msp-link:hover { text-decoration: underline; }

/* 详情：与名称左缘对齐，不另套卡片。 */
.msp-detail { grid-column: 2 / -1; margin-top: 10px; padding: 10px 0 2px; border-top: 1px dashed var(--line-2); }
.msp-dl { display: grid; grid-template-columns: 88px minmax(0, 1fr); gap: 6px 12px; margin: 0; font-size: 12.5px; line-height: 18px; }
.msp-dl dt { color: var(--ink-faint); }
.msp-dl dd { margin: 0; min-width: 0; color: var(--ink-2); overflow-wrap: anywhere; }
.msp-mono, .msp-tname { font-family: var(--mono); font-size: 12px; }
.msp-tools { list-style: none; margin: 0; padding: 0; display: grid; gap: 4px; }
.msp-tool { display: flex; flex-wrap: wrap; align-items: baseline; gap: 2px 8px; }
.msp-ro { padding: 0 6px; font-size: 11px; color: var(--ink-2); background: var(--paper-3); border-radius: 4px; }
.msp-risk { padding: 0 6px; font-size: 11px; color: var(--ink-2); background: var(--paper-3); border-radius: 4px; }
.msp-risk[data-r='write'] { background: var(--azure-wash); color: var(--azure-ink); }
.msp-risk[data-r='cost'] { background: var(--gold-wash); color: var(--gold-ink); }
.msp-risk[data-r='delete'] { background: var(--verm-wash); color: var(--verm-ink); }
.msp-tmine { font-size: 12px; color: var(--ink-faint); }
.msp-tmine[data-tone='warn'] { color: var(--gold-ink); }
.msp-tmine[data-tone='bad'] { color: var(--vermilion); }
.msp-faint { color: var(--ink-faint); }
.msp-pagerrow { padding: 8px 14px 4px; }
.msp-anchor { height: 0; scroll-margin-top: 8px; }
/* 窄屏走整页，顶部导航栏（52px）是贴顶的：翻页滚回时让开它。 */
@media (max-width: 680px) { .msp-anchor { scroll-margin-top: 60px; } }

/* 管理员设置行：区块最下面一行，低权重。 */
.msp-admin { display: flex; align-items: center; gap: 8px; height: 44px; margin-top: 8px; padding: 0 14px; border: 1px solid var(--line-2); border-radius: 10px; font-size: 13px; }
.msp-admin-name { color: var(--ink-2); }
.msp-admin-tag { padding: 0 6px; font-size: 11px; line-height: 16px; color: var(--ink-faint); border: 1px solid var(--line); border-radius: 4px; }
.msp-admin-val { flex: 1; min-width: 0; color: var(--ink-faint); }
.msp-admin-btn { flex: none; font-size: 13px; }

@media (max-width: 640px) {
  /* 窄屏：列不变，主动作槽随按钮宽度收缩；名称可折行，按钮与 ⋯ 始终在第一行右侧。 */
  .msp-row { grid-template-columns: 8px minmax(0, 1fr) auto 32px; column-gap: 10px; }
  .msp-bar { gap: 6px; }
  .msp-search { flex: 1; width: auto; min-width: 0; }
  .msp-filter { width: 128px; flex: none; }
  .msp-dl { grid-template-columns: 72px minmax(0, 1fr); }
}
</style>
