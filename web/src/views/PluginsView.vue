<script setup lang="ts">
// 插件（顶栏一格，整页）：与自动化、知识同一套左右布局（D-PLUG v4 §6.1）。
// 左栏只做导航：全部插件 + 按「需要你处理 / 已装的插件 / 自建 / 已停用」分组的列表，状态用左栏状态点，副行写一句原因。
// 主区：选「全部插件」是一张总表；选某一项是它的详情；添加、安装确认、接入服务、写说明、登录、卸载与更新确认都在主区换视图，
// 标题行带「‹ 返回」，主操作在主区底部动作栏（一个主按钮）。整页不开任何弹框，提示一律浮层。
// 状态、操作与深链在 components/plugins/usePluginsHub.ts；设置弹框里的「插件」页签是另一个外壳，用户定入口后删掉没选中的那个。
import { computed, provide, ref } from 'vue'
import { useFitViewportHeight } from '../composables/useFitViewportHeight'
import { lt } from '../util/opsFormat'
import type { PluginView } from '../api/plugins'
import PluginAddFlow from '../components/plugins/PluginAddFlow.vue'
import PluginConfirmPane from '../components/plugins/PluginConfirmPane.vue'
import PluginDetail from '../components/plugins/PluginDetail.vue'
import PluginGuideDetail from '../components/plugins/PluginGuideDetail.vue'
import PluginGuideForm from '../components/plugins/PluginGuideForm.vue'
import PluginServiceForm from '../components/plugins/PluginServiceForm.vue'
import PluginSignIn from '../components/plugins/PluginSignIn.vue'
import { pluginStatus, pt, railMeta, runOnText, sourceText } from '../components/plugins/pluginText'
import { pluginPageFootSlot, usePluginsHub } from '../components/plugins/usePluginsHub'

const shellEl = ref<HTMLElement | null>(null)
useFitViewportHeight(shellEl)
const footEl = ref<HTMLElement | null>(null)
provide(pluginPageFootSlot, footEl)

const hub = usePluginsHub()
const { list, failed, selId, sel, byId, view, viewKey, mainOpen, show, back, pick, narrowBack, query, groups, needCount, say, load, act, setPolicy, onSaved, onConfirmed, onSignedIn } = hub
hub.mount()

/** 右侧当前是不是流程视图（有底部动作栏）。 */
const inFlow = computed(() => view.value.v !== 'detail')
const overview = computed(() => !inFlow.value && !sel.value)
const total = computed(() => list.value?.length ?? 0)
const railSub = computed(() => (needCount.value ? pt('plugins.rail.subNeed', { n: total.value, m: needCount.value }) : pt('plugins.rail.sub', { n: total.value })))
function all() { selId.value = ''; show({ v: 'detail' }) }
const openAdd = () => show({ v: 'add', tab: 'find', category: 'all' })

const iconOf = (p: PluginView) => (p.kind === 'custom_guide' ? '/icons/wb/doc.svg' : p.kind === 'custom_tools' ? '/icons/wb/plug-own.svg' : '/icons/wb/plugin.svg')
const emptyLines = computed(() => { const x = pt('plugins.empty'); const i = x.search(/[。.]\s*/); return i < 0 ? [x] : [x.slice(0, i + 1), x.slice(i + 1).trim()] })
/** 总表顺序与左栏一致。 */
const rows = computed(() => groups.value.flatMap((g) => g.items))
</script>

<template>
  <div ref="shellEl" class="wb-shell pv" :class="{ 'main-open': mainOpen }" data-testid="plugins-hub">
    <aside class="wb-list pv-list" :aria-label="pt('plugins.listLabel')">
      <div v-rail class="wb-list-scroll">
        <div class="wb-rail-head"><b>{{ pt('plugins.nav') }}</b><span v-if="list">{{ railSub }}</span></div>
        <label v-if="total > 6" class="pv-search"><span class="wb-ico" style="--src: url(/icons/wb/search.svg)" aria-hidden="true"></span><input v-model="query" type="search" :placeholder="pt('plugins.search')" :aria-label="pt('plugins.search')" data-testid="plugins-search" /></label>
        <button type="button" class="wb-item" :class="{ on: overview }" data-testid="plugins-all" @click="all">
          <span class="wb-item-name"><span class="pv-ico" style="--src: url(/icons/wb/plugin.svg)" aria-hidden="true"></span><b>{{ pt('plugins.all') }}</b><span class="cnt">{{ total }}</span></span>
        </button>
        <template v-for="g in groups" :key="g.key">
          <p class="wb-group" :data-testid="`plugins-group-${g.key}`">{{ pt(`plugins.group.${g.key}`) }}<span class="cnt">{{ g.items.length }}</span></p>
          <button
            v-for="x in g.items" :key="x.installId" type="button" class="wb-item" :class="{ on: selId === x.installId && !overview, off: x.state === 'disabled' }"
            :aria-current="selId === x.installId && !overview ? 'true' : undefined" :title="lt(x.name)" :data-testid="`plugins-item-${x.installId}`" @click="pick(x.installId)"
          >
            <span class="wb-item-name"><span class="wb-dot" :data-state="pluginStatus(x).dot"></span><b>{{ lt(x.name) }}</b></span>
            <span class="wb-item-meta"><span>{{ railMeta(x) }}</span></span>
          </button>
        </template>
        <p v-if="list && total && !groups.length" class="pv-none">{{ pt('plugins.noMatch') }}</p>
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

      <!-- 全部插件：总表 -->
      <template v-else-if="overview">
        <header class="wb-main-head">
          <h2>{{ pt('plugins.all') }}</h2>
          <div v-if="total" class="r"><button type="button" class="wb-btn primary" data-testid="plugins-add" @click="openAdd">{{ pt('plugins.add') }}</button></div>
        </header>
        <div v-if="!total" class="wb-main-body pv-center" data-testid="plugins-empty">
          <span class="pv-empty-ico" style="--src: url(/icons/wb/plugin.svg)" aria-hidden="true"></span>
          <p><span v-for="(l, i) in emptyLines" :key="i" class="pv-line">{{ l }}</span></p>
          <button type="button" class="wb-btn primary" @click="openAdd">{{ pt('plugins.add') }}</button>
        </div>
        <div v-else class="pv-table-wrap">
          <p class="pv-intro">{{ pt('plugins.intro') }}</p>
          <div class="pv-table" role="table" data-testid="plugins-table">
            <div class="pv-row pv-head" role="row">
              <span role="columnheader">{{ pt('plugins.col.name') }}</span><span role="columnheader">{{ pt('plugins.col.source') }}</span>
              <span role="columnheader">{{ pt('plugins.col.runOn') }}</span><span role="columnheader">{{ pt('plugins.col.state') }}</span>
              <span role="columnheader">{{ pt('plugins.col.recent') }}</span>
            </div>
            <div class="pv-body">
              <button v-for="x in rows" :key="x.installId" type="button" class="pv-row" role="row" :data-testid="`plugins-row-${x.installId}`" @click="pick(x.installId)">
                <span class="pv-name" role="cell">
                  <span class="pv-name1"><span class="pv-ico" :style="{ '--src': `url(${iconOf(x)})` }" aria-hidden="true"></span><b>{{ lt(x.name) }}</b></span>
                  <span class="pv-sub">{{ railMeta(x) }}</span>
                </span>
                <span class="pv-cell" role="cell">{{ sourceText(x) }}</span>
                <span class="pv-cell" role="cell">{{ runOnText(x) || '—' }}</span>
                <span role="cell"><span class="wb-tag pv-state" :class="pluginStatus(x).cls">{{ pluginStatus(x).text }}</span></span>
                <span class="pv-cell" role="cell">{{ x.recent ? lt(x.recent) : pt('plugins.recent.none') }}</span>
              </button>
            </div>
          </div>
        </div>
      </template>

      <!-- 选中某一项，或某个流程 -->
      <template v-else>
        <div class="pv-scroll">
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
.pv-search { display: flex; align-items: center; gap: 7px; height: 30px; margin: 0 2px 10px; padding: 0 9px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); color: var(--ink-faint); box-sizing: border-box; }
.pv-search:focus-within { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.pv-search input { flex: 1; min-width: 0; border: 0; outline: 0; background: none; font: inherit; font-size: 12.5px; color: var(--ink); }
.pv-none { margin: 16px 4px; color: var(--ink-faint); font-size: 12px; text-align: center; }

.pv-skel { display: grid; gap: 10px; padding: 16px; }
.pv-skel-row { height: 44px; border-radius: 8px; background: linear-gradient(90deg, var(--paper-3), var(--line-2), var(--paper-3)); background-size: 200% 100%; animation: pv-shimmer 1.4s ease-in-out infinite; }
@keyframes pv-shimmer { from { background-position: 100% 0; } to { background-position: -100% 0; } }
.pv-center { display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 12px; color: var(--ink-2); font-size: 13px; text-align: center; }
.pv-center p { max-width: 34em; margin: 0; line-height: 1.7; line-break: strict; text-wrap: balance; }
.pv-line { display: block; }
.pv-empty-ico { width: 40px; height: 40px; background: var(--azure); opacity: .8; -webkit-mask: var(--src) center/contain no-repeat; mask: var(--src) center/contain no-repeat; }

/* 总表：表头不动，只有表体滚动（与自动化总表同一种） */
.pv-table-wrap { flex: 1 1 auto; min-height: 0; display: flex; flex-direction: column; gap: 10px; padding: 12px 16px 16px; }
.pv-intro { flex: none; margin: 0; color: var(--ink-2); font-size: 12.5px; line-height: 1.6; line-break: strict; text-wrap: pretty; }
.pv-table { display: flex; flex-direction: column; min-height: 0; flex: 1 1 auto; border: 1px solid var(--line); border-radius: 11px; background: var(--paper-2); overflow: hidden; }
.pv-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; }
.pv-row {
  display: grid; grid-template-columns: minmax(0, 1.4fr) 104px minmax(0, 1fr) 96px minmax(0, 1fr); align-items: center; gap: 12px;
  width: 100%; padding: 10px 14px; border: 0; border-top: 1px solid var(--line-2); background: none; font: inherit; font-size: 13px; color: var(--ink); text-align: left; cursor: pointer;
}
.pv-body > .pv-row:first-child { border-top: 0; }
.pv-row:hover { background: var(--paper-3); }
.pv-row:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.pv-head { flex: none; border-top: 0; background: var(--paper-3); color: var(--ink-2); font-size: 11.5px; cursor: default; }
.pv-head:hover { background: var(--paper-3); }
.pv-name { display: flex; flex-direction: column; gap: 3px; min-width: 0; }
.pv-name1 { display: flex; align-items: center; gap: 7px; min-width: 0; color: var(--ink-2); }
.pv-name1 b { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-weight: 600; color: var(--ink); }
.pv-sub { padding-left: 21px; color: var(--ink-faint); font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pv-cell { min-width: 0; color: var(--ink-2); font-size: 12.5px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pv-state { min-width: 5.5em; justify-content: center; }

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
  .pv-row { grid-template-columns: minmax(0, 1fr) 96px; }
  .pv-row > :nth-child(2), .pv-row > :nth-child(3), .pv-row > :nth-child(5) { display: none; }
}
@media (prefers-reduced-motion: reduce) { .pv-skel-row { animation: none; } }
</style>
