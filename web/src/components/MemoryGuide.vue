<script setup lang="ts">
// 导览地图：记忆星图（画布）+ 定位结果（侧栏）。
// 星图只负责「找到在哪」；读正文仍是在侧栏里勾选条目、明确点「读取所选」。
import { computed, nextTick, ref, watch } from 'vue'
import ChevronRight from './icons/ChevronIcon.vue'
import MemoryGlyph from './icons/MemoryGlyph.vue'
import MemoryConstellation from './MemoryConstellation.vue'
import type { MemoryGuideEntry, MemoryGuideNode } from '../api/memory'
import type { GraphNode } from '../api/memoryGraph'
import { t } from '../i18n'
import { REGION_TONES_DARK, REGION_TONES_LIGHT, regionToneIndex } from '../api/memoryPalette'

const props = defineProps<{ nodes: MemoryGuideNode[]; selected: string; query: string; scene: string }>()
const emit = defineEmits<{ select: [folder: string]; read: [ids: string[]]; browse: [folder: string]; manage: [folder: string] }>()

const checked = ref<string[]>([])
// 层级用轨道表达，不画连线；共享关键词的虚线默认收起，需要时再打开。
const keywordLinks = ref(false)
const stage = ref<InstanceType<typeof MemoryConstellation> | null>(null)
const tip = ref<{ node: GraphNode; x: number; y: number } | null>(null)

const terms = computed(() => props.query.trim().toLocaleLowerCase().split(/\s+/).filter(Boolean))
const filtering = computed(() => Boolean(terms.value.length || props.scene))

function label(value: string) { return value === 'inbox' ? t('memory.library.inbox') : value === 'projects' ? t('memory.library.projects') : value === 'general' ? t('memory.library.general') : value === 'unclassified' ? t('memory.library.unclassified') : value }
function nodeName(folder: string) { return label(props.nodes.find(node => node.folder === folder)?.name ?? folder.split('/').at(-1) ?? folder) }
function entryMatches(entry: MemoryGuideEntry, folder = '') {
  const directoryWords = props.nodes.filter(node => node.directory && (folder === node.folder || folder.startsWith(node.folder + '/'))).flatMap(node => [node.name, node.directory!.purpose ?? '', ...node.directory!.keywords])
  const words = [entry.title, entry.purpose, entry.scene, folder, ...entry.keywords, ...directoryWords].join(' ').toLocaleLowerCase()
  return (!props.scene || entry.scene === props.scene) && terms.value.every(term => words.includes(term))
}
function matches(node: MemoryGuideNode) {
  const words = [node.name, node.folder, ...node.purposes, ...node.scenes, ...node.keywords, ...node.entries.flatMap(entry => [entry.title, entry.purpose, ...entry.keywords])].join(' ').toLocaleLowerCase()
  return (!props.scene || node.scenes.includes(props.scene)) && terms.value.every(term => words.includes(term))
}

/** 不满足当前搜索条件的星点压暗但保留位置——找东西时仍看得见它在整张图里的哪一块。 */
const dimmed = computed(() => {
  const out = new Set<string>()
  if (!filtering.value) return out
  for (const node of props.nodes) {
    const subtreeMatch = matches(node) || props.nodes.some(child => child.folder.startsWith(node.folder + '/') && matches(child))
    if (!subtreeMatch) out.add('region:' + node.folder)
    for (const entry of node.entries) if (!entryMatches(entry, node.folder)) out.add('memory:' + entry.id)
  }
  return out
})
const allDimmed = computed(() => filtering.value && props.nodes.every(node => dimmed.value.has('region:' + node.folder)))
const matchCount = computed(() => props.nodes.reduce((sum, node) => sum + node.entries.filter(entry => entryMatches(entry, node.folder)).length, 0))

const tops = computed(() => props.nodes.filter(node => !node.parent).sort((a, b) => a.folder.localeCompare(b.folder)))
// 图例与面板里的色点和行星同色：浅色、深色两套都给，由样式按主题取。
const toneOf = (folder: string) => {
  const index = regionToneIndex(folder, tops.value.map(node => node.folder))
  return { '--tone-light': REGION_TONES_LIGHT[index], '--tone-dark': REGION_TONES_DARK[index] }
}
const totalMemories = computed(() => tops.value.reduce((sum, node) => sum + node.count, 0))

const selectedNode = computed(() => props.nodes.find(node => node.folder === props.selected))
const breadcrumbs = computed(() => props.selected ? props.selected.split('/').map((_, index, parts) => parts.slice(0, index + 1).join('/')) : [])
const resultNodes = computed(() => props.nodes.filter(node => node.folder === props.selected || node.folder.startsWith(props.selected + '/')))
const resultEntries = computed(() => props.selected ? resultNodes.value.flatMap(node => node.entries.filter(entry => entryMatches(entry, node.folder))) : [])
const chosen = computed(() => checked.value.filter(id => resultEntries.value.some(entry => entry.id === id)))
// 用途只取这个区域自己的说明；汇总自子区域的用途不冒充它的用途。
const regionPurpose = computed(() => {
  const node = selectedNode.value
  if (!node) return ''
  return node.directory?.purpose || (!subRegions.value.length && node.purposes.length === 1 ? node.purposes[0]! : t('memory.library.noPurpose'))
})
const subRegions = computed(() => props.nodes.filter(node => node.parent === props.selected && props.selected))

function select(folder: string, focus = true) {
  emit('select', folder)
  checked.value = []
  if (focus) void nextTick(() => stage.value?.focusFolder(folder))
}
function pickMemory(folder: string, id: string) {
  emit('select', folder)
  checked.value = [id]
}
function check(id: string) { checked.value = checked.value.includes(id) ? checked.value.filter(item => item !== id) : [...checked.value, id] }
function onHover(node: GraphNode | null, x: number, y: number) { tip.value = node ? { node, x, y } : null }
const tipText = computed(() => {
  const node = tip.value?.node
  if (!node) return null
  if (node.kind === 'memory') return { title: node.entry!.title || t('memory.library.untitled'), meta: node.entry!.purpose || label(node.entry!.scene), path: node.folder.split('/').map((_, i, parts) => nodeName(parts.slice(0, i + 1).join('/'))).join(' / ') }
  return { title: label(node.name), meta: node.guide?.directory?.purpose || node.guide?.purposes[0] || t('memory.library.memoryCount', { count: node.count }), path: t('memory.library.memoryCount', { count: node.count }) }
})

watch([() => props.query, () => props.scene], () => { checked.value = [] })
</script>

<template>
  <div class="guide" data-testid="memory-guide">
    <section class="sky" :class="{ 'has-panel': !!selectedNode }" :aria-label="t('memory.graph.label')">
      <MemoryConstellation
        ref="stage"
        :nodes="nodes"
        :selected="selected"
        :checked="chosen"
        :dimmed="dimmed"
        :keyword-links="keywordLinks"
        :root-label="t('memory.graph.root')"
        :label="label"
        :inset-right="selectedNode ? 372 : 0"
        @select-region="folder => select(folder, false)"
        @pick-memory="pickMemory"
        @hover="onHover"
      />

      <header class="sky-top">
        <nav class="sky-crumb" :aria-label="t('memory.library.regionPath')">
          <button type="button" :aria-current="!selected ? 'location' : undefined" @click="select('')"><MemoryGlyph kind="constellation" :size="14" />{{ t('memory.graph.root') }}</button>
          <template v-for="path in breadcrumbs" :key="path"><ChevronRight :size="12" aria-hidden="true" /><button type="button" :aria-current="path === selected ? 'location' : undefined" @click="select(path)">{{ nodeName(path) }}</button></template>
        </nav>
        <div class="sky-tools">
          <button type="button" class="sky-toggle" :aria-pressed="keywordLinks" :title="t('memory.graph.keywordLinks')" @click="keywordLinks = !keywordLinks"><MemoryGlyph kind="link" :size="15" /><span class="sky-toggle-label">{{ t('memory.graph.keywordLinks') }}</span></button>
          <span class="sky-zoom">
            <button type="button" :aria-label="t('memory.graph.zoomOut')" :title="t('memory.graph.zoomOut')" @click="stage?.zoomBy(1 / 1.3)"><MemoryGlyph kind="minus" :size="15" /></button>
            <button type="button" :aria-label="t('memory.graph.zoomIn')" :title="t('memory.graph.zoomIn')" @click="stage?.zoomBy(1.3)"><MemoryGlyph kind="plus" :size="15" /></button>
            <button type="button" :aria-label="t('memory.graph.fit')" :title="t('memory.graph.fit')" @click="stage?.fit()"><MemoryGlyph kind="fit" :size="15" /></button>
          </span>
        </div>
      </header>

      <div v-if="tip && tipText" class="sky-tip" :style="{ left: tip.x + 'px', top: tip.y + 'px' }" role="presentation">
        <strong>{{ tipText.title }}</strong>
        <span>{{ tipText.meta }}</span>
        <small>{{ tipText.path }}</small>
      </div>

      <div v-if="!nodes.length || allDimmed" class="sky-empty" :class="{ 'sky-empty--below': !nodes.length }">
        <MemoryGlyph kind="search" :size="26" />
        <p>{{ t(nodes.length ? 'memory.library.noMatches' : 'memory.library.empty') }}</p>
      </div>

      <footer class="sky-bottom">
        <div class="sky-legend" data-testid="graph-legend" :aria-label="t('memory.graph.regions')">
          <button v-for="node in tops" :key="node.folder" type="button" class="legend-chip" :class="{ on: selected === node.folder || selected.startsWith(node.folder + '/'), faded: dimmed.has('region:' + node.folder) }" :style="toneOf(node.folder)" :data-folder="node.folder" @click="select(node.folder)">
            <i aria-hidden="true"></i><span>{{ label(node.name) }}</span><small>{{ node.count }}</small>
          </button>
        </div>
        <p class="sky-stats">
          <span>{{ t('memory.graph.stats', { regions: nodes.length, memories: totalMemories }) }}</span>
          <span v-if="filtering" class="sky-match">{{ t('memory.graph.matches', { count: matchCount }) }}</span>
          <span class="sky-hint">{{ t(selected ? 'memory.graph.hint' : 'memory.library.chooseRegion') }}</span>
        </p>
      </footer>
    </section>

    <aside class="guide-destination" data-testid="guide-destination" :class="{ open: !!selectedNode }">
      <button v-if="selectedNode" type="button" class="guide-close" :aria-label="t('common.close')" @click="select('')">×</button>
      <template v-if="selectedNode">
        <p class="guide-kicker"><i class="tone-dot" :style="toneOf(selectedNode.folder)" aria-hidden="true"></i>{{ t('memory.library.destination') }}</p>
        <h3>{{ nodeName(selectedNode.folder) }}</h3>
        <p v-if="selectedNode.parent" class="guide-path">{{ selectedNode.folder.split('/').map((_, index, parts) => nodeName(parts.slice(0, index + 1).join('/'))).join(' / ') }}</p>
        <p class="guide-purpose">{{ regionPurpose }}</p>
        <div v-if="selectedNode.scenes.length || selectedNode.keywords.length" class="guide-keywords"><span v-for="keyword in [...new Set([...selectedNode.scenes, ...selectedNode.keywords])].slice(0, 8)" :key="keyword">{{ label(keyword) }}</span></div>
        <div v-if="subRegions.length" class="guide-subregions">
          <button v-for="child in subRegions.slice(0, 6)" :key="child.folder" type="button" @click="select(child.folder)"><MemoryGlyph kind="layers" :size="13" /><span>{{ label(child.name) }}</span><small>{{ child.count }}</small></button>
        </div>
        <div class="guide-result-label"><MemoryGlyph kind="book" :size="14" />{{ t('memory.library.relatedCount', { count: resultEntries.length }) }}</div>
        <div class="guide-entries">
          <label v-for="entry in resultEntries.slice(0, 30)" :key="entry.id" class="guide-entry" :class="{ checked: chosen.includes(entry.id) }"><input type="checkbox" :checked="chosen.includes(entry.id)" @change="check(entry.id)" /><span class="guide-entry-copy"><strong>{{ entry.title || t('memory.library.untitled') }}</strong><span>{{ entry.purpose || label(entry.scene) }}</span><small>{{ t('memory.library.sourceAvailable') }}</small></span></label>
          <p v-if="!resultEntries.length" class="guide-hint">{{ t('memory.library.noMatches') }}</p>
          <p v-if="resultNodes.some(node => node.truncated) || resultEntries.length > 30" class="guide-hint">{{ t('memory.library.moreInFolder') }}</p>
        </div>
        <div class="guide-read-actions">
          <button type="button" class="guide-read" :disabled="!chosen.length" @click="emit('read', chosen)"><MemoryGlyph kind="book" :size="15" />{{ t('memory.library.readSelected', { count: chosen.length }) }}</button>
          <button type="button" @click="emit('browse', selectedNode.folder)">{{ t('memory.library.enterShelf') }}<ChevronRight :size="14" /></button>
        </div>
        <p class="guide-hint guide-reading-hint">{{ t('memory.library.selectiveHint') }}</p>
      </template>
    </aside>
  </div>
</template>

<style scoped>
.guide{position:relative;display:grid;grid-template-columns:minmax(0,1fr);gap:12px;min-width:0}
/* 记忆页里星图吃掉视口剩下的高度（由 MemoryLibrary 给 guide-fill）；单独用时仍按视口比例定高。 */
@media (min-width:901px){.guide.guide-fill{grid-template-rows:minmax(0,1fr)}.guide.guide-fill>.sky{height:auto;min-height:360px}}
.guide button{font:inherit;color:inherit;cursor:pointer}
.guide button:focus-visible{outline:2px solid var(--azure);outline-offset:2px}
.guide button:disabled{opacity:.45;cursor:default}

/* ── 星图舞台：浅色是冷调纸面，深色是夜空；两者都带一层细点阵。 */
.sky{
  --sky-a:#FFFFFF;--sky-b:#F2F6FA;--sky-c:#E7EEF5;--sky-dot:rgba(24,34,46,.07);--sky-glass:rgba(255,255,255,.78);--sky-edge:rgba(24,34,46,.1);
  position:relative;height:clamp(460px,64vh,680px);min-width:0;border-radius:16px;overflow:hidden;border:1px solid var(--sky-edge);
  background:
    radial-gradient(circle at 1px 1px,var(--sky-dot) 1px,transparent 1.3px) 0 0/22px 22px,
    radial-gradient(120% 90% at 28% 18%,var(--sky-a) 0%,var(--sky-b) 52%,var(--sky-c) 100%);
  box-shadow:inset 0 1px 0 rgba(255,255,255,.6),0 18px 40px -28px rgba(var(--shadow-rgb),.35);
}
:root[data-theme='dark'] .sky{
  --sky-a:#172640;--sky-b:#0F1828;--sky-c:#0A111D;--sky-dot:rgba(190,210,235,.06);--sky-glass:rgba(16,25,40,.72);--sky-edge:rgba(160,190,225,.12);
  box-shadow:inset 0 1px 0 rgba(255,255,255,.04),0 24px 60px -30px rgba(0,0,0,.8);
}
.sky-top{position:absolute;top:12px;left:12px;right:12px;display:flex;justify-content:space-between;align-items:flex-start;gap:12px;pointer-events:none}
.sky-top>*{pointer-events:auto}
.sky-crumb,.sky-tools,.sky-zoom{display:flex;align-items:center;gap:2px}
.sky-crumb,.sky-tools{padding:4px;border-radius:10px;background:var(--sky-glass);border:1px solid var(--sky-edge);backdrop-filter:blur(10px);-webkit-backdrop-filter:blur(10px);min-width:0}
.sky-crumb{flex-wrap:wrap;color:var(--ink-faint)}
.sky-crumb button{display:inline-flex;align-items:center;gap:6px;border:0;background:transparent;padding:5px 8px;border-radius:7px;font-size:12px;color:var(--ink-2);max-width:180px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.sky-crumb button:hover,.sky-tools button:hover{background:rgba(var(--scrollbar-rgb),.12)}
.sky-crumb [aria-current]{color:var(--ink);font-weight:600}
.sky-tools{gap:6px;flex-shrink:0}
.sky-tools button{display:inline-flex;align-items:center;justify-content:center;gap:6px;border:0;background:transparent;border-radius:7px;padding:6px 8px;min-height:32px;min-width:32px;font-size:12px;color:var(--ink-2)}
.sky-toggle[aria-pressed='true']{color:var(--azure-ink);background:var(--azure-wash)!important}
.sky-zoom{border-left:1px solid var(--sky-edge);padding-left:4px}
.sky-zoom button{width:30px;padding:6px 0}

.sky-tip{position:absolute;z-index:2;transform:translate(14px,14px);max-width:240px;padding:9px 11px;border-radius:10px;background:var(--sky-glass);border:1px solid var(--sky-edge);backdrop-filter:blur(12px);-webkit-backdrop-filter:blur(12px);box-shadow:0 12px 28px -14px rgba(var(--shadow-rgb),.5);pointer-events:none;display:flex;flex-direction:column;gap:3px}
.sky-tip strong{font-size:13px;font-weight:600;color:var(--ink);overflow-wrap:anywhere}
.sky-tip span{font-size:12px;color:var(--ink-2);line-height:1.5;overflow-wrap:anywhere}
.sky-tip small{font-size:11px;color:var(--ink-faint)}

.sky-empty{position:absolute;inset:0;display:flex;flex-direction:column;align-items:center;justify-content:center;gap:8px;color:var(--ink-faint);font-size:13px;pointer-events:none;text-align:center;padding:24px}
.sky-empty--below{inset:auto 0 0 0;top:calc(50% + 64px);justify-content:flex-start}

.sky-bottom{position:absolute;left:12px;right:12px;bottom:12px;display:flex;justify-content:space-between;align-items:flex-end;gap:16px;pointer-events:none}
.sky-bottom>*{pointer-events:auto}
.sky.has-panel .sky-bottom{right:372px}
.sky.has-panel .sky-hint{display:none}
.sky-legend{display:flex;flex-wrap:nowrap;gap:6px;flex:1 1 auto;min-width:0;overflow-x:auto;scrollbar-width:none;padding:2px;-webkit-mask-image:linear-gradient(90deg,#000 calc(100% - 24px),transparent);mask-image:linear-gradient(90deg,#000 calc(100% - 24px),transparent)}
.sky-legend::-webkit-scrollbar{display:none}
.legend-chip{flex:none}
.legend-chip,.tone-dot{--tone:var(--tone-light)}
:root[data-theme='dark'] .legend-chip,:root[data-theme='dark'] .tone-dot{--tone:var(--tone-dark)}
.tone-dot{background:var(--tone)}
.legend-chip{display:inline-flex;align-items:center;gap:7px;padding:5px 10px 5px 8px;border-radius:999px;border:1px solid var(--sky-edge);background:var(--sky-glass);backdrop-filter:blur(10px);-webkit-backdrop-filter:blur(10px);font-size:12px;color:var(--ink-2);max-width:200px;transition:border-color .15s,color .15s}
.legend-chip i{width:8px;height:8px;border-radius:50%;background:var(--tone);box-shadow:0 0 0 3px color-mix(in srgb,var(--tone) 22%,transparent),0 0 10px var(--tone);flex-shrink:0}
.legend-chip span{overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.legend-chip small{color:var(--ink-faint);font-size:11px}
.legend-chip.on{color:var(--ink);border-color:color-mix(in srgb,var(--tone) 60%,transparent)}
.legend-chip.faded{opacity:.45}
.sky-stats{margin:0;flex:none;max-width:40%;display:flex;flex-direction:column;align-items:flex-end;gap:3px;font-size:11px;color:var(--ink-faint);text-align:end;padding:6px 10px;border-radius:10px;background:var(--sky-glass);backdrop-filter:blur(10px);-webkit-backdrop-filter:blur(10px)}
.sky-stats span{white-space:nowrap;overflow:hidden;text-overflow:ellipsis;max-width:100%}
.sky-stats span:first-child{color:var(--ink-2);font-size:12px}
.sky-match{color:var(--azure-ink)}

/* ── 定位结果：桌面上是浮在星图右侧的玻璃面板，窄屏落到星图下方。 */
.guide-destination{position:absolute;top:60px;right:12px;bottom:12px;width:348px;z-index:3;border:1px solid var(--sky-edge,var(--line));border-radius:14px;background:color-mix(in srgb,var(--paper-2) 86%,transparent);backdrop-filter:blur(16px) saturate(1.2);-webkit-backdrop-filter:blur(16px) saturate(1.2);box-shadow:0 24px 50px -24px rgba(var(--shadow-rgb),.55);padding:20px;display:flex;flex-direction:column;min-width:0;box-sizing:border-box;transition:opacity .2s ease,transform .2s ease}
.guide-destination:not(.open){opacity:0;transform:translateX(12px);pointer-events:none;visibility:hidden}
.guide-close{position:absolute;top:10px;right:10px;width:28px;height:28px;border:0;border-radius:7px;background:transparent;color:var(--ink-faint)!important;font-size:18px!important;line-height:1}
.guide-close:hover{background:rgba(var(--scrollbar-rgb),.12);color:var(--ink)!important}
.guide-kicker{display:flex;align-items:center;gap:8px;margin:0 0 10px;font-size:11px;letter-spacing:.06em;color:var(--ink-faint)}
.guide-kicker i{width:8px;height:8px;border-radius:50%}
.guide-destination h3{font-size:19px;font-weight:600;margin:0 0 4px;letter-spacing:-.2px;overflow-wrap:anywhere}
.guide-path{font-size:12px;color:var(--ink-faint);line-height:1.6;overflow-wrap:anywhere;margin:0 0 12px}
.guide-purpose{font-size:13px;line-height:1.7;color:var(--ink-2);margin:0 0 12px;overflow-wrap:anywhere}
.guide-keywords{display:flex;flex-wrap:wrap;gap:6px}
.guide-keywords span{padding:3px 9px;border-radius:999px;background:var(--paper-3);font-size:11px;color:var(--ink-2)}
.guide-subregions{display:flex;flex-wrap:wrap;gap:6px;margin-top:14px}
.guide-subregions button{display:inline-flex;align-items:center;gap:6px;border:1px solid var(--line);border-radius:8px;background:var(--paper);padding:6px 9px;font-size:12px;color:var(--ink-2);max-width:100%}
.guide-subregions button:hover{border-color:var(--azure-soft);color:var(--ink)}
.guide-subregions span{overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.guide-subregions small{color:var(--ink-faint)}
.guide-result-label{display:flex;align-items:center;gap:6px;font-size:12px;color:var(--ink-faint);margin:18px 0 10px}
.guide-entries{flex:1;min-height:0;overflow:auto;scrollbar-width:thin;margin:0 -4px;padding:0 4px}
.guide-entry{display:flex;gap:10px;align-items:flex-start;padding:11px 12px;margin-bottom:8px;border:1px solid var(--line);border-radius:10px;background:var(--paper);cursor:pointer;min-width:0;transition:border-color .15s,background .15s}
.guide-entry:hover{border-color:var(--azure-soft)}
.guide-entry.checked{border-color:var(--azure-soft);background:var(--azure-wash)}
.guide-entry input{accent-color:var(--azure);margin-top:3px;flex-shrink:0}
.guide-entry-copy{display:flex;flex-direction:column;gap:4px;min-width:0;overflow-wrap:anywhere}
.guide-entry strong{font-size:13px;font-weight:500;line-height:1.5;color:var(--ink)}
.guide-entry-copy>span{font-size:12px;line-height:1.6;color:var(--ink-2)}
.guide-entry small{font-size:11px;color:var(--ink-faint)}
.guide-read-actions{display:flex;flex-wrap:wrap;gap:8px;padding-top:14px}
.guide-read-actions button{display:inline-flex;align-items:center;justify-content:center;gap:6px;border:1px solid var(--line);border-radius:9px;padding:9px 12px;background:var(--paper);font-size:12px;color:var(--ink)}
.guide-read-actions .guide-read{flex:1;background:var(--azure-wash);border-color:var(--azure-soft);color:var(--azure-ink);font-weight:500}
.guide-hint{font-size:12px;color:var(--ink-faint);line-height:1.7;margin:4px 0}
.guide-reading-hint{margin:10px 0 0}

@media (max-width:1100px){.guide-destination{width:310px}.sky.has-panel .sky-bottom{right:334px}}
@media (max-width:900px){
  .sky{height:clamp(400px,calc(100dvh - 52px - var(--kite-banner-h,0px) - 120px),900px)}
  .sky.has-panel .sky-bottom{right:12px}
  .guide-destination{position:relative;inset:auto;width:auto;background:var(--paper-2);backdrop-filter:none;-webkit-backdrop-filter:none;box-shadow:none;border-color:var(--line);transform:none}
  .guide-destination:not(.open){display:none}
  .guide-entries{max-height:360px}
  .sky-toggle-label,.sky-hint{display:none}
  .sky-legend{max-width:none;flex-wrap:nowrap;overflow-x:auto;scrollbar-width:none}
  .sky-legend::-webkit-scrollbar{display:none}
  .sky-bottom{flex-direction:column-reverse;align-items:stretch}
  .sky-stats{max-width:none;align-self:flex-start;align-items:flex-start;flex-direction:row;flex-wrap:wrap;gap:4px 10px;text-align:start}
  .legend-chip{flex-shrink:0}
}
@media (max-width:440px){.sky-crumb button{max-width:110px}}
</style>
