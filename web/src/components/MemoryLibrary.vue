<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import ConfirmDialog from './ConfirmDialog.vue'
import MemoryGuide from './MemoryGuide.vue'
import MemoryFolderTree from './MemoryFolderTree.vue'
import MemoryGlyph from './icons/MemoryGlyph.vue'
import AnchoredPopover from './AnchoredPopover.vue'
import KSelect from './ui/KSelect.vue'
import { buildMemoryGuide, memoryLocation } from '../api/memoryGuide'
import { t } from '../i18n'
import { isMemoryConflict, memoryErrorMessage } from '../i18n/memoryErrors'
import { saveMemoryDirectory, deleteMemoryDirectory, type MemoryDirectory, createMemoryEntry, updateMemoryEntry, exportMemory, forgetMemoryWorkspace, deleteMemoryEntry, type MemoryContext, type MemoryEntry, type MemoryFactProject, type MemoryLibrary } from '../api/memory'

const props = defineProps<{ context: MemoryContext | null; facts: MemoryFactProject[] }>()
const emit = defineEmits<{ changed: [] }>()
const folder = ref('')
const scene = ref('')
const query = ref('')
const editing = ref<MemoryEntry | null>(null)
const formOpen = ref(false)
const regionOpen = ref(false)
const regionPath = ref('')
const regionName = ref('')
const regionPurpose = ref('')
const regionScenes = ref('')
const regionKeywords = ref('')
const regionOriginal = ref<MemoryDirectory | null>(null)
const readIds = ref<string[] | null>(null)
const busy = ref(false)
const error = ref('')
const title = ref('')
const targetFolder = ref('inbox')
const targetScene = ref('unclassified')
const kind = ref<MemoryLibrary['kind']>('note')
const tags = ref('')
const expires = ref('')
// 复核时间界面上不再提供（用户发现问题会主动处理）；已有的值原样保留，不在保存时抹掉。
const reviewAfter = ref('')
const content = ref('')
const expanded = ref<string[]>([])
const purpose = ref('')
// 记住上次看的视图——本机便利，读写失败（隐私模式、禁用存储）就退回星图。
const VIEW_KEY = 'kite.memory.view'
function storedView(): 'map' | 'list' { try { return localStorage.getItem(VIEW_KEY) === 'list' ? 'list' : 'map' } catch { return 'map' } }
const mode = ref<'map' | 'list'>(storedView())
watch(mode, value => { try { localStorage.setItem(VIEW_KEY, value) } catch { /* 存不下就只在这一次有效 */ } })
const moreOpen = ref(false)
const moreBtn = ref<HTMLElement | null>(null)
const moreToggle = () => moreBtn.value
// 菜单项点完即收，焦点同步还给「…」——随后打开的弹框记下的回落点就是它，关弹框时焦点不会掉到 body。
// 被禁用的项（如整理暂不可用）点不动，菜单也不收，让人看得见下面那行原因。点外面 / Esc / Tab 离开由 AnchoredPopover 处理。
function onMenuClick(event: MouseEvent) { const item = (event.target as HTMLElement).closest('button'); if (item && !item.disabled) { moreOpen.value = false; moreToggle()?.focus({ preventScroll: true }) } }
const dialog = ref<HTMLElement | null>(null)
const pending = ref<{ type: 'toggle' | 'delete' | 'workspace' | 'region' | 'evidence'; directory?: MemoryDirectory; entry?: MemoryEntry; machineId?: string; path?: string; index?: number } | null>(null)
const guide = computed(() => props.context?.library ?? buildMemoryGuide(entries.value, props.facts, props.context?.directories))
let previousFocus: HTMLElement | null = null
function closeForm() { if (!busy.value && !pending.value) { formOpen.value = false; regionOpen.value = false } }
function onDialogKey(event: KeyboardEvent) {
  if (pending.value) return
  if(event.key === 'Escape') closeForm()
  if(event.key === 'Tab') {const elements = dialog.value?.querySelectorAll<HTMLElement>('input:not([disabled]),select:not([disabled]),textarea:not([disabled]),button:not([disabled]),summary');const visibleElements = [...(elements ?? [])].filter(element => !element.closest('details:not([open])') || element.tagName === 'SUMMARY');if(!visibleElements.length)return;const first=visibleElements[0],last=visibleElements[visibleElements.length-1];if(event.shiftKey && document.activeElement===first){event.preventDefault();last?.focus()}else if(!event.shiftKey && document.activeElement===last){event.preventDefault();first?.focus()}}
}
watch(() => formOpen.value || regionOpen.value, open => { if(open){const active=document.activeElement as HTMLElement | null;previousFocus=active && active !== document.body && active.isConnected && !active.closest('.library-menu') ? active : moreToggle();window.addEventListener('keydown',onDialogKey);void nextTick(()=>dialog.value?.querySelector<HTMLInputElement>('input:not([disabled])')?.focus({preventScroll:true}))}else{window.removeEventListener('keydown',onDialogKey);previousFocus?.focus?.({preventScroll:true})} })
onBeforeUnmount(()=>window.removeEventListener('keydown',onDialogKey))
function readGuideEntries(ids: string[]) {
  mode.value = 'list'
  readIds.value = ids
  expanded.value = ids
}
function browseFolder(path: string) { folder.value = path; readIds.value = null; mode.value = 'list' }
function chooseFolder(path: string) { folder.value = path; readIds.value = null }
function openRegions(path = folder.value) {
  const node = guide.value.find(node => node.folder === path)
  regionOriginal.value = node?.directory ?? null
  regionPath.value = node?.folder ?? path
  regionName.value = node?.name ?? ''
  regionPurpose.value = node?.directory?.purpose ?? ''
  regionScenes.value = node?.directory?.scenes.join(', ') ?? ''
  regionKeywords.value = node?.directory?.keywords.join(', ') ?? ''
  error.value = ''; regionOpen.value = true
}
function splitWords(value: string) { return value.split(/[,，]/).map(word => word.trim()).filter(Boolean) }
async function saveRegion() {
  if (busy.value || !regionPath.value.trim()) return
  busy.value = true; error.value = ''
  try {
    await saveMemoryDirectory({ folder: regionPath.value.trim(), name: regionName.value.trim(), purpose: regionPurpose.value.trim(), scenes: splitWords(regionScenes.value), keywords: splitWords(regionKeywords.value) }, regionOriginal.value?.revision ?? 0)
    regionOpen.value = false; emit('changed')
  } catch(cause) { error.value = isMemoryConflict(cause) ? t('memory.library.regionConflict') : failureText(cause) }
  finally { busy.value = false }
}
async function applyMutation() {if(!pending.value || busy.value)return;busy.value=true;error.value='';try{const action=pending.value;if(action.type==='toggle' && action.entry)await toggle(action.entry);else if(action.type==='delete' && action.entry)await remove(action.entry);else if(action.type === 'region' && action.directory){try{await deleteMemoryDirectory(action.directory.folder,action.directory.revision);regionOpen.value=false;emit('changed')}catch{error.value=t('memory.library.regionConflict')}}else if(action.type === 'evidence' && action.entry && action.index !== undefined)await removeEvidence(action.entry,action.index);else if(action.machineId && action.path)await forgetWorkspace(action.machineId,action.path);if(!error.value)pending.value=null}finally{busy.value=false}}
const mutationTitle = computed(()=> pending.value?.type === 'evidence' ? t('memory.evidence.confirmTitle') : pending.value?.type === 'toggle' ? t(pending.value.entry?.state==='active'?'memory.disable':'memory.enable') : t('memory.delete'))
const location = memoryLocation
function label(value: string) {
  if (value === 'inbox') return t('memory.library.inbox')
  if (value === 'projects') return t('memory.library.projects')
  if (value === 'general') return t('memory.library.general')
  if (value === 'unclassified') return t('memory.library.unclassified')
  return value
}
// 删依据成功后先用接口返回的那条顶上，等页面重新读到新数据（context 换了）再放手。
const patched = ref<Record<string, MemoryEntry>>({})
watch(() => props.context, () => { patched.value = {} })
const entries = computed(() => (props.context?.entries ?? []).map(entry => patched.value[entry.id] ?? entry))
const folders = computed(() => {
  const paths = new Set<string>(guide.value.map(node => node.folder))
  if (props.facts.length) paths.add('projects')
  for (const entry of entries.value) {
    const parts = location(entry).folder.split('/')
    parts.forEach((_, index) => paths.add(parts.slice(0, index + 1).join('/')))
  }
  return [...paths].sort()
})
// 目录树的条数、待复核数与显示名，都取导览索引（与星图同源）。
const folderCounts = computed(() => Object.fromEntries(guide.value.map(node => [node.folder, node.count])))
const folderNames = computed(() => Object.fromEntries(guide.value.map(node => [node.folder, node.name])))
const totalCount = computed(() => guide.value.filter(node => !node.parent).reduce((sum, node) => sum + node.count, 0))
const folderPath = computed(() => folder.value ? folder.value.split('/').map((_, i, parts) => label(folderNames.value[parts.slice(0, i + 1).join('/')] ?? parts[i]!)).join(' / ') : t('memory.graph.root'))
const scenes = computed(() => [...new Set(guide.value.flatMap(node => node.scenes))].sort())
const sceneOptions = computed(() => [{ value: '', label: t('memory.library.allScenes') }, ...scenes.value.map(value => ({ value, label: label(value) }))])
const kindOptions = computed(() => [{ value: 'note', label: t('memory.library.note') }, { value: 'project', label: t('memory.library.project') }, { value: 'workspace', label: t('memory.library.workspace') }])
const regionOptions = computed(() => [{ value: '', label: t('memory.library.newRegion') }, ...guide.value.map(node => ({ value: node.folder, label: node.folder }))])
const visible = computed(() => entries.value.filter(entry => {
  if (readIds.value) return readIds.value.includes(entry.id)
  const lib = location(entry)
  return (!folder.value || lib.folder === folder.value || lib.folder.startsWith(folder.value + '/')) &&
    (!scene.value || lib.scene === scene.value) &&
    (!query.value.trim() || [lib.title, lib.folder, lib.scene, lib.purpose, ...(lib.tags ?? []), entry.content].join(' ').toLowerCase().includes(query.value.trim().toLowerCase()))
}))
const visibleFacts = computed(() => props.facts.filter(project => readIds.value ? readIds.value.includes(project.id) :
  (!folder.value || folder.value === 'projects') && (!scene.value || scene.value === 'general') &&
  (!query.value.trim() || [project.displayName, ...project.workspaces.map(ws => ws.path)].join(' ').toLowerCase().includes(query.value.trim().toLowerCase()))))
function openForm(entry?: MemoryEntry) {
  editing.value = entry ?? null
  const lib = entry ? location(entry) : { folder: folder.value || 'inbox', scene: scene.value || 'unclassified', kind: 'note' as const }
  purpose.value = lib.purpose ?? ''
  title.value = lib.title ?? ''
  targetFolder.value = lib.folder
  targetScene.value = lib.scene
  kind.value = lib.kind
  tags.value = lib.tags?.join(', ') ?? ''
  expires.value = lib.expiresAt?.slice(0, 10) ?? ''
  reviewAfter.value = lib.reviewAfter?.slice(0, 10) ?? ''
  content.value = entry?.content ?? ''
  error.value = ''
  formOpen.value = true
}
async function save() {
  if (busy.value || !content.value.trim()) return
  busy.value = true; error.value = ''
  try {
    const library: MemoryLibrary = { purpose: purpose.value.trim(), title: title.value.trim(), folder: targetFolder.value.trim(), scene: targetScene.value.trim(), kind: kind.value, tags: tags.value.split(/[,，]/).map(tag => tag.trim()).filter(Boolean), expiresAt: expires.value ? expires.value + 'T23:59:59Z' : null, reviewAfter: reviewAfter.value ? reviewAfter.value + 'T00:00:00Z' : null }
    if (editing.value) await updateMemoryEntry(editing.value.id, { ...(content.value.trim() !== editing.value.content ? { content: content.value.trim() } : {}), library, expectedLibraryVersion: editing.value.libraryVersion ?? 0 })
    else await createMemoryEntry(content.value.trim(), library)
    formOpen.value = false
    emit('changed')
  } catch (cause) {
    error.value = isMemoryConflict(cause) ? t('memory.library.conflict') : failureText(cause)
  } finally { busy.value = false }
}
// 保存被拒时：relay 回了码就说清是哪一项、上限多少；认不出的才用通用说法。
function failureText(cause: unknown) { return memoryErrorMessage(t, cause) ?? t('memory.library.saveFailed') }
async function toggle(entry: MemoryEntry) {
  error.value = ''
  try { await updateMemoryEntry(entry.id, { state: entry.state === 'active' ? 'disabled' : 'active' }); emit('changed') }
  catch (cause) { error.value = failureText(cause) }
}
async function exportAll() { try { const data = await exportMemory(); const url = URL.createObjectURL(new Blob([JSON.stringify(data, null, 2)], { type: 'application/json' })); const link = document.createElement('a'); link.href = url; link.download = 'kite-memory.json'; link.click(); URL.revokeObjectURL(url) } catch { error.value = t('memory.library.saveFailed') } }
async function forgetWorkspace(machineId: string, path: string) { try { await forgetMemoryWorkspace(machineId, path); emit('changed') } catch { error.value = t('memory.library.saveFailed') } }
// 序号是用户点的那一刻、对着当时读到的依据列表选的；版本对不上说明这条刚被改过，
// 此时只重新读取、让用户对着新的列表再选，绝不拿旧序号再提交一次。
async function removeEvidence(entry: MemoryEntry, index: number) {
  try {
    const { removedEvidence: _removed, ...updated } = await updateMemoryEntry(entry.id, { removeEvidence: [index], expectedLibraryVersion: entry.libraryVersion ?? 0 })
    patched.value = { ...patched.value, [updated.id]: updated }
    emit('changed')
  } catch (cause) {
    if (isMemoryConflict(cause)) { pending.value = null; error.value = t('memory.evidence.conflict'); emit('changed') }
    else error.value = failureText(cause)
  }
}
async function remove(entry: MemoryEntry) { try { await deleteMemoryEntry(entry.id); emit('changed') } catch (cause) { error.value = failureText(cause) } }
function toggleDetails(id: string) { expanded.value = expanded.value.includes(id) ? expanded.value.filter(value => value !== id) : [...expanded.value, id] }
</script>

<template>
  <div class="library" :class="mode === 'list' ? 'is-list' : 'is-map'" data-testid="memory-library">
    <!-- 一条工具栏：视图切换、搜索、场景同一行，主动作只留「记一条」；
         导出 / 管理区域 / 整理 / 设置收进「更多」，整理进行中或出错时才在这一行露一个状态。
         页名由顶栏高亮承担，这里只留给读屏用的标题。 -->
    <h2 class="sr-only">{{ t('memory.library.title') }}</h2>
    <div class="library-bar" data-testid="memory-toolbar">
      <div class="library-views" role="group" :aria-label="t('memory.library.view')">
        <button type="button" data-testid="memory-view-map" :aria-pressed="mode === 'map'" :class="{ selected: mode === 'map' }" @click="mode = 'map'"><MemoryGlyph kind="constellation" :size="14" />{{ t('memory.library.map') }}</button>
        <button type="button" data-testid="memory-view-list" :aria-pressed="mode === 'list'" :class="{ selected: mode === 'list' }" @click="mode = 'list'"><MemoryGlyph kind="list" :size="14" />{{ t('memory.library.list') }}</button>
      </div>
      <div class="library-filters" role="search">
        <label class="filter-search"><MemoryGlyph kind="search" :size="15" /><input v-model="query" type="search" :aria-label="t('memory.library.search')" :placeholder="t('memory.library.searchHint')" /></label>
        <div class="filter-scene"><span>{{ t('memory.library.scene') }}</span><KSelect :model-value="scene" :options="sceneOptions" :label="t('memory.library.scene')" testid="memory-scene" @update:model-value="scene = $event as string" /></div>
      </div>
      <div class="library-status"><slot name="status" /></div>
      <div class="library-more">
        <button ref="moreBtn" type="button" class="library-more-toggle" data-testid="memory-more" :aria-controls="moreOpen ? 'memory-more-panel' : undefined" :aria-expanded="moreOpen" :aria-label="t('memory.library.more')" :title="t('memory.library.more')" @click="moreOpen = !moreOpen"><MemoryGlyph kind="more" :size="16" /></button>
        <AnchoredPopover :open="moreOpen" :anchor="moreBtn" placement="bottom-end" role="group" :label="t('memory.library.more')" @close="moreOpen = false">
          <div id="memory-more-panel" class="library-menu" data-testid="memory-more-menu" @click="onMenuClick">
            <slot name="menu-top" />
            <button type="button" data-testid="manage-regions" @click="openRegions()">{{ t('memory.library.manageRegions') }}</button>
            <button type="button" data-testid="memory-export" @click="exportAll">{{ t('memory.export') }}</button>
            <slot name="menu-bottom" />
          </div>
        </AnchoredPopover>
      </div>
      <button type="button" class="library-add" data-testid="memory-add" :aria-label="t('memory.library.add')" @click="openForm()"><MemoryGlyph kind="plus" :size="14" /><span class="library-add-label">{{ t('memory.library.add') }}</span></button>
    </div>
    <p v-if="error && !formOpen && !regionOpen && !pending" role="alert">{{ error }}</p>
    <div class="library-layout" :class="{ 'is-map': mode === 'map' }">
      <aside v-if="mode === 'list'" class="library-folders">
        <MemoryFolderTree :folders="folders" :counts="folderCounts" :names="folderNames" :selected="folder" :total="totalCount" :label="label" @select="chooseFolder" />
      </aside>
      <div class="library-results">
        <MemoryGuide v-show="mode === 'map'" class="guide-fill" :nodes="guide" :selected="folder" :query="query" :scene="scene" @select="chooseFolder" @read="readGuideEntries" @browse="browseFolder" @manage="openRegions" />
        <div v-if="mode === 'list'" class="library-list">
        <header class="library-list-head">
          <h3>{{ folderPath }}</h3>
          <span>{{ t('memory.library.memoryCount', { count: visible.length + visibleFacts.length }) }}</span>
        </header>
        <p v-if="readIds" class="library-read-selection">{{ t('memory.library.selectedCount', { count: readIds.length }) }}<button type="button" @click="readIds = null">{{ t('memory.library.showFolder') }}</button></p>
        <p v-if="!visible.length && !visibleFacts.length" class="library-empty">{{ t('memory.library.empty') }}</p>
        <p v-if="props.context && !props.context.enabled" class="library-empty">{{ t('memory.library.off') }}</p>
        <article v-for="project in visibleFacts" :key="project.id" class="card library-card" :data-project-index="visibleFacts.indexOf(project)" data-testid="memory-project">
          <h3>{{ project.displayName }}</h3><span class="library-meta">{{ t('memory.library.observedProject') }}</span>
          <table class="library-workspaces"><tbody><tr v-for="ws in project.workspaces" :key="ws.machineId + ws.path" :class="{ stale: ws.stale }" data-testid="memory-workspace-row"><td>{{ ws.machineName || t('memory.table.machine') }}</td><td>{{ ws.path }}</td><td><span v-if="ws.stale" data-testid="memory-stale-note">{{ t('memory.stale.machineOffline') }}</span><button type="button" @click="pending = { type: 'workspace', machineId: ws.machineId, path: ws.path }">{{ t('memory.delete') }}</button></td></tr></tbody></table>
        </article>
        <article v-for="entry in visible" :key="entry.id" class="card library-card" :class="{ disabled: entry.state !== 'active', open: expanded.includes(entry.id) }" :data-memory-id="entry.id" data-testid="library-memory">
          <div class="library-card-head">
            <h3>{{ location(entry).title || entry.content.slice(0, 70) }}</h3>
            <span v-if="entry.state !== 'active'" class="state-badge">{{ t('memory.library.disabledBadge') }}</span>
          </div>
          <p v-if="location(entry).purpose" class="library-purpose">{{ location(entry).purpose }}</p>
          <div class="library-chips">
            <span class="chip chip-path">{{ location(entry).folder.split('/').map(part => label(part)).join(' / ') }}</span>
            <span class="chip">{{ label(location(entry).scene) }}</span>
            <span v-for="tag in location(entry).tags ?? []" :key="tag" class="chip chip-tag"># {{ tag }}</span>
          </div>
          <p v-if="entry.state !== 'active'" class="library-meta">{{ t('memory.disabledNote') }}</p>
          <div v-if="expanded.includes(entry.id)" class="library-detail"><p>{{ entry.content }}</p><p class="library-meta">{{ t('memory.library.evidence', { count: entry.evidence.length, reads: entry.readCount ?? 0 }) }}</p><ul v-if="entry.evidence.length" class="library-evidence" data-testid="memory-evidence-list"><li v-for="(item, index) in entry.evidence" :key="index"><span class="library-evidence-text">{{ item.label || t('memory.evidenceUnknown') }}<time v-if="item.at && !item.at.startsWith('0001')"> · {{ item.at.slice(0, 10) }}</time></span><button type="button" class="library-evidence-remove" data-testid="memory-evidence-remove" :aria-label="t('memory.evidence.removeAria', { name: item.label || t('memory.evidenceUnnamed') })" @click="pending = { type: 'evidence', entry, index }">{{ t('memory.evidence.remove') }}</button></li></ul></div>
          <div class="library-actions"><button type="button" class="primary" @click="toggleDetails(entry.id)">{{ expanded.includes(entry.id) ? t('memory.library.collapse') : t('memory.library.read') }}</button><button type="button" @click="openForm(entry)">{{ t('memory.library.organize') }}</button><button type="button" @click="pending = { type: 'toggle', entry }">{{ entry.state === 'active' ? t('memory.disable') : t('memory.enable') }}</button><button type="button" class="danger" @click="pending = { type: 'delete', entry }">{{ t('memory.delete') }}</button></div>
        </article>
        </div>
      </div>
    </div>
    <Teleport to="body">
      <div v-if="formOpen" class="library-modal-mask" @click.self="closeForm"><section ref="dialog" class="library-modal" role="dialog" aria-modal="true" :aria-label="editing ? t('memory.library.organize') : t('memory.library.add')"><div class="library-modal-head"><h2>{{ editing ? t('memory.library.organize') : t('memory.library.add') }}</h2><button type="button" :disabled="busy" :aria-label="t('common.close')" @click="closeForm">×</button></div><p class="library-modal-hint">{{ t('memory.library.customHint') }}</p><p v-if="error" role="alert">{{ error }}</p>
    <form class="library-form" @submit.prevent="save">
      <label class="library-content">{{ t('memory.library.entryTitle') }}<input v-model="title" name="title" maxlength="160" /></label>
      <label>{{ t('memory.library.folder') }}<input v-model="targetFolder" name="folder" required maxlength="240" :placeholder="t('memory.library.folderHint')" list="memory-folders" /></label>
      <datalist id="memory-folders"><option v-for="value in folders" :key="value" :value="value" /></datalist>
      <label>{{ t('memory.library.scene') }}<input v-model="targetScene" name="scene" required maxlength="64" list="memory-scenes" /></label>
      <datalist id="memory-scenes"><option v-for="value in scenes" :key="value" :value="value" /></datalist>
      <label class="library-content">{{ t('memory.library.purpose') }}<input v-model="purpose" name="purpose" maxlength="240" :placeholder="t('memory.library.purposeHint')" /></label>
      <label class="library-content">{{ t('memory.library.tags') }}<input v-model="tags" name="keywords" /></label>
      <label class="library-content">{{ t('memory.library.content') }}<textarea v-model="content" required maxlength="2000" rows="5" /></label>
      <details class="library-content library-advanced"><summary>{{ t('memory.library.validityAndType') }}</summary><div>
        <div class="library-field"><span>{{ t('memory.library.kind') }}</span><KSelect :model-value="kind" :options="kindOptions" :label="t('memory.library.kind')" testid="memory-kind" @update:model-value="kind = $event as typeof kind" /></div>
        <label>{{ t('memory.library.expires') }}<input v-model="expires" type="date" /></label>
      </div></details>
      <p v-if="editing" class="library-content library-modal-hint library-modal-evidence">{{ t('memory.library.evidence', {count: editing.evidence.length, reads: editing.readCount ?? 0}) }} · {{ t('memory.library.keepSource') }}</p>
      <div class="library-actions"><button type="button" :disabled="busy" @click="closeForm">{{ t('common.cancel') }}</button><button type="submit" :disabled="busy || !content.trim()">{{ t('common.save') }}</button></div>
    </form>

      </section></div>
      <div v-if="regionOpen" class="library-modal-mask" @click.self="closeForm">
        <section ref="dialog" class="library-modal" role="dialog" aria-modal="true" :aria-label="t('memory.library.manageRegions')">
          <div class="library-modal-head"><h2>{{ t('memory.library.manageRegions') }}</h2><button type="button" :disabled="busy" :aria-label="t('common.close')" @click="closeForm">×</button></div>
          <p class="library-modal-hint">{{ t('memory.library.regionHint') }}</p>
          <div class="region-picker"><div class="library-field"><span>{{ t('memory.library.chooseRegionLabel') }}</span><KSelect :model-value="regionPath" :options="regionOptions" :disabled="busy" :placeholder="t('memory.library.newRegion')" :label="t('memory.library.chooseRegionLabel')" testid="memory-region" @change="openRegions($event as string)" /></div><button type="button" :disabled="busy" @click="openRegions('')">{{ t('memory.library.newRegion') }}</button></div>
          <p v-if="error" role="alert">{{ error }}</p>
          <form class="library-form" @submit.prevent="saveRegion">
            <label>{{ t('memory.library.folder') }}<input v-model="regionPath" required maxlength="240" :disabled="!!regionOriginal" :placeholder="t('memory.library.folderHint')" /></label>
            <label>{{ t('memory.library.regionName') }}<input v-model="regionName" maxlength="160" /></label>
            <label class="library-content">{{ t('memory.library.purpose') }}<input v-model="regionPurpose" maxlength="240" :placeholder="t('memory.library.purposeHint')" /></label>
            <label>{{ t('memory.library.regionScenes') }}<input v-model="regionScenes" /></label><label>{{ t('memory.library.tags') }}<input v-model="regionKeywords" /></label>
            <p class="library-content library-modal-hint">{{ t('memory.library.regionIdentityHint') }}</p>
            <div class="library-actions region-dialog-actions"><button v-if="regionOriginal" type="button" :disabled="busy" @click="pending = {type: 'region', directory: regionOriginal}">{{ t('memory.delete') }}</button><button type="button" :disabled="busy" @click="closeForm">{{ t('common.cancel') }}</button><button type="submit" :disabled="busy || !regionPath.trim()">{{ t('common.save') }}</button></div>
          </form>
        </section>
      </div>
      <ConfirmDialog :open="!!pending" :title="mutationTitle" :message="pending?.type === 'evidence' ? t('memory.evidence.confirmHint') : pending?.type === 'region' ? t('memory.library.deleteRegionHint') : pending?.type === 'workspace' ? t('memory.library.forgetHint') : pending?.type === 'delete' ? t('memory.library.deleteHint') : t('memory.library.stateHint')" :danger="pending?.type !== 'toggle'" :busy="busy" @cancel="pending = null" @confirm="applyMutation"><p v-if="error" role="alert">{{ error }}</p></ConfirmDialog>
    </Teleport>
  </div>
</template>

<style scoped>
.library { min-width: 0; }
.library-meta { color:var(--ink-faint);font-size:12px;line-height:1.6; }
.library button { border:1px solid var(--line);background:var(--paper-2);color:var(--ink);border-radius:7px;padding:7px 11px;cursor:pointer; }.library button:disabled { opacity:.55;cursor:default; }
.library-filters { display:flex;align-items:center;gap:8px;flex:1 1 360px;min-width:0; }.library label { display:flex;flex-direction:column;gap:5px;font-size:12px; }.library .library-field { display:flex;flex-direction:column;gap:6px;font-size:12px; }.library input,.library select,.library textarea { min-width:0;border:1px solid var(--line);border-radius:6px;background:var(--paper);color:var(--ink);padding:8px;font:inherit; }
.library-layout { display:grid;grid-template-columns:170px minmax(0,1fr);gap:16px; }.library-layout.is-map { grid-template-columns:minmax(0,1fr); }.library-folders { display:flex;flex-direction:column;gap:5px;align-self:start; }.library-folders button { text-align:start;overflow-wrap:anywhere; }.library-folders .selected { border-color:var(--azure);color:var(--azure-ink); }
.library-results { min-width:0; }.library-card { padding:14px;margin-bottom:12px;overflow-wrap:anywhere; }.library-card h3 { font-size:14px;margin:0;font-weight:500;line-height:1.6; }.library-card-head { display:flex;gap:12px;align-items:start;justify-content:space-between; }.library-card.disabled { opacity:.6; }.library-detail { white-space:pre-wrap;line-height:1.7;font-size:14px; }.library-detail ul { padding-inline-start:20px; }.library-detail .library-evidence { list-style:none;padding-inline-start:0;margin:8px 0 0; }.library-evidence li { display:flex;align-items:baseline;gap:10px;padding:2px 0; }.library-evidence-text { min-width:0;flex:1 1 auto;overflow-wrap:anywhere; }.library .library-evidence-remove { flex:none;border-color:transparent;background:none;color:var(--ink-faint);padding:2px 6px;font-size:12px;white-space:nowrap;opacity:0; }.library-evidence li:hover .library-evidence-remove,.library .library-evidence-remove:focus-visible { opacity:1; }.library .library-evidence-remove:hover { color:var(--vermilion);border-color:var(--line); }.library .library-evidence-remove:focus-visible { outline:2px solid var(--azure);outline-offset:1px;opacity:1; }@media(hover:none) { .library .library-evidence-remove { opacity:1; } }.library-actions { display:flex;flex-wrap:wrap;gap:8px;margin-top:10px; }.library-empty { font-size:13px;color:var(--ink-faint);line-height:1.6; }.library-form { display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:12px;border:0;padding:0;margin:0; }.library-content,.library-form .library-actions { grid-column:1/-1; }.library-workspaces { table-layout:fixed;width:100%;font-size:12px; }.library-workspaces td { overflow-wrap:anywhere;padding:8px 4px; }.stale { opacity:.6; }
@media(max-width:900px) { .library-layout { grid-template-columns:minmax(0,1fr); }.library-folders { flex-direction:row;flex-wrap:wrap; }.library-form { grid-template-columns:1fr; }}
.library-purpose{font-size:13px;color:var(--ink-2);line-height:1.7}.library-modal-mask{position:fixed;inset:0;z-index:var(--z-dialog);display:flex;align-items:center;justify-content:center;padding:24px;background:rgba(var(--mask-rgb),.45)}.library-modal{width:min(760px,100%);max-height:calc(100dvh - 48px);overflow:auto;padding:24px;background:var(--paper-2);border:1px solid var(--line);border-radius:14px;box-shadow:0 24px 60px -16px rgba(var(--shadow-rgb),.4)}.library-modal-head{display:flex;justify-content:space-between;align-items:center;margin-bottom:8px;gap:12px}.library-modal-head h2{font-size:18px;margin:0}.library-modal button{font:inherit;border:1px solid var(--line);background:var(--paper-3);color:var(--ink);border-radius:8px;padding:8px 12px;cursor:pointer}.library-modal-hint{color:var(--ink-faint);font-size:13px;margin-bottom:20px;line-height:1.7}.library-modal label{display:flex;flex-direction:column;gap:6px;font-size:12px}.library-modal input,.library-modal select,.library-modal textarea{width:100%;min-width:0;padding:9px;background:var(--paper);border:1px solid var(--line);border-radius:7px;color:var(--ink);font:inherit}.library-modal .library-actions{justify-content:flex-end}.library-modal .library-actions button[type="submit"]{background:var(--azure-wash);border-color:var(--azure-soft);color:var(--azure-ink)}.library-modal :disabled{opacity:.5;cursor:default}@media(max-width:900px){.library-modal-mask{padding:12px}.library-modal{max-height:calc(100dvh - 24px);padding:18px}.library-modal .library-form{grid-template-columns:1fr}}

.library-read-selection{display:flex;align-items:center;gap:12px;font-size:12px;color:var(--ink-2)}.region-picker{display:flex;align-items:end;gap:12px;margin-bottom:20px}.region-picker .library-field{flex:1}.region-picker button,.region-dialog-actions button{padding:8px 12px;border:1px solid var(--line);border-radius:7px;background:var(--paper);color:var(--ink);font:inherit;cursor:pointer}.region-dialog-actions{justify-content:flex-end}.region-dialog-actions button:first-child:not(:nth-last-child(2)){margin-right:auto}

.library-advanced{padding:12px 0;border-top:1px solid var(--line);font-size:12px;color:var(--ink-2)}.library-advanced summary{cursor:pointer}.library-advanced>div{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:12px;margin-top:14px}.library-modal-evidence{font-size:11px;margin:0}.library-advanced summary:focus-visible{outline:2px solid var(--azure);outline-offset:4px}
@media(max-width:600px){.library-advanced>div{grid-template-columns:1fr}}

/* 列表模式：固定高度的左右两栏，目录与内容各自滚动，整页不跟着滚。 */
/* 高度不靠脚本量：记忆页本身钉在视口剩余高度（MemoryView），图书馆在列表模式下是一根 flex 列，
   页头、页签、筛选条按内容高，两栏那一行吃掉剩下的全部高度。滚动只发生在两栏里面，外层谁都不滚。
   此前这里用脚本量「最近的滚动祖先」再回写高度，而那个祖先的高度恰恰由这一行撑出来——自己量自己，
   结果是两栏提前收尾、下面空一大块，目录栏又溢出这一行，把外层也撑得滚了起来。 */
.library-layout:not(.is-map){grid-template-columns:260px minmax(0,1fr);grid-template-rows:minmax(0,1fr);height:clamp(460px,68vh,760px)}
.library-layout:not(.is-map)>.library-folders,.library-layout:not(.is-map)>.library-results{min-height:0;overflow:auto;scrollbar-width:thin;scrollbar-gutter:stable}
.library-layout:not(.is-map)>.library-folders{display:block;align-self:stretch;padding:10px 8px 10px 14px;border:1px solid var(--line);border-radius:14px;background:var(--paper-2)}
@media(min-width:901px){
  .library.is-list,.library.is-map{flex:1 1 0;min-height:0;display:flex;flex-direction:column}
  .library.is-list>*,.library.is-map>*{flex-shrink:0}
  .library.is-list>.library-layout{flex:1 1 0;height:auto;min-height:300px}
  /* 地图同理：星图吃掉剩下的高度，不再固定一个视口比例、底下空一截。 */
  .library.is-map>.library-layout{flex:1 1 0;min-height:360px;grid-template-rows:minmax(0,1fr)}
  .library.is-map>.library-layout>.library-results{display:flex;flex-direction:column;min-height:0}
  .library.is-map>.library-layout>.library-results>.guide{flex:1 1 0;min-height:0}
}
.library-list-head{position:sticky;top:0;z-index:1;display:flex;align-items:baseline;justify-content:space-between;gap:12px;padding:4px 2px 12px;margin-bottom:4px;background:var(--paper);border-bottom:1px solid var(--line)}
.library-list-head h3{margin:0;font-size:15px;font-weight:600;color:var(--ink);overflow-wrap:anywhere}
.library-list-head span{flex-shrink:0;font-size:12px;color:var(--ink-faint)}
.library-list{padding-right:8px}
@media(max-width:900px){.library-layout:not(.is-map){height:auto;grid-template-columns:minmax(0,1fr)}.library-layout:not(.is-map)>.library-results{overflow:visible}.library-layout:not(.is-map)>.library-folders{max-height:260px}}

/* 列表卡片：标题 + 用途，下方一行目录 / 场景 / 关键词的小标签；操作收成轻量文字按钮。 */
.library-list .library-card{padding:16px 18px;margin-bottom:10px;border-radius:12px;transition:border-color .15s,box-shadow .15s}
.library-list .library-card:hover{border-color:var(--azure-soft)}
.library-list .library-card.open{border-color:var(--azure-soft);box-shadow:0 10px 28px -20px rgba(var(--shadow-rgb),.5)}
.library-list .library-card h3{font-size:14px;font-weight:600;flex:1;min-width:0}
.library-list .library-card-head{align-items:center;gap:8px}
.library-list .state-badge{padding:2px 8px;border-radius:999px;font-size:11px;line-height:1.6}
.library-list .state-badge{background:var(--paper-3);color:var(--ink-faint)}
.library-list .library-purpose{margin:6px 0 0;font-size:13px;color:var(--ink-2)}
.library-chips{display:flex;flex-wrap:wrap;gap:6px;margin-top:10px}
.library-chips .chip{padding:2px 9px;border-radius:999px;background:var(--paper-3);font-size:11px;line-height:1.7;color:var(--ink-2);max-width:100%;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.library-chips .chip-path{background:var(--azure-wash);color:var(--azure-ink)}
.library-chips .chip-tag{background:transparent;border:1px solid var(--line);color:var(--ink-faint)}
.library-list .library-actions{gap:4px;margin-top:12px;padding-top:10px;border-top:1px dashed var(--line)}
.library-list .library-actions button{border:0;background:transparent;padding:5px 10px;font-size:12px;color:var(--ink-2);border-radius:7px}
.library-list .library-actions button:hover{background:rgba(var(--scrollbar-rgb),.1);color:var(--ink)}
.library-list .library-actions button.primary{color:var(--azure-ink)}
.library-list .library-actions button.danger{margin-left:auto;color:var(--verm-ink)}
.library-list .library-detail{margin-top:12px;padding:12px 14px;border-radius:10px;background:var(--paper);border:1px solid var(--line);font-size:13px}

/* 筛选工具条：三件同高 38px、同一条中线。 */
.library .library-filters label.filter-search,.library .library-filters .filter-scene{display:flex;flex-direction:row;align-items:center;gap:8px;height:36px;box-sizing:border-box;padding:0 12px;border:1px solid var(--line);border-radius:10px;background:var(--paper-2);font-size:13px;transition:border-color .15s,box-shadow .15s}
.library .library-filters label.filter-search{flex:1;min-width:160px;color:var(--ink-faint)}
.library .library-filters label.filter-search:focus-within,.library .library-filters .filter-scene:focus-within{border-color:var(--azure-soft);box-shadow:0 0 0 3px var(--azure-wash)}
.library .library-filters .filter-search input{flex:1;min-width:0;height:100%;border:0;padding:0;background:transparent;color:var(--ink);outline:none;font-size:13px}
.library .library-filters .filter-scene>span:not(.ksel){color:var(--ink-faint);white-space:nowrap}
.library .library-filters .filter-scene .ksel{flex:none;width:auto;max-width:180px}.library .library-filters .filter-scene :deep(.ksel-btn){min-height:0;padding:0;border:0;border-radius:0;background:transparent;box-shadow:none;font-size:13px}
@media(max-width:760px){.library .library-filters label.filter-search{flex:1 1 0;min-width:0}.library .library-filters .filter-scene{flex:0 1 auto;min-width:0}.library .library-filters .filter-scene>span:not(.ksel){display:none}.library .library-filters .filter-scene .ksel{max-width:120px}}

/* ── 一条工具栏：36px 等高，窄屏折成两行（视图 + 动作 / 搜索 + 场景） ── */
.sr-only{position:absolute;width:1px;height:1px;margin:-1px;padding:0;overflow:hidden;clip:rect(0 0 0 0);white-space:nowrap;border:0}
.library-bar{display:flex;align-items:center;gap:8px;margin:0 0 10px;min-width:0}
.library .library-bar button{display:inline-flex;align-items:center;gap:6px;height:36px;box-sizing:border-box;border-radius:10px;padding:0 12px;font-size:13px;white-space:nowrap}
.library-views{display:inline-flex;flex:none;padding:3px;gap:2px;height:36px;box-sizing:border-box;border:1px solid var(--line);border-radius:10px;background:var(--paper-2)}
.library .library-views button{height:28px;border:0;border-radius:7px;padding:0 10px;background:transparent;color:var(--ink-faint)}
.library .library-views button:hover{color:var(--ink)}
.library .library-views button.selected{background:var(--paper);color:var(--ink);box-shadow:0 1px 2px rgba(var(--shadow-rgb),.18),0 0 0 1px var(--line)}
.library .library-bar button:focus-visible,.library-menu :deep(button:focus-visible){outline:2px solid var(--azure);outline-offset:2px}
.library-status{display:flex;align-items:center;gap:6px;flex:0 1 auto;min-width:0;max-width:340px}
.library-status:empty{display:none}
.library-more{position:relative;flex:none}
.library .library-more-toggle{width:36px;justify-content:center;padding:0;color:var(--ink-2)}
.library .library-more-toggle[aria-expanded='true']{border-color:var(--azure-soft);color:var(--ink)}
.library-menu{min-width:236px;max-width:min(320px,calc(100vw - 32px));display:flex;flex-direction:column;gap:2px}
.library .library-menu button,.library-menu :deep(button){display:flex;flex-direction:column;align-items:flex-start;justify-content:center;gap:2px;width:100%;height:auto;min-height:34px;padding:7px 10px;border:0;border-radius:8px;background:transparent;color:var(--ink);font:inherit;font-size:13px;text-align:start;white-space:normal;cursor:pointer}
.library .library-menu button:hover:not(:disabled),.library-menu :deep(button:hover:not(:disabled)){background:rgba(var(--scrollbar-rgb),.1)}
.library .library-menu button:disabled,.library-menu :deep(button:disabled){opacity:1;color:var(--ink-faint);cursor:not-allowed}
.library-menu :deep(hr){width:100%;margin:4px 0;border:0;border-top:1px solid var(--line)}
.library .library-add{flex:none;color:var(--azure-ink);border-color:var(--azure-soft);background:var(--azure-wash);font-weight:600}
.library .library-add:hover{border-color:var(--azure)}
/* ≤1000：状态（整理中 / 出错）单独占一行，不去挤搜索框。 */
@media(max-width:1000px){
  .library-bar{flex-wrap:wrap}
  .library-status{order:10;flex:1 1 100%;max-width:none}
}
/* ≤760：两行——视图 + 动作 / 搜索 + 场景；「…」的展开区改贴工具栏右缘，窄屏不出左边界。 */
@media(max-width:760px){
  .library-bar{position:relative}
  .library-views{order:1}
  .library-more{order:3;margin-left:auto;position:static}
  .library .library-add{order:4}
  .library-filters{order:5;flex:1 1 100%}
  .library-menu{min-width:0;width:min(300px,calc(100vw - 32px));box-sizing:border-box}
}
@media(max-width:420px){
  .library .library-add{width:36px;padding:0;justify-content:center}
  .library-add-label{position:absolute;width:1px;height:1px;overflow:hidden;clip:rect(0 0 0 0);white-space:nowrap}
}

</style>
