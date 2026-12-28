<script setup lang="ts">
// 插件页的列表页：标题行右侧「全部 | 已下载」两个页签，下面一个搜索框，两个页签共用、搜索词换页签时保留。
// 版面就是设置内容区那一列（.pv-col），条目两列等宽排；标题行、页签与搜索框固定，下面只有一个滚动体（滚动条贴内容区右缘）。
// 「全部」：官方目录按分类分节（标题 + 一句说明），每项是图标、名称、一句描述，右侧「安装」或「已下载」；搜索时换成一张不分节的结果。
// 「已下载」：需要你处理的单列一节在最上，其余按形态分节（插件 / 自建 · 服务 / 自建 · 说明），节可折叠，每项带「更多」菜单。
// 读取中、读不到、没有结果都替换那一节自己的内容；提示一律浮层，不往文档流里插条幅；节头不吸顶。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { useSettingsUiStore } from '../../stores/settingsUi'
import { lt } from '../../util/opsFormat'
import type { PluginListing, PluginView } from '../../api/plugins'
import PopupMenu, { type PopupMenuItem } from '../PopupMenu.vue'
import WbTabs from '../WbTabs.vue'
import type { AddCategory, CatalogCategory } from './PluginAddFlow.vue'
import type { PluginAct } from './PluginDetail.vue'
import PluginTile from './PluginTile.vue'
import { pluginMenu } from './pluginMenu'
import { CATALOG_CATEGORIES, looksLikeInstallUrl, type PluginCatalogState } from './usePluginCatalog'
import type { HubGroup, ListTab } from './usePluginsHub'
import { pluginStatus, pname, pt, railMeta } from './pluginText'

const props = defineProps<{
  /** 按搜索词筛过的「已下载」各节（不含空节）。 */
  groups: { key: HubGroup; items: PluginView[] }[]
  /** 不受搜索影响的各节（定计数与空节）。 */
  placed: { key: HubGroup; items: PluginView[] }[]
  needCount: number
  catalog: PluginCatalogState
  /** 每次加一就滚到选中的那一类（深链 ?add=find、运维页「添加服务」）。 */
  focusFind: number
  /** 正在找哪一项用的密钥：它的「更多」原地转圈。 */
  waiting: string
}>()
const tab = defineModel<ListTab>('tab', { required: true })
const query = defineModel<string>('query', { required: true })
const category = defineModel<AddCategory>('category', { required: true })
const emit = defineEmits<{ pick: [id: string]; install: [listing: PluginListing]; installUrl: []; addUrl: []; own: [what: 'service' | 'guide']; act: [id: string, act: PluginAct] }>()

const tabs = computed(() => [
  { key: 'all', label: pt('plugins.tab.all') },
  { key: 'installed', label: pt('plugins.tab.installed'), count: props.needCount || undefined, tone: 'near' as const },
])

const addOpen = ref(false)
const addBtn = ref<HTMLElement | null>(null)
const addItems = computed<PopupMenuItem[]>(() => [
  { label: pt('plugins.add.tab.url'), icon: '/icons/wb/plugin.svg', testid: 'plugins-add-url', onClick: () => emit('addUrl') },
  { label: pt('plugins.own.service'), icon: '/icons/wb/plug-own.svg', testid: 'plugins-add-service', separatorBefore: true, onClick: () => emit('own', 'service') },
  { label: pt('plugins.own.guide'), icon: '/icons/wb/doc.svg', testid: 'plugins-add-guide', onClick: () => emit('own', 'guide') },
])

// ── 「已下载」每一项的「更多」：一个菜单，锚在点开的那个按钮上 ──
const rowMenu = ref<{ id: string; el: HTMLElement } | null>(null)
const rowItems = computed<PopupMenuItem[]>(() => {
  const m = rowMenu.value
  const p = m && props.placed.flatMap((g) => g.items).find((x) => x.installId === m.id)
  if (!m || !p) return []
  return pluginMenu(p, (a) => { rowMenu.value = null; emit('act', m.id, a) }, true)
})
const noop = () => {}
const router = useRouter()
const ui = useSettingsUiStore()
function openApp(x: PluginView) { if (x.app) { ui.close(); void router.push(x.app.opens) } }
function openRow(id: string, e: MouseEvent) { rowMenu.value = rowMenu.value?.id === id ? null : { id, el: e.currentTarget as HTMLElement } }

// ── 「已下载」节的折叠：空的自建节默认收起，其余默认展开；记在本次页面里 ──
const folded = ref<Partial<Record<HubGroup, boolean>>>({})
const isFolded = (g: HubGroup, n: number) => folded.value[g] ?? (n === 0 && g !== 'package')
const toggle = (g: HubGroup, n: number) => { folded.value = { ...folded.value, [g]: !isFolded(g, n) } }
const searching = computed(() => !!query.value.trim())
/** 「已下载」要显示的节：需要你处理只在有项时出现；三个形态节总在（空节收起，展开是一句话 + 去处）。搜索时只显示有命中的节。 */
const installedSecs = computed(() => {
  const hit = new Map(props.groups.map((g) => [g.key, g.items]))
  return props.placed
    .filter((g) => (searching.value ? hit.has(g.key) : (g.key !== 'need' && g.key !== 'app') || g.items.length))
    .map((g) => ({ key: g.key, items: searching.value ? hit.get(g.key)! : [...g.items].sort((a, b) => (a.state === 'disabled' ? 1 : 0) - (b.state === 'disabled' ? 1 : 0)), total: g.items.length }))
})
const nothingInstalled = computed(() => props.placed.every((g) => !g.items.length))
const toneOf = (p: PluginView) => { const c = pluginStatus(p).cls; return p.state === 'disabled' ? 'off' : c === 'bad' || c === 'warn' ? c : '' }
const subOf = (p: PluginView) => (p.state === 'disabled' ? `${pt('plugins.state.disabled')} · ${railMeta(p)}` : railMeta(p))

// ── 「全部」 ──
const isUrl = computed(() => looksLikeInstallUrl(query.value))
const c = props.catalog
const cats: AddCategory[] = ['all', ...CATALOG_CATEGORIES]
const shown = computed<CatalogCategory[]>(() => (category.value === 'all' ? CATALOG_CATEGORIES : [category.value]))
const failedOf = (x: PluginListing) => c.installedOf(x)?.state === 'failed'
function openListing(x: PluginListing) { const p = c.installedOf(x); if (p) emit('pick', p.installId); else emit('install', x) }

// ── 一个滚动体：记住离开时的位置；搜索结果滚到底取下一页 ──
const scrollEl = ref<HTMLElement | null>(null)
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
watch(tab, () => { rowMenu.value = null; if (scrollEl.value) scrollEl.value.scrollTop = 0 })
function toFind() {
  void nextTick(() => {
    const box = scrollEl.value
    const sec = box?.querySelector<HTMLElement>(`[data-cat="${category.value}"]`)
    if (box && sec) box.scrollTop += sec.getBoundingClientRect().top - box.getBoundingClientRect().top - 8
  })
}
</script>

<template>
  <div class="pvo">
    <div class="pvo-top">
      <div class="pv-col">
        <header class="pvo-head">
          <h2>{{ pt('plugins.nav') }}</h2>
          <div class="r">
            <button ref="addBtn" type="button" class="wb-btn" aria-haspopup="menu" :aria-expanded="addOpen" data-testid="plugins-add" @click="addOpen = !addOpen">
              {{ pt('plugins.add') }}<span class="wb-ico" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></span>
            </button>
            <PopupMenu :open="addOpen" :anchor="addBtn" :items="addItems" :label="pt('plugins.add.menu')" testid="plugins-add-menu" @close="addOpen = false" />
            <WbTabs v-model="tab" :items="tabs" data-testid="plugins-tabs" />
          </div>
        </header>
        <label class="pvo-search">
          <span class="wb-ico" style="--src: url(/icons/wb/search.svg)" aria-hidden="true"></span>
          <input v-model="query" type="search" :placeholder="pt(tab === 'all' ? 'plugins.search.all' : 'plugins.search.installed')" :aria-label="pt(tab === 'all' ? 'plugins.search.all' : 'plugins.search.installed')" data-testid="plugins-search" />
        </label>
      </div>
    </div>

    <div ref="scrollEl" class="pvo-scroll" data-testid="plugins-overview" :data-tab="tab">
      <div class="pv-col" data-testid="plugins-column">
        <!-- ═══ 全部 ═══ -->
        <template v-if="tab === 'all'">
          <div v-if="!isUrl && !c.unconfigured.value" class="pvo-chips" role="group" :aria-label="pt('plugins.add.catLabel')">
            <button v-for="k in cats" :key="k" type="button" class="pvo-chip" :aria-pressed="category === k" :data-testid="`plugins-cat-${k}`" @click="category = k">{{ pt(k === 'all' ? 'plugins.add.cat.all' : `plugins.cat.${k}`) }}</button>
          </div>

          <!-- 搜索框里是安装地址：只给这一行 -->
          <section v-if="isUrl" class="pvo-sec">
            <div class="pvo-grid one">
              <div class="pvo-item" data-testid="plugins-find-url">
                <PluginTile :name="'+'" />
                <span class="pvo-txt"><b>{{ pt('plugins.find.fromUrl') }}</b><span class="pvo-url">{{ query.trim() }}</span></span>
                <button type="button" class="wb-btn" @click="emit('installUrl')">{{ pt('plugins.find.read') }}</button>
              </div>
            </div>
            <p class="pvo-note">{{ pt('plugins.find.fromUrlLine') }}</p>
          </section>

          <!-- 没有设置插件目录：说明原因与下一步 -->
          <section v-else-if="c.unconfigured.value" class="pvo-sec">
            <div class="pvo-empty" data-testid="plugins-find-unconfigured">
              <p>{{ pt('plugins.find.unconfigured') }}</p>
              <button type="button" class="wb-btn" @click="emit('addUrl')">{{ pt('plugins.add.tab.url') }}</button>
            </div>
          </section>

          <!-- 搜索：一张不分节的结果，滚到底取下一页 -->
          <section v-else-if="c.searching()" class="pvo-sec" data-testid="plugins-find-results">
            <div v-if="c.results.loading === 'first'" class="pvo-grid" aria-busy="true" :aria-label="pt('plugins.find.loading')"><span v-for="i in 4" :key="i" class="pvo-skel" /></div>
            <div v-else-if="c.results.failed === 'first'" class="pvo-fail" data-testid="plugins-find-failed"><span>{{ pt('plugins.find.failed') }}</span><button type="button" class="wb-btn" @click="c.more()">{{ pt('plugins.retry') }}</button></div>
            <p v-else-if="!c.results.items.length" class="pvo-none">{{ pt('plugins.find.noMatch') }}</p>
            <template v-else>
              <div class="pvo-grid" role="list">
                <div v-for="x in c.results.items" :key="x.name" class="pvo-item" role="listitem" tabindex="0" :class="{ added: !!c.installedId(x), failed: failedOf(x) }" :data-testid="`plugins-find-${x.name}`" @click="openListing(x)" @keydown.enter.self="openListing(x)">
                  <PluginTile :name="lt(x.displayName)" :icon-sha256="x.iconSha256" />
                  <span class="pvo-txt"><b>{{ lt(x.displayName) }}<em v-if="x.app" class="pvo-app">{{ pt('apps.badge') }}</em></b><span>{{ lt(x.description) }}</span></span>
                  <template v-if="c.installedId(x)">
                    <span v-if="failedOf(x)" class="pvo-mark" data-tone="bad" :data-testid="`plugins-find-state-${x.name}`">{{ pt('plugins.state.failed') }}</span>
                    <span v-else class="pvo-mark" :data-testid="`plugins-find-state-${x.name}`"><span class="wb-ico" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></span>{{ pt('plugins.mark.installed') }}</span>
                  </template>
                  <button v-else type="button" class="wb-btn" :data-testid="`plugins-find-add-${x.name}`" @click.stop="emit('install', x)">{{ pt('plugins.add.install') }}</button>
                </div>
                <span v-if="c.results.loading === 'more'" class="pvo-skel" :aria-label="pt('plugins.find.loadingMore')" />
              </div>
              <div v-if="c.results.failed === 'more'" class="pvo-fail small"><span>{{ pt('plugins.find.failedMore') }}</span><button type="button" class="wb-btn" @click="c.more()">{{ pt('plugins.retry') }}</button></div>
              <span v-if="c.results.next" ref="sentinel" class="pvo-sentinel" aria-hidden="true" />
            </template>
          </section>

          <!-- 分节：分类标题 + 一句说明，条目两列 -->
          <template v-else>
            <section v-for="k in shown" :key="k" class="pvo-sec" :data-cat="k" :data-testid="`plugins-sec-${k}`">
              <h3 class="pvo-cat">{{ pt(`plugins.cat.${k}`) }}</h3>
              <p class="pvo-catline">{{ pt(`plugins.cat.${k}.line`) }}</p>
              <div v-if="c.sections[k].loading === 'first'" class="pvo-grid" aria-busy="true" :aria-label="pt('plugins.find.loading')" data-testid="plugins-find-loading"><span v-for="i in 4" :key="i" class="pvo-skel" /></div>
              <div v-else-if="c.sections[k].failed === 'first'" class="pvo-fail" data-testid="plugins-find-failed"><span>{{ pt('plugins.find.failed') }}</span><button type="button" class="wb-btn" @click="c.more(k)">{{ pt('plugins.retry') }}</button></div>
              <p v-else-if="!c.sections[k].items.length" class="pvo-none">{{ pt('plugins.find.catEmpty') }}</p>
              <template v-else>
                <div class="pvo-grid" role="list">
                  <div v-for="x in c.sections[k].items" :key="x.name" class="pvo-item" role="listitem" tabindex="0" :class="{ added: !!c.installedId(x), failed: failedOf(x) }" :data-testid="`plugins-find-${x.name}`" @click="openListing(x)" @keydown.enter.self="openListing(x)">
                    <PluginTile :name="lt(x.displayName)" :icon-sha256="x.iconSha256" />
                    <span class="pvo-txt"><b>{{ lt(x.displayName) }}<em v-if="x.app" class="pvo-app">{{ pt('apps.badge') }}</em></b><span>{{ lt(x.description) }}</span></span>
                    <template v-if="c.installedId(x)">
                      <span v-if="failedOf(x)" class="pvo-mark" data-tone="bad" :data-testid="`plugins-find-state-${x.name}`">{{ pt('plugins.state.failed') }}</span>
                      <span v-else class="pvo-mark" :data-testid="`plugins-find-state-${x.name}`"><span class="wb-ico" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></span>{{ pt('plugins.mark.installed') }}</span>
                    </template>
                    <button v-else type="button" class="wb-btn" :data-testid="`plugins-find-add-${x.name}`" @click.stop="emit('install', x)">{{ pt('plugins.add.install') }}</button>
                  </div>
                  <span v-if="c.sections[k].loading === 'more'" class="pvo-skel" :aria-label="pt('plugins.find.loadingMore')" />
                </div>
                <div v-if="c.sections[k].failed === 'more'" class="pvo-fail small"><span>{{ pt('plugins.find.failedMore') }}</span><button type="button" class="wb-btn" @click="c.more(k)">{{ pt('plugins.retry') }}</button></div>
                <button v-else-if="c.sections[k].next && c.sections[k].loading !== 'more'" type="button" class="pvo-more" :data-testid="`plugins-more-${k}`" @click="c.more(k)">{{ pt('plugins.find.more') }}</button>
              </template>
            </section>
          </template>
        </template>

        <!-- ═══ 已下载 ═══ -->
        <template v-else>
          <p v-if="searching && !groups.length" class="pvo-none">{{ pt('plugins.installed.noMatch') }}</p>
          <section v-for="g in installedSecs" :key="g.key" class="pvo-sec" :data-testid="`plugins-group-${g.key}`">
            <h3 class="pvo-gh">
              <button type="button" :aria-expanded="!isFolded(g.key, g.total)" @click="toggle(g.key, g.total)">
                <span>{{ pt(`plugins.group.${g.key}`) }}</span><span class="cnt" :data-tone="g.key === 'need' ? 'near' : undefined">{{ searching ? g.items.length : g.total }}</span>
                <span class="wb-ico pvo-chev" :class="{ shut: isFolded(g.key, g.total) }" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></span>
              </button>
            </h3>
            <template v-if="!isFolded(g.key, g.total)">
              <!-- 空节：一句话 + 去处（替换这一节的内容，不是插入的提示） -->
              <div v-if="!g.items.length" class="pvo-empty" :data-testid="g.key === 'package' && nothingInstalled ? 'plugins-empty' : undefined">
                <template v-if="g.key === 'package'">
                  <p>{{ pt('plugins.installed.empty') }}</p>
                  <button type="button" class="wb-btn" data-testid="plugins-browse" @click="tab = 'all'"><span class="wb-ico" style="--src: url(/icons/wb/plugin.svg)" aria-hidden="true"></span>{{ pt('plugins.installed.browse') }}</button>
                </template>
                <template v-else>
                  <p>{{ pt(g.key === 'custom_tools' ? 'plugins.installed.emptyTools' : 'plugins.installed.emptyGuide') }}</p>
                  <button type="button" class="wb-btn" @click="emit('own', g.key === 'custom_tools' ? 'service' : 'guide')">{{ pt(g.key === 'custom_tools' ? 'plugins.own.service' : 'plugins.own.guide') }}</button>
                </template>
              </div>
              <div v-else class="pvo-grid" role="list">
                <div
                  v-for="x in g.items" :key="x.installId" class="pvo-item mine" role="listitem" tabindex="0" :class="{ off: x.state === 'disabled' }" :data-tone="toneOf(x)"
                  :data-testid="`plugins-row-${x.installId}`" :title="pname(x)" @click="emit('pick', x.installId)" @keydown.enter.self="emit('pick', x.installId)"
                >
                  <PluginTile :name="pname(x)" :kind="x.kind" :icon-sha256="x.iconSha256" />
                  <span class="pvo-txt"><b>{{ pname(x) }}<em v-if="x.app" class="pvo-app">{{ pt('apps.badge') }}</em></b><span class="pvo-sub">{{ subOf(x) }}</span></span>
                  <button v-if="x.app && x.state !== 'disabled'" type="button" class="wb-btn" :data-testid="`plugins-row-open-${x.installId}`" @click.stop="openApp(x)">{{ pt('apps.open') }}</button>
                  <button
                    v-if="pluginMenu(x, noop, true).length" type="button" class="pvo-kebab wb-wait" :aria-busy="waiting === x.installId || undefined" aria-haspopup="menu" :aria-expanded="rowMenu?.id === x.installId" :aria-label="pt('plugins.act.more')"
                    :data-testid="`plugins-row-more-${x.installId}`" @click.stop="openRow(x.installId, $event)"
                  ><span class="wb-ico" style="--src: url(/icons/wb/more.svg)" aria-hidden="true"></span></button>
                </div>
              </div>
            </template>
          </section>
          <PopupMenu :open="!!rowMenu" :anchor="rowMenu?.el ?? null" :items="rowItems" :label="pt('plugins.act.more')" testid="plugins-row-menu" @close="rowMenu = null" />
        </template>
      </div>
    </div>
  </div>
</template>

<style scoped>
.pvo { flex: 1 1 auto; min-height: 0; display: flex; flex-direction: column; }
/* 固定区：标题行 + 搜索框；与下面的滚动体同一列、同左缘（左右内边距由设置 · 插件外壳给） */
.pvo-top { flex: none; padding: 16px var(--sp-x, 22px) 10px; scrollbar-gutter: stable; overflow: hidden; }
.pvo-head { display: flex; align-items: center; gap: 12px; min-height: 34px; }
.pvo-head h2 { margin: 0; font-size: 15px; font-weight: 600; color: var(--ink); }
.pvo-head .r { margin-left: auto; display: flex; align-items: center; gap: 10px; }
.pvo-search { display: flex; align-items: center; gap: 8px; height: 36px; margin-top: 14px; padding: 0 12px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); color: var(--ink-faint); box-sizing: border-box; }
.pvo-search:focus-within { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.pvo-search input { flex: 1; min-width: 0; border: 0; outline: 0; background: none; font: inherit; font-size: 13px; color: var(--ink); }

/* 一个滚动体：滚动条贴内容区右缘，只在右侧留位 */
.pvo-scroll { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 4px var(--sp-x, 22px) 24px; scrollbar-gutter: stable; }

.pvo-chips { display: flex; flex-wrap: wrap; gap: 6px; margin: 2px 0 6px; }
/* 分类胶囊：与设置 · 守则的场景筛选同一种 */
.pvo-chip { padding: 3px 11px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper); color: var(--ink-2); font: inherit; font-size: 12px; white-space: nowrap; cursor: pointer; }
.pvo-chip:hover { border-color: var(--azure-soft); }
.pvo-chip[aria-pressed='true'] { border-color: var(--azure); background: var(--azure-wash); color: var(--azure-ink); }

.pvo-sec { margin-top: 22px; }
.pvo-cat { margin: 0; font-size: 15px; font-weight: 600; color: var(--ink); }
.pvo-catline { margin: 4px 0 10px; color: var(--ink-2); font-size: 12.5px; line-height: 1.6; line-break: strict; text-wrap: pretty; }

/* 两列等宽网格（设置弹框 1280 宽时每格约 500）；内容区窄于 620 时一列 */
.pvo-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 4px 12px; }
.pvo-grid.one { grid-template-columns: minmax(0, 1fr); }
.pvo-item {
  display: flex; align-items: center; gap: 12px; min-width: 0; min-height: 64px; padding: 10px 12px; border-radius: 10px;
  color: var(--ink); cursor: pointer; box-sizing: border-box; transition: background .15s;
}
.pvo-item:hover { background: var(--paper-3); }
.pvo-item:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.pvo-txt { flex: 1 1 auto; min-width: 0; display: flex; flex-direction: column; gap: 3px; }
.pvo-txt b { font-size: 13.5px; font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pvo-txt > span { color: var(--ink-2); font-size: 12.5px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pvo-item .wb-btn { flex: none; min-width: 64px; justify-content: center; }
.pvo-app { margin-left: 6px; padding: 0 6px; border: 1px solid var(--azure-soft); border-radius: 5px; color: var(--azure-ink); font-size: 11px; font-style: normal; font-weight: 500; vertical-align: 1px; }
.pvo-mark { flex: none; display: inline-flex; align-items: center; gap: 4px; padding: 2px 9px; border: 1px solid var(--line); border-radius: 999px; color: var(--ink-2); font-size: 12px; white-space: nowrap; }
.pvo-mark .wb-ico { width: 12px; height: 12px; }
.pvo-mark[data-tone='bad'] { border-color: color-mix(in srgb, var(--vermilion) 40%, transparent); color: var(--verm-ink); }
.pvo-url { font-family: var(--mono, ui-monospace, monospace); }
.pvo-note { margin: 6px 12px 0; color: var(--ink-faint); font-size: 12px; line-height: 1.6; line-break: strict; text-wrap: pretty; }
.pvo-more { display: block; margin: 6px 0 0 12px; padding: 4px 8px; border: 0; border-radius: 7px; background: none; color: var(--azure-ink); font: inherit; font-size: 12.5px; cursor: pointer; }
.pvo-more:hover { background: var(--azure-wash); }

/* 已下载：节头可折叠；每项右侧「更多」 */
.pvo-gh { margin: 0 0 6px; }
.pvo-gh button { display: inline-flex; align-items: center; gap: 8px; padding: 2px 4px 2px 0; border: 0; background: none; color: var(--ink); font: inherit; font-size: 15px; font-weight: 600; cursor: pointer; }
.pvo-gh .cnt { min-width: 18px; padding: 0 6px; border-radius: 999px; background: var(--paper-3); color: var(--ink-2); font-size: 11.5px; font-weight: 500; line-height: 18px; text-align: center; font-variant-numeric: tabular-nums; }
.pvo-gh .cnt[data-tone='near'] { background: var(--gold-wash); color: var(--gold-ink); }
.pvo-chev { width: 12px; height: 12px; color: var(--ink-faint); transition: transform .18s; }
.pvo-chev.shut { transform: rotate(-90deg); }
.pvo-item.mine.off { opacity: .55; }
.pvo-item.mine[data-tone='warn'] .pvo-sub { color: var(--gold-ink); }
.pvo-item.mine[data-tone='bad'] .pvo-sub { color: var(--verm-ink); }
.pvo-kebab { flex: none; display: inline-flex; align-items: center; justify-content: center; width: 28px; height: 28px; border: 0; border-radius: 7px; background: none; color: var(--ink-2); cursor: pointer; }
.pvo-kebab:hover, .pvo-kebab[aria-expanded='true'] { background: var(--line-2); color: var(--ink); }
.pvo-empty { display: flex; flex-direction: column; align-items: center; gap: 10px; padding: 22px 14px; border: 1px solid var(--line); border-radius: 11px; color: var(--ink-2); font-size: 12.5px; text-align: center; }
.pvo-empty p { margin: 0; line-break: strict; text-wrap: balance; }

.pvo-none { margin: 0; padding: 18px 14px; border: 1px dashed var(--line); border-radius: 11px; color: var(--ink-2); font-size: 12.5px; line-height: 1.6; text-align: center; line-break: strict; text-wrap: balance; }
.pvo-fail { display: flex; align-items: center; justify-content: center; gap: 12px; padding: 16px 14px; border: 1px solid var(--line); border-radius: 11px; color: var(--ink-2); font-size: 12.5px; }
.pvo-fail.small { justify-content: flex-start; padding: 8px 12px; border: 0; }
.pvo-skel { display: block; height: 64px; border-radius: 10px; background: linear-gradient(90deg, var(--paper-3), var(--line-2), var(--paper-3)); background-size: 200% 100%; animation: pvo-shimmer 1.4s ease-in-out infinite; }
@keyframes pvo-shimmer { from { background-position: 100% 0; } to { background-position: -100% 0; } }
.pvo-sentinel { display: block; height: 1px; }

@container (max-width: 620px) {
  .pvo-head { flex-wrap: wrap; }
  .pvo-grid { grid-template-columns: minmax(0, 1fr); }
}
@media (prefers-reduced-motion: reduce) { .pvo-skel { animation: none; } .pvo-chev { transition: none; } }
</style>
