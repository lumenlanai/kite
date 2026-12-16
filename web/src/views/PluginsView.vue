<script setup lang="ts">
// 插件（顶栏一格，整页；D-PLUG v4.3 §6.1）：照用户给的参考图，主区只有居中的一列，最大宽 880，宽屏两侧等宽留白，窄屏铺满。
// 插件页没有自己的左栏：列表页（PluginsOverview.vue）是「全部 | 已下载」两个页签；点一项进详情，顶上是面包屑「插件 / 名称」，
// 点「插件」回到进来前的页签（搜索词、已取到的页与滚动位置不变）。
// 安装确认、从地址安装、接入服务、写说明、登录、卸载与更新确认都在主区换视图，标题行带「‹ 返回」，主操作在主区底部动作栏（一个主按钮）。
// 整页不开任何弹框，提示一律浮层。每个视图只有一个滚动体，滚动条贴主区右缘，两侧都留出滚动条的位置，好让这一列真正居中。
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
import { pt } from '../components/plugins/pluginText'
import { usePluginCatalog } from '../components/plugins/usePluginCatalog'
import { pluginPageFootSlot, usePluginsHub } from '../components/plugins/usePluginsHub'

const shellEl = ref<HTMLElement | null>(null)
useFitViewportHeight(shellEl)
const footEl = ref<HTMLElement | null>(null)
provide(pluginPageFootSlot, footEl)

const hub = usePluginsHub()
const { list, failed, selId, sel, byId, view, viewKey, show, back, pick, toList, tab, query, groups, placedGroups, findCat, findFocus, needCount, say, load, act, setPolicy, onSaved, onConfirmed, onSignedIn } = hub
hub.mount()
const catalog = usePluginCatalog(query, findCat)

/** 主区当前是不是流程视图（有底部动作栏）。 */
const inFlow = computed(() => view.value.v !== 'detail')
const overview = computed(() => !inFlow.value && !sel.value)
/** 面包屑的第二段：选中项的名字；没有选中项的流程写流程名。 */
const crumb = computed(() => {
  const v = view.value
  if (v.v === 'service' && !v.id) return pt('plugins.own.service')
  if (v.v === 'guide' && !v.id) return pt('plugins.own.guide')
  if (v.v === 'add') return v.listing ? lt(v.listing.name) : pt('plugins.add.tab.url')
  const p = sel.value ?? ('id' in v ? byId(v.id) : undefined)
  return p ? lt(p.name) : ''
})
/** 「全部」里的一项 → 安装确认；搜索框里的地址 → 读取后安装确认；菜单「从地址安装」→ 填地址。三者「‹ 返回」都回到列表页。 */
const installListing = (x: PluginListing) => show({ v: 'add', tab: 'url', confirm: 'official', listing: x, bare: true })
const installUrl = () => show({ v: 'add', tab: 'url', confirm: 'third_party', bare: true })
const addUrl = () => show({ v: 'add', tab: 'url', bare: true })
/** 从添加类流程返回：进流程前在列表页（没有选中项）就回列表页。 */
function backFromAdd() { if (!selId.value) toList(); else back() }
</script>

<template>
  <div ref="shellEl" class="pv" data-testid="plugins-hub">
    <section class="wb-main pv-main" data-testid="plugins-main" :data-view="overview ? 'overview' : view.v">
      <!-- 读取中 / 读取失败：替换主区内容本身 -->
      <div v-if="!list && !failed" class="pv-skel" aria-busy="true" :aria-label="pt('plugins.loading')"><span v-for="i in 5" :key="i" class="pv-skel-row" /></div>
      <div v-else-if="failed" class="pv-center" role="alert" data-testid="plugins-load-failed">
        <p>{{ pt('plugins.loadFailed') }}</p>
        <button type="button" class="wb-btn" @click="load">{{ pt('plugins.retry') }}</button>
      </div>

      <!-- 列表页：全部 | 已下载 -->
      <PluginsOverview
        v-else-if="overview" v-model:tab="tab" v-model:query="query" v-model:category="findCat"
        :groups="groups" :placed="placedGroups" :need-count="needCount" :catalog="catalog" :focus-find="findFocus"
        @pick="pick" @install="installListing" @install-url="installUrl" @add-url="addUrl" @own="(w) => show({ v: w })" @act="(id, a) => act(a, id)"
      />

      <!-- 某一项的详情，或某个流程 -->
      <template v-else>
        <div class="pv-top">
          <div class="pv-col" :class="{ flow: inFlow }">
            <nav class="pv-crumb" :aria-label="pt('plugins.crumb')" data-testid="plugins-crumb">
              <button type="button" data-testid="plugins-crumb-root" @click="toList">{{ pt('plugins.nav') }}</button>
              <span class="sep" aria-hidden="true">/</span>
              <span class="cur" aria-current="page">{{ crumb }}</span>
            </nav>
          </div>
        </div>
        <div class="pv-scroll">
          <div class="pv-col" :class="{ flow: inFlow }" data-testid="plugins-column">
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
        </div>
        <!-- 流程的动作栏：只在流程视图出现，位置固定在主区底部，与上面同一列 -->
        <footer v-show="inFlow" class="pv-foot" data-testid="plugins-foot"><div ref="footEl" class="pv-col flow pv-foot-in"></div></footer>
      </template>
    </section>
  </div>
</template>

<style>
/* 插件页的那一列：列表页、详情、流程共用。880 = 两列网格每格 434（图标 36 + 名称与一句描述约 20 个汉字 + 「添加」按钮）+ 间距 12；
   详情里风险档位表一行（档位名 + 四段选择）在 880 内不换行。流程视图的标题与正文自带 18px 内边距，列放宽 36，让文字左缘与面包屑、列表对齐。 */
.pv .pv-col { width: 100%; max-width: 880px; margin-inline: auto; box-sizing: border-box; }
.pv .pv-col.flow { max-width: 916px; }
</style>

<style scoped>
.pv { display: flex; height: var(--kite-fit-h); min-height: 420px; padding: 12px clamp(12px, 2vw, 24px) 14px; overflow: hidden; background: var(--paper); box-sizing: border-box; }
.pv-main { flex: 1 1 auto; }

.pv-top { flex: none; padding: 14px 24px 0; overflow: hidden; scrollbar-gutter: stable both-edges; }
.pv-crumb { display: flex; align-items: center; gap: 8px; min-height: 28px; color: var(--ink-2); font-size: 13px; }
.pv-col.flow .pv-crumb { padding: 0 18px; }
.pv-crumb button { padding: 2px 6px; margin-left: -6px; border: 0; border-radius: 6px; background: none; color: var(--ink-2); font: inherit; cursor: pointer; }
.pv-crumb button:hover { background: var(--paper-3); color: var(--ink); }
.pv-crumb .sep { color: var(--ink-faint); }
.pv-crumb .cur { min-width: 0; color: var(--ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

.pv-skel { display: grid; gap: 10px; width: 100%; max-width: 880px; margin: 0 auto; padding: 24px; box-sizing: border-box; }
.pv-skel-row { height: 64px; border-radius: 10px; background: linear-gradient(90deg, var(--paper-3), var(--line-2), var(--paper-3)); background-size: 200% 100%; animation: pv-shimmer 1.4s ease-in-out infinite; }
@keyframes pv-shimmer { from { background-position: 100% 0; } to { background-position: -100% 0; } }
.pv-center { flex: 1; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 12px; color: var(--ink-2); font-size: 13px; text-align: center; }
.pv-center p { max-width: 34em; margin: 0; line-height: 1.7; line-break: strict; text-wrap: balance; }

/* 详情与流程：一个滚动体，滚动条贴主区右缘；流程的标题行吸在滚动体顶上，动作栏固定在底部 */
.pv-scroll { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 0 24px; scrollbar-gutter: stable both-edges; }
.pv-scroll :deep(.pph) { position: sticky; top: 0; z-index: 2; background: var(--paper-2); }
.pv-foot { flex: none; padding: 10px 24px; border-top: 1px solid var(--line-2); background: var(--paper-2); overflow: hidden; scrollbar-gutter: stable both-edges; }
.pv-foot-in { display: flex; align-items: center; min-height: 36px; padding: 0 18px; }
/* 动作栏按钮：与工作台按钮（.wb-btn / .wb-btn.primary）同一种；一行只有一个主按钮 */
.pv-foot :deep(button) { display: inline-flex; align-items: center; justify-content: center; min-height: 32px; padding: 6px 14px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2); color: var(--ink-2); font: inherit; font-size: 12.5px; cursor: pointer; transition: border-color .18s, color .18s, background .18s; }
.pv-foot :deep(button:hover:not(:disabled)) { border-color: var(--azure); color: var(--azure); }
.pv-foot :deep(button:disabled) { opacity: .5; cursor: not-allowed; }
.pv-foot :deep(button.primary) { min-width: 120px; background: var(--btn-primary-bg); border-color: var(--btn-primary-line); color: var(--btn-primary-ink); font-weight: 600; }
.pv-foot :deep(button.primary:hover:not(:disabled)) { background: var(--btn-primary-bg-h); border-color: var(--btn-primary-line-h); color: var(--btn-primary-ink-h); }

/* 窄宽度：这一列铺满，两侧只留 12 */
@media (max-width: 760px) {
  .pv { padding: 8px; }
  .pv-top { padding: 10px 12px 0; }
  .pv-scroll { padding: 0 12px; }
  .pv-foot { padding: 8px 12px; }
  .pv-col.flow .pv-crumb, .pv-foot-in { padding: 0; }
}
@media (prefers-reduced-motion: reduce) { .pv-skel-row { animation: none; } }
</style>
