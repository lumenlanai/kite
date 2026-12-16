<script setup lang="ts">
// 插件（顶栏一格，整页）：与自动化、知识同一套左右布局（D-PLUG v4 §6.1）。
// 左栏只做导航：全部插件 + 按「需要你处理 / 已装的插件 / 自建 / 已停用」分组的列表，状态用左栏状态点，副行写一句原因；左栏不受搜索影响。
// 主区：选「全部插件」是同一页的「已添加」与「可添加」（PluginsOverview.vue，一个搜索框同时筛两部分）；选某一项是它的详情；
// 安装确认、从地址安装、接入服务、写说明、登录、卸载与更新确认都在主区换视图，
// 标题行带「‹ 返回」，主操作在主区底部动作栏（一个主按钮）。整页不开任何弹框，提示一律浮层。
// 状态、操作与深链在 components/plugins/usePluginsHub.ts；设置弹框里的「插件」页签是对照用的旧外壳，由 K-FE 删掉。
import { computed, provide, ref } from 'vue'
import { useFitViewportHeight } from '../composables/useFitViewportHeight'
import { lt } from '../util/opsFormat'
import type { PluginListing } from '../api/plugins'
import PluginAddFlow from '../components/plugins/PluginAddFlow.vue'
import PluginConfirmPane from '../components/plugins/PluginConfirmPane.vue'
import PluginDetail from '../components/plugins/PluginDetail.vue'
import PluginGuideDetail from '../components/plugins/PluginGuideDetail.vue'
import PluginGuideForm from '../components/plugins/PluginGuideForm.vue'
import PluginServiceForm from '../components/plugins/PluginServiceForm.vue'
import PluginSignIn from '../components/plugins/PluginSignIn.vue'
import PluginsOverview from '../components/plugins/PluginsOverview.vue'
import { pluginStatus, pt, railMeta } from '../components/plugins/pluginText'
import { usePluginCatalog } from '../components/plugins/usePluginCatalog'
import { pluginPageFootSlot, usePluginsHub } from '../components/plugins/usePluginsHub'

const shellEl = ref<HTMLElement | null>(null)
useFitViewportHeight(shellEl)
const footEl = ref<HTMLElement | null>(null)
provide(pluginPageFootSlot, footEl)

const hub = usePluginsHub()
const { list, failed, selId, sel, byId, view, viewKey, mainOpen, show, back, pick, narrowBack, query, groups, railGroups, findCat, findFocus, needCount, say, load, act, setPolicy, onSaved, onConfirmed, onSignedIn } = hub
hub.mount()
const catalog = usePluginCatalog(query, findCat)

/** 右侧当前是不是流程视图（有底部动作栏）。 */
const inFlow = computed(() => view.value.v !== 'detail')
const overview = computed(() => !inFlow.value && !sel.value)
const total = computed(() => list.value?.length ?? 0)
const railSub = computed(() => (needCount.value ? pt('plugins.rail.subNeed', { n: total.value, m: needCount.value }) : pt('plugins.rail.sub', { n: total.value })))
function all() { selId.value = ''; show({ v: 'detail' }) }
/** 可添加的一行 →安装确认；搜索框里的地址 → 读取后安装确认；菜单「从地址安装」→ 填地址。三者「‹ 返回」都回到全部插件。 */
const installListing = (x: PluginListing) => show({ v: 'add', tab: 'url', confirm: 'official', listing: x, bare: true })
const installUrl = () => show({ v: 'add', tab: 'url', confirm: 'third_party', bare: true })
const addUrl = () => show({ v: 'add', tab: 'url', bare: true })
/** 「已添加」表的顺序与左栏一致，按搜索词筛。 */
const rows = computed(() => groups.value.flatMap((g) => g.items))
/** 从添加类流程返回：进流程前在总览（没有选中项）就回总览，窄屏也停在主区。 */
function backFromAdd() { if (!selId.value) all(); else back() }
</script>

<template>
  <div ref="shellEl" class="wb-shell pv" :class="{ 'main-open': mainOpen }" data-testid="plugins-hub">
    <aside class="wb-list pv-list" :aria-label="pt('plugins.listLabel')">
      <div v-rail class="wb-list-scroll">
        <div class="wb-rail-head"><b>{{ pt('plugins.nav') }}</b><span v-if="list">{{ railSub }}</span></div>
        <button type="button" class="wb-item" :class="{ on: overview }" data-testid="plugins-all" @click="all">
          <span class="wb-item-name"><span class="pv-ico" style="--src: url(/icons/wb/plugin.svg)" aria-hidden="true"></span><b>{{ pt('plugins.all') }}</b><span class="cnt">{{ total }}</span></span>
        </button>
        <template v-for="g in railGroups" :key="g.key">
          <p class="wb-group" :data-testid="`plugins-group-${g.key}`">{{ pt(`plugins.group.${g.key}`) }}<span class="cnt">{{ g.items.length }}</span></p>
          <button
            v-for="x in g.items" :key="x.installId" type="button" class="wb-item" :class="{ on: selId === x.installId && !overview, off: x.state === 'disabled' }"
            :aria-current="selId === x.installId && !overview ? 'true' : undefined" :title="lt(x.name)" :data-testid="`plugins-item-${x.installId}`" @click="pick(x.installId)"
          >
            <span class="wb-item-name"><span class="wb-dot" :data-state="pluginStatus(x).dot"></span><b>{{ lt(x.name) }}</b></span>
            <span class="wb-item-meta"><span>{{ railMeta(x) }}</span></span>
          </button>
        </template>
      </div>
    </aside>

    <section class="wb-main pv-main" data-testid="plugins-main" :data-view="overview ? 'overview' : view.v">
      <button type="button" class="pv-narrow-back" @click="narrowBack"><span aria-hidden="true">‹</span>{{ pt('plugins.all') }}</button>

      <!-- 读取中 / 读取失败 / 空态：替换主区内容本身 -->
      <div v-if="!list && !failed" class="pv-skel" aria-busy="true" :aria-label="pt('plugins.loading')"><span v-for="i in 5" :key="i" class="pv-skel-row" /></div>
      <div v-else-if="failed" class="wb-main-body pv-center" role="alert" data-testid="plugins-load-failed">
        <p>{{ pt('plugins.loadFailed') }}</p>
        <button type="button" class="wb-btn" @click="load">{{ pt('plugins.retry') }}</button>
      </div>

      <!-- 全部插件：已添加 + 可添加，同一页 -->
      <PluginsOverview
        v-else-if="overview" v-model:query="query" v-model:category="findCat" :rows="rows" :total="total" :catalog="catalog" :focus-find="findFocus"
        @pick="pick" @install="installListing" @install-url="installUrl" @add-url="addUrl" @own="(w) => show({ v: w })"
      />

      <!-- 选中某一项，或某个流程 -->
      <template v-else>
        <div class="pv-scroll">
          <PluginAddFlow
            v-if="view.v === 'add'" :key="`a${viewKey}`" :tab="view.tab" :confirm="view.confirm" :listing="view.listing" :bare="view.bare"
            @back="backFromAdd" @installed="(id, name) => onSaved(id, name, 'plugins.toast.installed')" @own="(w) => show({ v: w })"
          />
          <PluginServiceForm
            v-else-if="view.v === 'service'" :key="`s${viewKey}`" :plugin="byId(view.id)" :focus="view.focus"
            @back="backFromAdd" @saved="(id, name) => onSaved(id, name, view.v === 'service' && view.id ? 'plugins.toast.saved' : 'plugins.toast.added')"
          />
          <PluginGuideForm
            v-else-if="view.v === 'guide'" :key="`g${viewKey}`" :plugin="byId(view.id)"
            @back="backFromAdd" @saved="(id, name) => onSaved(id, name, view.v === 'guide' && view.id ? 'plugins.toast.saved' : 'plugins.toast.added')"
          />
          <PluginSignIn v-else-if="view.v === 'signin' && byId(view.id)" :key="`i${viewKey}`" :plugin="byId(view.id)!" @back="back" @done="onSignedIn" />
          <PluginConfirmPane v-else-if="view.v === 'confirm' && byId(view.id)" :key="`c${viewKey}`" :kind="view.kind" :plugin="byId(view.id)!" @back="back" @done="onConfirmed" />
          <template v-else-if="sel">
            <PluginGuideDetail v-if="sel.kind === 'custom_guide'" :key="`dg${sel.installId}`" :plugin="sel" @act="act" />
            <PluginDetail v-else :key="`d${sel.installId}`" :plugin="sel" @act="act" @policy="setPolicy" @card="(l) => say(pt('plugins.toast.cardAction', { action: l }), 'info')" />
          </template>
        </div>
        <!-- 流程的动作栏：只在流程视图出现，位置固定在主区底部 -->
        <footer v-show="inFlow" ref="footEl" class="pv-foot" data-testid="plugins-foot"></footer>
      </template>
    </section>
  </div>
</template>

<style scoped>
.pv-ico { flex: none; width: 14px; height: 14px; background: currentColor; opacity: .75; -webkit-mask: var(--src) center/contain no-repeat; mask: var(--src) center/contain no-repeat; }
.wb-group .cnt { margin-left: 6px; font-weight: 400; letter-spacing: 0; font-variant-numeric: tabular-nums; }

.pv-skel { display: grid; gap: 10px; padding: 16px; }
.pv-skel-row { height: 44px; border-radius: 8px; background: linear-gradient(90deg, var(--paper-3), var(--line-2), var(--paper-3)); background-size: 200% 100%; animation: pv-shimmer 1.4s ease-in-out infinite; }
@keyframes pv-shimmer { from { background-position: 100% 0; } to { background-position: -100% 0; } }
.pv-center { display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 12px; color: var(--ink-2); font-size: 13px; text-align: center; }
.pv-center p { max-width: 34em; margin: 0; line-height: 1.7; line-break: strict; text-wrap: balance; }


/* 详情与流程：内容滚动，动作栏固定在底部 */
.pv-scroll { flex: 1 1 auto; min-height: 0; overflow-y: auto; }
.pv-scroll :deep(.pph) { position: sticky; top: 0; z-index: 2; background: var(--paper-2); }
.pv-foot { flex: none; display: flex; align-items: center; min-height: 56px; padding: 10px 18px; border-top: 1px solid var(--line-2); background: var(--paper-2); box-sizing: border-box; }
/* 动作栏按钮：与工作台按钮（.wb-btn / .wb-btn.primary）同一种；一行只有一个主按钮 */
.pv-foot :deep(button) { display: inline-flex; align-items: center; justify-content: center; min-height: 32px; padding: 6px 14px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2); color: var(--ink-2); font: inherit; font-size: 12.5px; cursor: pointer; transition: border-color .18s, color .18s, background .18s; }
.pv-foot :deep(button:hover:not(:disabled)) { border-color: var(--azure); color: var(--azure); }
.pv-foot :deep(button:disabled) { opacity: .5; cursor: not-allowed; }
.pv-foot :deep(button.primary) { min-width: 120px; background: var(--btn-primary-bg); border-color: var(--btn-primary-line); color: var(--btn-primary-ink); font-weight: 600; }
.pv-foot :deep(button.primary:hover:not(:disabled)) { background: var(--btn-primary-bg-h); border-color: var(--btn-primary-line-h); color: var(--btn-primary-ink-h); }
/* 详情与流程限宽成一栏（标题行、正文、动作栏同宽同左缘）：宽屏不把一行拉满，右上角的操作也不会离内容太远 */
.pv-scroll > :deep(*) { max-width: 920px; box-sizing: border-box; }
.pv-scroll :deep(.pph) { border-bottom-color: transparent; }
.pv-scroll :deep(.pph)::after { content: ''; position: absolute; left: 18px; right: 18px; bottom: 0; border-bottom: 1px solid var(--line-2); }
.pv-foot :deep(.pf) { flex: 0 1 884px; }
.pv-narrow-back { display: none; }

/* 窄宽度：单栏，列表 ↔ 主区 */
@media (max-width: 760px) {
  .pv { grid-template-columns: minmax(0, 1fr); }
  .pv:not(.main-open) .pv-main { display: none; }
  .pv.main-open .pv-list { display: none; }
  .pv-narrow-back { display: inline-flex; flex: none; align-items: center; gap: 4px; margin: 10px 12px 0; padding: 2px 8px 2px 4px; border: 0; border-radius: 7px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; cursor: pointer; }
}
@media (prefers-reduced-motion: reduce) { .pv-skel-row { animation: none; } }
</style>
