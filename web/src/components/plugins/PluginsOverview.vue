<script setup lang="ts">
// 插件页「全部插件」：已添加的和可添加的在同一页（与编辑器扩展页同一种：已装在上、市场在下、一个搜索框同时筛两部分）。
// 页头与搜索框固定；「已添加」「可添加」两区共用一个滚动体，区头吸顶，不出第二条滚动条；可添加区滚到底按 nextCursor 取下一页。
// 可添加的一行点「添加」（或点这一行）进安装确认视图：运行位置、能做的事、需要的凭据、会访问的地址都要先看清，行内放不下。
// 右上角「添加插件」不是主按钮，是一个菜单：从地址安装 / 接入我自己的服务 / 写一份说明。官方插件在下面的「可添加」区直接加。
// 读取中、读不到、没有结果都替换各区自己的内容；提示一律浮层，不往文档流里插条幅。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { lt } from '../../util/opsFormat'
import type { PluginListing, PluginView } from '../../api/plugins'
import PopupMenu, { type PopupMenuItem } from '../PopupMenu.vue'
import type { AddCategory } from './PluginAddFlow.vue'
import { looksLikeInstallUrl, type PluginCatalogState } from './usePluginCatalog'
import { pluginStatus, pt, railMeta, runOnText, sourceText } from './pluginText'

const props = defineProps<{
  rows: PluginView[]
  total: number
  catalog: PluginCatalogState
  /** 每次加一就把「可添加」区滚到顶上（深链 ?add=find、运维页「添加服务」）。 */
  focusFind: number
}>()
const query = defineModel<string>('query', { required: true })
const category = defineModel<AddCategory>('category', { required: true })
const emit = defineEmits<{ pick: [id: string]; install: [listing: PluginListing]; installUrl: []; addUrl: []; own: [what: 'service' | 'guide'] }>()

const addOpen = ref(false)
const addBtn = ref<HTMLElement | null>(null)
const addItems = computed<PopupMenuItem[]>(() => [
  { label: pt('plugins.add.tab.url'), icon: '/icons/wb/plugin.svg', testid: 'plugins-add-url', onClick: () => emit('addUrl') },
  { label: pt('plugins.own.service'), icon: '/icons/wb/plug-own.svg', testid: 'plugins-add-service', separatorBefore: true, onClick: () => emit('own', 'service') },
  { label: pt('plugins.own.guide'), icon: '/icons/wb/doc.svg', testid: 'plugins-add-guide', onClick: () => emit('own', 'guide') },
])

const iconOf = (p: PluginView) => (p.kind === 'custom_guide' ? '/icons/wb/doc.svg' : p.kind === 'custom_tools' ? '/icons/wb/plug-own.svg' : '/icons/wb/plugin.svg')
const sourceOf = (x: PluginListing) => pt(`plugins.source.${x.source}`)
const cats: AddCategory[] = ['all', 'ops', 'work']
const searching = computed(() => !!query.value.trim())
const isUrl = computed(() => looksLikeInstallUrl(query.value))
const c = props.catalog

// ── 一个滚动体：记住离开时的位置；滚到底取下一页 ──
const scrollEl = ref<HTMLElement | null>(null)
const findEl = ref<HTMLElement | null>(null)
const sentinel = ref<HTMLElement | null>(null)
let io: IntersectionObserver | null = null
onMounted(async () => {
  await nextTick()
  if (scrollEl.value) scrollEl.value.scrollTop = c.scrollTop.value
  io = new IntersectionObserver((es) => { if (es.some((e) => e.isIntersecting)) c.more() }, { root: scrollEl.value, rootMargin: '0px 0px 240px 0px' })
  if (sentinel.value) io.observe(sentinel.value)
  if (props.focusFind) toFind()
})
onBeforeUnmount(() => { io?.disconnect(); c.scrollTop.value = scrollEl.value?.scrollTop ?? 0 })
watch(sentinel, (el, old) => { if (old) io?.unobserve(old); if (el) io?.observe(el) })
watch(() => props.focusFind, () => toFind())
function toFind() {
  void nextTick(() => {
    const box = scrollEl.value, sec = findEl.value
    if (box && sec) box.scrollTop += sec.getBoundingClientRect().top - box.getBoundingClientRect().top
  })
}
</script>

<template>
  <header class="wb-main-head">
    <h2>{{ pt('plugins.all') }}</h2>
    <div class="r">
      <button ref="addBtn" type="button" class="wb-btn" aria-haspopup="menu" :aria-expanded="addOpen" data-testid="plugins-add" @click="addOpen = !addOpen">
        {{ pt('plugins.add') }}<span class="wb-ico" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></span>
      </button>
      <PopupMenu :open="addOpen" :anchor="addBtn" :items="addItems" :label="pt('plugins.add.menu')" testid="plugins-add-menu" @close="addOpen = false" />
    </div>
  </header>

  <div class="pvo-bar">
    <label class="pvo-search">
      <span class="wb-ico" style="--src: url(/icons/wb/search.svg)" aria-hidden="true"></span>
      <input v-model="query" type="search" :placeholder="pt('plugins.find.search')" :aria-label="pt('plugins.find.search')" data-testid="plugins-search" />
    </label>
  </div>

  <div ref="scrollEl" class="pvo-scroll" data-testid="plugins-overview">
    <!-- 已添加 -->
    <section class="pvo-sec" data-testid="plugins-sec-added">
      <h3 class="pvo-sec-h"><span>{{ pt('plugins.find.added') }}</span><span class="cnt">{{ searching ? rows.length : total }}</span></h3>
      <p v-if="!total" class="pvo-none" data-testid="plugins-empty">{{ pt('plugins.find.noneYet') }}</p>
      <p v-else-if="!rows.length" class="pvo-none">{{ pt('plugins.find.noAdded') }}</p>
      <div v-else class="pvo-table" role="table" data-testid="plugins-table">
        <div class="pv-row pvo-head" role="row">
          <span role="columnheader">{{ pt('plugins.col.name') }}</span><span role="columnheader">{{ pt('plugins.col.source') }}</span>
          <span role="columnheader">{{ pt('plugins.col.runOn') }}</span><span role="columnheader">{{ pt('plugins.col.state') }}</span>
          <span role="columnheader">{{ pt('plugins.col.recent') }}</span>
        </div>
        <button v-for="x in rows" :key="x.installId" type="button" class="pv-row" role="row" :data-testid="`plugins-row-${x.installId}`" @click="emit('pick', x.installId)">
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
    </section>

    <!-- 可添加 -->
    <section ref="findEl" class="pvo-sec" data-testid="plugins-sec-available">
      <div class="pvo-sec-h">
        <span>{{ pt('plugins.find.available') }}</span>
        <div v-if="!isUrl" class="pvo-chips" role="group" :aria-label="pt('plugins.add.catLabel')">
          <button v-for="k in cats" :key="k" type="button" class="pvo-chip" :aria-pressed="category === k" :data-testid="`plugins-cat-${k}`" @click="category = k">{{ pt(`plugins.add.cat.${k}`) }}</button>
        </div>
      </div>

      <!-- 搜索框里是安装地址：只给这一行 -->
      <div v-if="isUrl" class="pvo-list">
        <div class="pvo-item" data-testid="plugins-find-url">
          <span class="pv-name">
            <span class="pv-name1"><span class="pv-ico" style="--src: url(/icons/wb/plugin.svg)" aria-hidden="true"></span><b>{{ pt('plugins.find.fromUrl') }}</b></span>
            <span class="pv-sub pvo-url">{{ query.trim() }}</span>
          </span>
          <span class="pv-cell">{{ pt('plugins.source.third_party') }}</span>
          <span class="pvo-act"><button type="button" class="wb-btn" @click="emit('installUrl')">{{ pt('plugins.find.read') }}</button></span>
        </div>
        <p class="pvo-note">{{ pt('plugins.find.fromUrlLine') }}</p>
      </div>

      <!-- 第一页在路上 / 读不到：替换这一区的内容 -->
      <div v-else-if="c.loading.value === 'first'" class="pvo-list" aria-busy="true" :aria-label="pt('plugins.find.loading')" data-testid="plugins-find-loading">
        <span v-for="i in 4" :key="i" class="pvo-skel" />
      </div>
      <div v-else-if="c.failed.value === 'first'" class="pvo-fail" data-testid="plugins-find-failed">
        <span>{{ pt('plugins.find.failed') }}</span>
        <button type="button" class="wb-btn" @click="c.reload()">{{ pt('plugins.retry') }}</button>
      </div>
      <p v-else-if="!c.items.value.length" class="pvo-none">{{ searching ? pt('plugins.find.noAvail') : pt('plugins.find.allAdded') }}</p>

      <div v-else class="pvo-list" role="list">
        <div
          v-for="x in c.items.value" :key="x.id" class="pvo-item" role="listitem" tabindex="0" :class="{ added: !!x.installId }" :data-testid="`plugins-find-${x.id}`"
          @click="x.installId ? emit('pick', x.installId) : emit('install', x)" @keydown.enter.self="x.installId ? emit('pick', x.installId) : emit('install', x)"
        >
          <span class="pv-name">
            <span class="pv-name1"><span class="pv-ico" style="--src: url(/icons/wb/plugin.svg)" aria-hidden="true"></span><b>{{ lt(x.name) }}</b></span>
            <span class="pv-sub">{{ lt(x.description) }}</span>
          </span>
          <span class="pv-cell">{{ sourceOf(x) }}</span>
          <span class="pv-cell pvo-ver">{{ x.version }}</span>
          <span class="pvo-act">
            <span v-if="x.installId" class="wb-tag">{{ pt('plugins.find.isAdded') }}</span>
            <button v-else type="button" class="wb-btn" :data-testid="`plugins-find-add-${x.id}`" @click.stop="emit('install', x)">{{ pt('plugins.find.add') }}</button>
          </span>
        </div>
        <!-- 下一页：在路上时末尾一行骨架；没取到时这一行换成重试 -->
        <span v-if="c.loading.value === 'more'" class="pvo-skel" :aria-label="pt('plugins.find.loadingMore')" />
        <div v-else-if="c.failed.value === 'more'" class="pvo-fail small">
          <span>{{ pt('plugins.find.failedMore') }}</span>
          <button type="button" class="wb-btn" @click="c.more()">{{ pt('plugins.retry') }}</button>
        </div>
        <span v-if="c.next.value" ref="sentinel" class="pvo-sentinel" aria-hidden="true" />
      </div>
    </section>
  </div>
</template>

<style scoped>
.pvo-bar { flex: none; padding: 10px 16px 6px; }
.pvo-search { display: flex; align-items: center; gap: 8px; height: 34px; max-width: 640px; padding: 0 11px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper); color: var(--ink-faint); box-sizing: border-box; }
.pvo-search:focus-within { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.pvo-search input { flex: 1; min-width: 0; border: 0; outline: 0; background: none; font: inherit; font-size: 13px; color: var(--ink); }

/* 一个滚动体：两区上下排，区头吸顶 */
.pvo-scroll { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 0 16px 20px; }
.pvo-sec { position: relative; }
.pvo-sec + .pvo-sec { margin-top: 14px; }
.pvo-sec-h {
  position: sticky; top: 0; z-index: 2; display: flex; align-items: center; gap: 10px; height: 38px; margin: 0; padding: 0 2px;
  background: var(--paper-2); color: var(--ink); font-size: 13px; font-weight: 600;
}
.pvo-sec-h .cnt { color: var(--ink-faint); font-weight: 400; font-variant-numeric: tabular-nums; }
.pvo-chips { display: flex; flex-wrap: wrap; gap: 6px; margin-left: 4px; }
/* 筛选胶囊：与设置 · 守则的场景筛选同一种 */
.pvo-chip { padding: 2px 10px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper); color: var(--ink-2); font: inherit; font-size: 12px; font-weight: 400; white-space: nowrap; cursor: pointer; }
.pvo-chip:hover { border-color: var(--azure-soft); }
.pvo-chip[aria-pressed='true'] { border-color: var(--azure); background: var(--azure-wash); color: var(--azure-ink); }

.pvo-table, .pvo-list { display: flex; flex-direction: column; border: 1px solid var(--line); border-radius: 11px; background: var(--paper-2); overflow: clip; }
/* overflow: clip 而不是 hidden：hidden 会让表格自己成为吸顶的滚动框，表头就不贴着外层滚动体了 */

.pv-row {
  display: grid; grid-template-columns: minmax(0, 1.4fr) 104px minmax(0, 1fr) 96px minmax(0, 1fr); align-items: center; gap: 12px;
  width: 100%; min-height: 56px; padding: 9px 14px; border: 0; border-top: 1px solid var(--line-2); background: none; font: inherit; font-size: 13px; color: var(--ink); text-align: left; cursor: pointer; box-sizing: border-box;
}
.pv-row.pvo-head { position: sticky; top: 38px; z-index: 1; min-height: 0; padding-top: 8px; padding-bottom: 8px; border-top: 0; background: var(--paper-3); color: var(--ink-2); font-size: 11.5px; cursor: default; }
.pvo-table > .pv-row:nth-child(2) { border-top: 0; }
.pv-row:not(.pvo-head):hover { background: var(--paper-3); }
.pv-row:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }

/* 可添加的一行：与已添加表的行同高同字号，末列是「添加」或「已添加」 */
.pvo-item {
  display: grid; grid-template-columns: minmax(0, 2.4fr) 104px 72px 96px; align-items: center; gap: 12px;
  min-height: 56px; padding: 9px 14px; border-top: 1px solid var(--line-2); font-size: 13px; color: var(--ink); cursor: pointer; box-sizing: border-box;
}
.pvo-list > .pvo-item:first-child { border-top: 0; }
.pvo-item:hover { background: var(--paper-3); }
.pvo-item:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.pvo-item.added b { color: var(--ink-2); }
.pvo-act { display: flex; justify-content: flex-end; }
.pvo-act .wb-btn { min-width: 64px; justify-content: center; }
.pvo-ver { font-variant-numeric: tabular-nums; }
.pvo-url { font-family: var(--mono, ui-monospace, monospace); }
.pvo-note { margin: 0; padding: 8px 14px 10px; border-top: 1px solid var(--line-2); color: var(--ink-faint); font-size: 12px; line-height: 1.6; line-break: strict; text-wrap: pretty; }

.pv-name { display: flex; flex-direction: column; gap: 3px; min-width: 0; }
.pv-name1 { display: flex; align-items: center; gap: 7px; min-width: 0; color: var(--ink-2); }
.pv-name1 b { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-weight: 600; color: var(--ink); }
.pv-sub { padding-left: 21px; color: var(--ink-faint); font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pv-cell { min-width: 0; color: var(--ink-2); font-size: 12.5px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pv-state { min-width: 5.5em; justify-content: center; }
.pv-ico { flex: none; width: 14px; height: 14px; background: currentColor; opacity: .75; -webkit-mask: var(--src) center/contain no-repeat; mask: var(--src) center/contain no-repeat; }

.pvo-none { margin: 0; padding: 18px 14px; border: 1px dashed var(--line); border-radius: 11px; color: var(--ink-2); font-size: 12.5px; line-height: 1.6; text-align: center; line-break: strict; text-wrap: balance; }
.pvo-fail { display: flex; align-items: center; justify-content: center; gap: 12px; padding: 16px 14px; border: 1px solid var(--line); border-radius: 11px; color: var(--ink-2); font-size: 12.5px; }
.pvo-fail.small { min-height: 56px; padding: 8px 14px; border: 0; border-top: 1px solid var(--line-2); border-radius: 0; box-sizing: border-box; }
.pvo-skel { display: block; height: 56px; border-top: 1px solid var(--line-2); background: linear-gradient(90deg, var(--paper-3), var(--line-2), var(--paper-3)); background-size: 200% 100%; animation: pvo-shimmer 1.4s ease-in-out infinite; }
.pvo-list > .pvo-skel:first-child { border-top: 0; }
@keyframes pvo-shimmer { from { background-position: 100% 0; } to { background-position: -100% 0; } }
.pvo-sentinel { display: block; height: 1px; }

@media (max-width: 760px) {
  .pvo-bar { padding: 8px 12px 4px; }
  .pvo-scroll { padding: 0 12px 16px; }
  .pv-row { grid-template-columns: minmax(0, 1fr) 96px; }
  .pv-row > :nth-child(2), .pv-row > :nth-child(3), .pv-row > :nth-child(5) { display: none; }
  .pvo-item { grid-template-columns: minmax(0, 1fr) auto; }
  .pvo-item > :nth-child(2), .pvo-item > :nth-child(3) { display: none; }
  .pvo-sec-h { height: auto; min-height: 38px; flex-wrap: wrap; padding: 6px 2px; }
  .pv-row.pvo-head { position: static; }
}
@media (prefers-reduced-motion: reduce) { .pvo-skel { animation: none; } }
</style>
