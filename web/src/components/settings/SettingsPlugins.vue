<script setup lang="ts">
// 设置 · 插件。
// 设置内容区就是插件页的那一列：列表页（PluginsOverview.vue，「全部 | 已下载」两个页签）、某一项的详情、某个流程，三者在这里换视图。
// 详情与流程顶上是面包屑「插件 / 名称」，点「插件」回到进来前的页签（搜索词、已取到的页与滚动位置不变）。
// 设置本身就是一层弹框，这里不再叠第二层（选凭据、更换密钥的那一层除外）；流程的主操作挂进设置弹框底栏（PluginFoot → settingsFootSlot），
// 「关闭」照旧在最右。每个视图只有一个滚动体，提示一律浮层。状态、操作与深链在 ../plugins/usePluginsHub.ts。
import { computed, provide, watch } from 'vue'
import { lt } from '../../util/opsFormat'
import type { PluginListing } from '../../api/plugins'
import { useSettingsUiStore } from '../../stores/settingsUi'
import KeyEditDialog from '../keytail/KeyEditDialog.vue'
import VaultKeyDialog from './VaultKeyDialog.vue'
import PluginAddFlow from '../plugins/PluginAddFlow.vue'
import PluginConnect from '../plugins/PluginConnect.vue'
import PluginConfirmPane from '../plugins/PluginConfirmPane.vue'
import PluginDetail from '../plugins/PluginDetail.vue'
import PluginGuideDetail from '../plugins/PluginGuideDetail.vue'
import PluginGuideForm from '../plugins/PluginGuideForm.vue'
import PluginServiceForm from '../plugins/PluginServiceForm.vue'
import PluginSignIn from '../plugins/PluginSignIn.vue'
import PluginsOverview from '../plugins/PluginsOverview.vue'
import { pname, pt } from '../plugins/pluginText'
import { usePluginCatalog } from '../plugins/usePluginCatalog'
import { usePluginsHub, type HubMode } from '../plugins/usePluginsHub'
import { pluginFootMode } from './footActions'

const props = withDefaults(defineProps<{ mode?: HubMode; page?: boolean }>(), { mode: 'plugin', page: false })
const emit = defineEmits<{ summary: [v: { total: number; need: number } | 'error']; vaultChanged: [] }>()
const ui = useSettingsUiStore()
const mode = props.mode
provide(pluginFootMode, mode)
const pre = computed(() => (mode === 'app' ? 'apps' : 'plugins'))
const hub = usePluginsHub({
  mode, initialTab: mode === 'app' ? 'all' : 'installed',
  onSummary: (v) => emit('summary', v), beforeLeave: () => { if (!props.page) ui.close() }, onVault: () => emit('vaultChanged'),
})
const { list, complete, failed, selId, sel, byId, view, viewKey, show, back, pick, toList, tab, query, groups, placedGroups, findCat, findFocus, needCount, load, refresh, act, onDep, setPolicy, replace, key, onSaved, onConfirmed, onUpdateChanged, onSignedIn } = hub
const { keys, editing, replacing, opening } = key
hub.mount()
const catalog = usePluginCatalog(query, findCat, list, {
  kind: mode,
  active: computed(() => tab.value === 'all'),
  installedComplete: complete,
})

/** 当前是不是流程视图（主操作在设置弹框底栏）。 */
const inFlow = computed(() => view.value.v !== 'detail')
const overview = computed(() => !inFlow.value && !sel.value)
// 回到列表页、换页签：悄悄重读一次，在别处或半路装上的也对得上。
watch([overview, tab], ([on]) => { if (on) void refresh() })
/** 面包屑的第二段：选中项的名字；没有选中项的流程写流程名。 */
const crumb = computed(() => {
  const v = view.value
  if (v.v === 'service' && !v.id) return pt('plugins.own.service')
  if (v.v === 'guide' && !v.id) return pt('plugins.own.guide')
  if (v.v === 'add') return v.listing ? lt(v.listing.displayName) : pt(v.name ? 'plugins.add' : 'plugins.add.tab.url')
  const p = sel.value ?? ('id' in v ? byId(v.id) : undefined)
  return p ? pname(p) : ''
})
/** 「全部」里的一项 → 安装确认；搜索框里的地址 → 读取后安装确认；菜单「从地址安装」→ 填地址。三者返回按钮都回到列表页。 */
const installListing = (x: PluginListing) => show({ v: 'add', confirm: 'official', listing: x })
const installUrl = () => show({ v: 'add', confirm: 'third_party', url: query.value.trim() })
const addUrl = () => show({ v: 'add' })
/** 从添加类流程返回：进流程前在列表页（没有选中项）就回列表页。 */
function backFromAdd() { if (!selId.value) toList(); else back() }
</script>

<template>
  <div class="sp" :data-testid="mode === 'app' ? (page ? 'apps-hub' : 'settings-apps') : 'settings-plugins'" :data-mode="mode" :data-view="overview ? 'overview' : view.v">
    <!-- 读到（或读不到）后出现的就绪标记，只给自动化用，不可见。 -->
    <span v-if="list || failed || (mode === 'app' && catalog.ready.value)" hidden :data-testid="`${pre}-ready`"></span>
    <!-- 读取中 / 读取失败：替换内容本身（「全部」页签自己就绪，不等已下载列表） -->
    <div v-if="!list && !failed && tab === 'installed'" class="sp-skel" aria-busy="true" :aria-label="pt('plugins.loading')"><span v-for="i in 5" :key="i" class="sp-skel-row" /></div>
    <div v-else-if="failed && !list" class="sp-center" role="alert" :data-testid="`${pre}-load-failed`">
      <p>{{ pt('plugins.loadFailed') }}</p>
      <button type="button" class="wb-btn" @click="load">{{ pt('plugins.retry') }}</button>
    </div>

    <!-- 列表页：全部 | 已下载 -->
    <PluginsOverview
      v-else-if="overview" v-model:tab="tab" v-model:query="query" v-model:category="findCat" :mode="mode" :page="page"
      :groups="groups" :placed="placedGroups" :need-count="needCount" :catalog="catalog" :focus-find="findFocus" :waiting="opening"
      @pick="pick" @install="installListing" @install-url="installUrl" @add-url="addUrl" @own="(w) => show({ v: w })" @act="(id, a) => act(a, id)"
    />

    <!-- 某一项的详情，或某个流程 -->
    <template v-else>
      <div class="sp-top" :class="{ flow: inFlow }">
        <nav class="sp-crumb" :aria-label="pt('plugins.crumb')" :data-testid="`${pre}-crumb`">
          <button type="button" :data-testid="`${pre}-crumb-root`" @click="toList">{{ pt(mode === 'app' ? 'apps.hub.title' : 'plugins.nav') }}</button>
          <span class="sep" aria-hidden="true">/</span>
          <span class="cur" aria-current="page">{{ crumb }}</span>
        </nav>
      </div>
      <div class="sp-scroll" :class="{ flow: inFlow }">
        <div class="pv-col" :data-testid="`${pre}-column`">
          <PluginAddFlow
            v-if="view.v === 'add'" :key="`a${viewKey}`" :confirm="view.confirm" :listing="view.listing" :name="view.name" :url="view.url"
            @dep="onDep" @back="backFromAdd" @installed="(id, name) => onSaved(id, name, 'plugins.toast.installed')"
          />
          <PluginServiceForm
            v-else-if="view.v === 'service'" :key="`s${viewKey}`" :plugin="byId(view.id)" :focus="view.focus"
            @back="backFromAdd" @saved="(id, name) => onSaved(id, name, view.v === 'service' && view.id ? 'plugins.toast.saved' : 'plugins.toast.added')"
          />
          <PluginGuideForm
            v-else-if="view.v === 'guide'" :key="`g${viewKey}`" :plugin="byId(view.id)"
            @back="backFromAdd" @saved="(id, name) => onSaved(id, name, view.v === 'guide' && view.id ? 'plugins.toast.saved' : 'plugins.toast.added')"
          />
          <PluginConnect
            v-else-if="view.v === 'signin' && byId(view.id)?.permissions.connect?.length" :key="`n${viewKey}`" :plugin="byId(view.id)!" :auto="view.auto" :again="view.again" :method="view.method"
            @back="back" @done="onSignedIn" @changed="replace" @update-host="act('updateHost', view.id)"
          />
          <PluginSignIn v-else-if="view.v === 'signin' && byId(view.id)" :key="`i${viewKey}`" :plugin="byId(view.id)!" @back="back" @done="onSignedIn" />
          <PluginConfirmPane v-else-if="view.v === 'confirm' && byId(view.id)" :key="`c${viewKey}`" :kind="view.kind" :plugin="byId(view.id)!" @back="back" @done="onConfirmed" @changed="onUpdateChanged" />
          <template v-else-if="sel">
            <PluginGuideDetail v-if="sel.kind === 'custom_guide'" :key="`dg${sel.installId}`" :plugin="sel" :plugins="list ?? []" @act="act" />
            <PluginDetail v-else :key="`d${sel.installId}`" :plugin="sel" :installed="list ?? []" :key-name="keys[sel.installId]?.name" :key-busy="opening === sel.installId" @act="act" @policy="setPolicy" @peek-key="key.peek" @dep="onDep" @changed="replace" />
          </template>
        </div>
      </div>
    </template>
    <!-- 更换保险箱里的那一份：和保险箱页是同一个框，背后仍是这一页 -->
    <VaultKeyDialog v-if="replacing" :item="replacing.item" :types="[]" @close="key.cancel" @stale="key.stale" @saved="key.replaced" />
    <!-- 更换保管应用里的那一把：值只填在它自己的框里 -->
    <KeyEditDialog v-if="editing" mode="rotate" :credential-id="editing.credentialId" :name="editing.name" @close="editing = null" @done="key.done" />
  </div>
</template>

<style scoped>
/* 占满设置内容区（设置弹框为插件去掉了内容区自己的内边距与滚动，见 SettingsDialog.vue .sd-pane.flush）：
   固定区 + 一个滚动体。左右内边距 22 与其它设置页的内容区相同；滚动条贴内容区右缘，只在右侧留位。 */
.sp { --sp-x: 22px; display: flex; flex-direction: column; height: 100%; min-height: 0; min-width: 0; container-type: inline-size; }
.sp :deep(.pv-col) { width: 100%; box-sizing: border-box; }

.sp-top { flex: none; padding: 14px var(--sp-x) 0; overflow: hidden; scrollbar-gutter: stable; }
/* 窄视口内边距（16）小于流程自带的 18 时，流程正文贴着 18 走，面包屑跟它对齐 */
.sp-top.flow { padding-inline: max(var(--sp-x), 18px); }
.sp-crumb { display: flex; align-items: center; gap: 8px; min-height: 28px; color: var(--ink-2); font-size: 13px; }
.sp-crumb button { padding: 2px 6px; margin-left: -6px; border: 0; border-radius: 6px; background: none; color: var(--ink-2); font: inherit; cursor: pointer; }
.sp-crumb button:hover { background: var(--paper-3); color: var(--ink); }
.sp-crumb .sep { color: var(--ink-faint); }
.sp-crumb .cur { min-width: 0; color: var(--ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

/* 详情与流程：一个滚动体；流程的标题与正文自带 18 的内边距，滚动体左右少留 18，文字左缘仍与面包屑、列表页对齐 */
.sp-scroll { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 0 var(--sp-x) 20px; scrollbar-gutter: stable; }
.sp-scroll.flow { padding-inline: max(0px, calc(var(--sp-x) - 18px)); padding-bottom: 0; }
.sp-scroll :deep(.pph) { position: sticky; top: 0; z-index: 2; background: var(--paper); }

.sp-skel { display: grid; gap: 10px; padding: 20px var(--sp-x); }
.sp-skel-row { height: 64px; border-radius: 10px; background: linear-gradient(90deg, var(--paper-2), var(--line-2), var(--paper-2)); background-size: 200% 100%; animation: sp-shimmer 1.4s ease-in-out infinite; }
@keyframes sp-shimmer { from { background-position: 100% 0; } to { background-position: -100% 0; } }
@media (prefers-reduced-motion: reduce) { .sp-skel-row { animation: none; } }
.sp-center { flex: 1; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 12px; color: var(--ink-2); font-size: 13px; text-align: center; }
.sp-center p { max-width: 34em; margin: 0; line-height: 1.7; line-break: strict; text-wrap: balance; }

/* 窄视口：设置弹框铺满屏幕、导航横排在上，内容区左右与其它设置页同为 16 */
@media (max-width: 720px) { .sp { --sp-x: 16px; } }
</style>
