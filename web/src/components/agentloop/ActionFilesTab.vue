<script setup lang="ts">
// 行动页「文件」（牵线 J4 / 归仓 STORE-WEB）：左栏是一棵可展开收起的文件夹树，右侧预览；每个文件带版本、是否定稿。
// 证据文件：存档的每一版都能下载原件（计划这类生成的文件下载当下生成的那一份）；常见图片在这里直接预览（原件按文件名后缀认，不认服务端给的类型）。
// 报告与条件里的文件引用点开时由行动页带着路径和版本过来（focusPath / focusVersion），停在那一版，并把它所在的各层文件夹展开。
// 树按层取：展开哪个文件夹才读哪一层（一个行动可达一两百个文件，翻页会把文件夹切断）；展开状态按行动记在本浏览器里，
// 第一次打开时只展开最上面一层。行动页详情只给总数（total）和写入戳（stamp），戳或修订号变了就静默重读已展开的各层。
// 删除不是真删：先出预览（文件、合计、谁在引用），本人确认后放进回收站，30 天内可在底部「最近删除」里恢复。
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import PopupMenu, { type PopupMenuItem } from '../PopupMenu.vue'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import KTree, { type KTreeRow } from '../ui/KTree.vue'
import ConfirmDialog from '../ConfirmDialog.vue'
import DossierUsageRow from './DossierUsageRow.vue'
import { downloadDoc, listActionFilesLayer, listDocVersions, readDoc, type ActionDoc, type DocSlice } from '../../api/actionDossier'
import type { StorageFile, StorageFolder } from '../../api/storageTypes'
import { newKey } from '../../util/idempotencyKey'
import { actionFilesHook, type CleanupFlow } from '@lumenlanai/kite-web/hooks'
import { storageSize } from '../../util/storageSize'
import type { DossierUsage } from '../../wire/events'
import { t, tn, locale } from '../../i18n'

const props = defineProps<{ taskId: string; total: number; stamp: number; revision: number; focusPath?: string; focusVersion?: number; embedded?: boolean; usage?: DossierUsage | null }>()
const emit = defineEmits<{ freeUp: []; expanded: [usage: DossierUsage] }>()
const router = useRouter()

// ── 树：每个文件夹一格，展开才读 ──────────────────────────────────────────────
interface Box { files: StorageFile[]; folders: StorageFolder[]; loading: boolean; failed: boolean }
/** 右侧正看着的那一份：目录里的条目，或深链读回来的文件本身。 */
interface Picked { path: string; version: number; bytes: number }
const boxes = ref<Record<string, Box>>({})
const openDirs = ref(new Set<string>())
const ROOT = ''
const OPEN_KEY = () => `kite.actionFiles.open.${props.taskId}`
let ready = false
const PLAN = '计划.md' // i18n-allow: 档案里的文件路径（与服务端 generatedActionPlanPath 同名），是数据不是界面文案
const LEGACY_PLAN = '旧版计划.md' // i18n-allow: 档案里的文件路径（与服务端 legacyActionPlanPath 同名），是数据不是界面文案
const isPlanEntry = (d: StorageFile) => d.kind === 'action_file' && d.path === PLAN
/** 删除要带的是库里存的路径（旧版计划存在 计划.md 下）。 */
const storedPath = (p: string) => (p === LEGACY_PLAN ? PLAN : p)

/** 读一层，一页接一页读到底（文件夹里的文件不被翻页切断）；silent 时已显示的内容不动，读失败也不出错误态。 */
async function loadBox(dir: string, silent = false): Promise<void> {
  const cur = boxes.value[dir]
  if (cur?.loading) return
  if (!silent) boxes.value = { ...boxes.value, [dir]: { files: cur?.files ?? [], folders: cur?.folders ?? [], loading: true, failed: false } }
  const files: StorageFile[] = []
  const folders: StorageFolder[] = []
  let after: string | undefined
  try {
    for (let guard = 0; guard < 40; guard++) {
      const page = await listActionFilesLayer(props.taskId, { dir, after })
      files.push(...page.files)
      folders.push(...page.folders)
      after = page.nextAfter
      if (!after) break
    }
    boxes.value = { ...boxes.value, [dir]: { files, folders, loading: false, failed: false } }
  } catch {
    if (!silent) boxes.value = { ...boxes.value, [dir]: { files: cur?.files ?? [], folders: cur?.folders ?? [], loading: false, failed: true } }
  }
}

function saveOpen() {
  try {
    localStorage.setItem(OPEN_KEY(), JSON.stringify([...openDirs.value]))
  } catch {
    /* 存不了不影响这一次的展开 */
  }
}
function readOpen(): string[] | null {
  try {
    const raw = localStorage.getItem(OPEN_KEY())
    const v = raw ? (JSON.parse(raw) as unknown) : null
    return Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string' && x !== '') : null
  } catch {
    return null
  }
}
function setOpen(dir: string, on: boolean) {
  const next = new Set(openDirs.value)
  if (on) next.add(dir)
  else next.delete(dir)
  openDirs.value = next
  saveOpen()
  if (on && !boxes.value[dir]) void loadBox(dir)
}
/** 深链打开某个文件：把它上面的各层文件夹都展开（并读出来）。 */
async function revealAncestors(path: string) {
  const parts = path.split('/').slice(0, -1)
  const dirs = parts.map((_, i) => parts.slice(0, i + 1).join('/'))
  if (!dirs.length) return
  openDirs.value = new Set([...openDirs.value, ...dirs])
  saveOpen()
  for (const d of dirs) if (!boxes.value[d]) await loadBox(d)
}

const rows = computed(() => {
  const out: { row: KTreeRow; dir?: string; doc?: StorageFile }[] = []
  const walk = (dir: string, depth: number) => {
    const box = boxes.value[dir]
    if (!box) return
    for (const f of box.folders) {
      const isOpen = openDirs.value.has(f.path)
      out.push({ row: { key: `d:${f.path}`, label: f.name, depth, kind: 'folder', expandable: true, open: isOpen }, dir: f.path })
      if (isOpen) walk(f.path, depth + 1)
    }
    for (const d of box.files) out.push({ row: { key: `f:${d.path}`, label: baseName(d.path), depth, kind: 'doc', title: d.path }, doc: d })
  }
  walk(ROOT, 0)
  return out
})
const treeRows = computed(() => rows.value.map((r) => r.row))
const rowOf = (key: string) => rows.value.find((r) => r.row.key === key)
const folderOf = (path: string) => Object.values(boxes.value).flatMap((b) => b.folders).find((f) => f.path === path)
const anyFailed = computed(() => Object.values(boxes.value).some((b) => b.failed))
const anyLoading = computed(() => Object.values(boxes.value).some((b) => b.loading))
const rootLoaded = computed(() => !!boxes.value[ROOT] && !boxes.value[ROOT].loading)
const allDocs = computed(() => Object.values(boxes.value).flatMap((b) => b.files))
const empty = computed(() => rootLoaded.value && !boxes.value[ROOT].files.some((d) => !isPlanEntry(d)) && !boxes.value[ROOT].folders.length && !trash.value.length)

function onToggle(r: KTreeRow) {
  const dir = rowOf(r.key)?.dir
  if (dir !== undefined) setOpen(dir, !openDirs.value.has(dir))
}
function onSelect(r: KTreeRow) {
  const hit = rowOf(r.key)
  if (hit?.doc) void openFile(hit.doc.path)
  else if (hit?.dir !== undefined) setOpen(hit.dir, !openDirs.value.has(hit.dir))
}
function retryFailed() {
  for (const [dir, b] of Object.entries(boxes.value)) if (b.failed) void loadBox(dir)
}

const sel = ref('')
const version = ref(0)
const slice = ref<DocSlice | null>(null)
const versions = ref<ActionDoc[]>([])
const versionOptions = computed<KOption[]>(() => versions.value.map((v) => ({ value: String(v.version), label: `${t('actionCodename.files.version', { n: v.version })} · ${dateText(v.createdAt)}` })))
const loading = ref(false)
const failed = ref(false)
let seq = 0

// 点到的文件可能还在没翻到的页里（引用深链）：目录里没有就用读回来的这份文件自己的信息。
const selDoc = computed<Picked | undefined>(() => {
  const hit = allDocs.value.find((d) => d.path === sel.value)
  if (hit) return hit
  const s = slice.value
  return s?.path === sel.value ? { path: s.path, version: s.version, bytes: s.size } : undefined
})
const baseName = (p: string) => p.split('/').pop() || p
const isMarkdown = computed(() => /\.(md|markdown|txt)$/i.test(sel.value))
// 只预览位图：SVG 能带脚本，一律只给下载。
const IMAGE_TYPE: Record<string, string> = { png: 'image/png', jpg: 'image/jpeg', jpeg: 'image/jpeg', gif: 'image/gif', webp: 'image/webp' }
const imageType = (p: string) => IMAGE_TYPE[p.split('.').pop()?.toLowerCase() ?? '']
const image = ref('')
const imageFailed = ref(false)
function dropImage() {
  if (image.value) URL.revokeObjectURL(image.value)
  image.value = ''
  imageFailed.value = false
}
onBeforeUnmount(dropImage)
async function loadImage(path: string, v: number, mine: number) {
  try {
    const blob = await downloadDoc(props.taskId, path, v)
    if (mine !== seq) return
    image.value = URL.createObjectURL(new Blob([blob], { type: imageType(path) }))
  } catch {
    if (mine === seq) imageFailed.value = true
  }
}

// 计划这类按名册当下生成的文件没有原件：下载拿的是服务端当下生成的那一份（与读同源），按钮不叫「下载原件」。
const generated = computed(() => slice.value?.writerKind === 'generated')
const downloading = ref(false)
const downloadFailed = ref(false)
async function download() {
  const s = slice.value
  if (!s || downloading.value) return
  downloading.value = true
  downloadFailed.value = false
  try {
    const blob = await downloadDoc(props.taskId, s.path, s.version)
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = baseName(s.path)
    document.body.appendChild(a)
    a.click()
    a.remove()
    setTimeout(() => URL.revokeObjectURL(url), 30_000)
  } catch {
    downloadFailed.value = true
  } finally {
    downloading.value = false
  }
}

function sizeText(n: number): string {
  return n < 1024 ? t('actionCodename.files.sizeSmall') : t('actionCodename.files.size', { n: Math.round(n / 1024) })
}
function dateText(iso?: string): string {
  if (!iso) return ''
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? '' : d.toLocaleDateString(locale.value === 'en' ? 'en-US' : 'zh-CN', { month: 'numeric', day: 'numeric' })
}

async function openFile(path: string, v = 0) {
  sel.value = path
  version.value = v
  const mine = ++seq
  loading.value = true
  failed.value = false
  downloadFailed.value = false
  slice.value = null
  dropImage()
  try {
    const [s, vs] = await Promise.all([readDoc(props.taskId, path, { version: v || undefined, limit: 20000 }), listDocVersions(props.taskId, path)])
    if (mine !== seq) return
    slice.value = s
    versions.value = vs.sort((a, b) => b.version - a.version)
    if (imageType(path)) void loadImage(path, s.version, mine)
    if (narrow.value) void nextTick(() => viewEl.value?.scrollIntoView({ block: 'start' }))
  } catch {
    if (mine === seq) failed.value = true
  } finally {
    if (mine === seq) loading.value = false
  }
}
async function more() {
  const s = slice.value
  if (!s?.truncated || s.nextOffset == null) return
  const mine = seq
  try {
    const next = await readDoc(props.taskId, s.path, { version: s.version, offset: s.nextOffset, limit: 20000 })
    if (mine !== seq) return
    slice.value = { ...next, text: s.text + next.text, offset: s.offset, returned: s.returned + next.returned }
  } catch {
    failed.value = true
  }
}

// 第一次读到目录就选文件：引用深链指到哪个就打开哪个（不必等它所在的文件夹展开），否则选树里第一个文件；
// 目录里当前这个文件出了新版本（没钉住某一版时）就重读。
watch(
  () => allDocs.value.map((d) => `${d.path}@${d.version}`).join('|'),
  () => {
    if (!ready) return
    if (!sel.value) {
      const first = rows.value.find((r) => r.doc)?.doc
      if (first) void openFile(first.path)
    } else if (!version.value && allDocs.value.some((d) => d.path === sel.value && d.version !== slice.value?.version)) void openFile(sel.value)
  },
)

async function init() {
  const saved = readOpen()
  if (saved) openDirs.value = new Set(saved)
  await loadBox(ROOT)
  // 第一次打开：只展开最上面一层；有记忆就按记忆（记忆里的各层逐个读出来）。
  if (!saved) {
    openDirs.value = new Set((boxes.value[ROOT]?.folders ?? []).map((f) => f.path))
    saveOpen()
  }
  if (props.focusPath) await revealAncestors(props.focusPath)
  await Promise.all([...openDirs.value].filter((d) => !boxes.value[d]).map((d) => loadBox(d)))
  ready = true
  if (props.focusPath) void openFile(props.focusPath, props.focusVersion || 0)
  else {
    const first = rows.value.find((r) => r.doc)?.doc
    if (first) void openFile(first.path)
  }
}
onMounted(() => {
  mq?.addEventListener('change', onMq)
  onMq()
  void loadTrash()
  void init()
})
// 档案有新文件 / 新版本，或定稿等改动：静默重读已展开的各层。
watch(() => [props.stamp, props.revision] as const, () => {
  if (!ready) return
  for (const dir of Object.keys(boxes.value)) void loadBox(dir, true)
  void loadTrash()
})
// 已经在文件页时又点了一个引用：展开它上面的文件夹，跳到那一份那一版。
watch(
  () => [props.focusPath, props.focusVersion] as const,
  async ([p, v]) => {
    if (p && (p !== sel.value || (v || 0) !== version.value)) {
      await revealAncestors(p)
      void openFile(p, v || 0)
    }
  },
)

// ── 窄窗口：树在上、内容在下 ─────────────────────────────────────────────────
const mq = typeof window !== 'undefined' && window.matchMedia ? window.matchMedia('(max-width: 760px)') : null
const narrow = ref(false)
const onMq = () => { narrow.value = !!mq?.matches }
const viewEl = ref<HTMLElement | null>(null)
onBeforeUnmount(() => mq?.removeEventListener('change', onMq))

// ── 行内「⋯」：下载 / 删除 ───────────────────────────────────────────────────
const menuRow = ref<KTreeRow | null>(null)
const menuAnchor = ref<HTMLElement | null>(null)
function openMenu(r: KTreeRow, ev: MouseEvent) {
  menuRow.value = r
  menuAnchor.value = ev.currentTarget as HTMLElement
}
async function downloadRow(doc: StorageFile) {
  try {
    const blob = await downloadDoc(props.taskId, doc.path, doc.version)
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = baseName(doc.path)
    document.body.appendChild(a)
    a.click()
    a.remove()
    setTimeout(() => URL.revokeObjectURL(url), 30_000)
  } catch {
    downloadFailed.value = true
  }
}
const menuItems = computed<PopupMenuItem[]>(() => {
  const hit = menuRow.value ? rowOf(menuRow.value.key) : undefined
  if (!hit) return []
  const items: PopupMenuItem[] = []
  const doc = hit.doc
  if (doc) items.push({ label: t('storage.menu.download'), testid: 'afl-menu-download', onClick: () => void downloadRow(doc) })
  // 生成的计划库里没有这一行，删不了：只给下载。
  if (doc && isPlanEntry(doc)) return items
  items.push({
    label: t('storage.menu.delete'), danger: true, testid: 'afl-menu-delete',
    onClick: () => void flow.open({ items: [doc ? { kind: 'action_file', actionId: props.taskId, path: storedPath(doc.path) } : { kind: 'action_folder', actionId: props.taskId, path: hit.dir! }], mode: 'trash' }),
  })
  return items
})

// ── 删除 → 预览 → 确认 → 放进最近删除（或永久删除）──────────────────────────────────────────
const note = ref('')
let noteTimer = 0
function flash(msg: string) {
  note.value = msg
  clearTimeout(noteTimer)
  noteTimer = window.setTimeout(() => { note.value = '' }, 4000)
}
onBeforeUnmount(() => clearTimeout(noteTimer))
// 结果按服务端作业如实说（存储给的结果条）：没清完的提示留着，可以再看一次结果。
// 删除流程、对话框与结果条由版本的存储给；没有存储时「删除」照样给出，点了与服务端不认这个接口时一样：框里一句通用的失败，可以重试、可以取消。
const files = actionFilesHook()
function unavailableCleanup(): CleanupFlow {
  const fail = async () => { state.error = t('storage.err.generic') }
  const state = reactive({ error: '', preview: null, open: fail, retry: fail, cancel: () => { state.error = '' } })
  return state
}
const flow = files ? files.useCleanup(() => {
  // 选着的文件被删了：不再停在一份已经不在目录里的文件上。
  void (async () => {
    for (const dir of Object.keys(boxes.value)) await loadBox(dir, true)
    if (sel.value && !allDocs.value.some((d) => d.path === sel.value)) { sel.value = ''; slice.value = null; dropImage() }
    if (!sel.value) {
      const first = rows.value.find((r) => r.doc)?.doc
      if (first) void openFile(first.path)
    }
    void loadTrash()
  })()
}) : unavailableCleanup()

// ── 最近删除 ─────────────────────────────────────────────────────────────────
// 一页接一页读到底（服务端一页 50 项）；正在永久删除的条目照列，但不给「恢复」。
const trash = ref<StorageFile[]>([])
const trashOpen = ref(false)
let trashSeq = 0
async function loadTrash() {
  if (!files) return // 没有存储就没有最近删除
  const mine = ++trashSeq
  const all: StorageFile[] = []
  let after: string | undefined
  try {
    for (let guard = 0; guard < 40; guard++) {
      const page = await files.listTrash({ actionId: props.taskId, after })
      all.push(...page.files)
      after = page.nextAfter
      if (!after) break
    }
    if (mine === trashSeq) trash.value = all
  } catch {
    /* 读不到就先不显示，不挡文件本身 */
  }
}
const daysLeft = (iso: string) => Math.max(0, Math.ceil((new Date(iso).getTime() - Date.now()) / 86_400_000))
const restoring = ref('')
const restoreError = ref('')
const trashKey = (it: StorageFile) => `${it.path}@${it.version}`
// 恢复的幂等键：每一项生成一次短键（与路径长度无关），结果不确定再点时沿用同一把，成功后才作废。
const restoreKeys = new Map<string, string>()
const restoreKeyOf = (it: StorageFile) => restoreKeys.get(trashKey(it)) ?? restoreKeys.set(trashKey(it), `rs-${newKey()}`).get(trashKey(it))!
async function restore(it: StorageFile) {
  if (!files || restoring.value || it.state !== 'trashed') return
  restoring.value = trashKey(it)
  restoreError.value = ''
  try {
    await files.restore(it, restoreKeyOf(it))
    restoreKeys.delete(trashKey(it))
    flash(t('storage.done.restored'))
    for (const dir of Object.keys(boxes.value)) await loadBox(dir, true)
    await loadTrash()
  } catch (e) {
    if (!files.isCancelled(e)) restoreError.value = files.errorText(e)
  } finally {
    restoring.value = ''
  }
}
</script>

<template>
  <template v-if="empty">
    <div class="afl-empty" data-testid="action-files-empty">{{ t('actionCodename.files.empty') }}</div>
    <DossierUsageRow v-if="usage" class="afl-usage-solo" :task-id="taskId" :usage="usage" :can-free-up="!!files?.FreeUp" @free-up="emit('freeUp')" @expanded="emit('expanded', $event)" />
  </template>
  <div v-else class="afl" data-testid="action-files">
    <div class="afl-side">
      <nav class="afl-tree" :aria-label="t('storage.files.tree')" data-testid="afl-tree">
        <p v-if="!rootLoaded && !boxes[ROOT]?.failed" class="afl-faint afl-pad">{{ t('actionCodename.loading') }}</p>
        <KTree :rows="treeRows" :selected="sel ? `f:${sel}` : ''" :label="t('storage.files.tree')" :testid="(r) => `afl-row-${r.key}`" @select="onSelect" @toggle="onToggle">
          <template #trail="{ row }">
            <span v-if="row.kind === 'folder'" class="afl-count">{{ boxes[rowOf(row.key)?.dir ?? '']?.loading ? '…' : folderOf(rowOf(row.key)?.dir ?? '')?.count }}</span>
          </template>
          <template #actions="{ row }">
            <button type="button" class="afl-more" :aria-label="t('storage.menu.more')" data-testid="afl-more" @click.stop="openMenu(row, $event)">
              <i class="wb-ico" style="--src: url(/icons/wb/more.svg)" aria-hidden="true"></i>
            </button>
          </template>
        </KTree>
        <p v-if="anyFailed" class="afl-faint afl-pad" role="alert" data-testid="afl-tree-failed">{{ t('storage.files.treeFailed') }} <button type="button" class="afl-link" @click="retryFailed">{{ t('storage.retry') }}</button></p>
        <p v-else-if="anyLoading && rootLoaded" class="afl-faint afl-pad">{{ t('actionCodename.loading') }}</p>
      </nav>
      <p v-if="note" class="afl-note" role="status" data-testid="afl-note">{{ note }}</p>
      <p v-if="flow.error && !flow.preview" class="afl-err" role="alert" data-testid="afl-cleanup-err">{{ flow.error }}</p>
      <component :is="files.Result" v-if="files" class="afl-result" :flow="flow" />
      <section v-if="trash.length" class="afl-trash" data-testid="afl-trash">
        <button type="button" class="afl-trash-head" :aria-expanded="trashOpen" data-testid="afl-trash-toggle" @click="trashOpen = !trashOpen">
          <span class="chev" :class="{ open: trashOpen }" aria-hidden="true"></span>{{ t('storage.recent', { n: trash.length }) }}
        </button>
        <ul v-if="trashOpen" class="afl-trash-list">
          <li v-for="it in trash" :key="trashKey(it)" data-testid="afl-trash-item">
            <span class="afl-trash-name" :title="it.path">{{ baseName(it.path) }}</span>
            <span class="wb-faint afl-trash-meta">{{ storageSize(it.bytes) }}<template v-if="it.state === 'purging'"> · <span class="afl-purging" data-testid="afl-trash-purging">{{ t('storage.purging') }}</span></template><template v-else-if="it.purgeAfter"> · {{ tn('storage.daysLeft', daysLeft(it.purgeAfter)) }}</template></span>
            <button type="button" class="afl-link" :disabled="!!restoring || it.state !== 'trashed'" data-testid="afl-restore" @click="restore(it)">{{ t('storage.restore') }}</button>
          </li>
        </ul>
        <p v-if="restoreError" class="afl-err" role="alert">{{ restoreError }}</p>
      </section>
      <button v-if="!embedded" type="button" class="afl-link afl-where" data-testid="afl-in-storage" @click="router.push('/storage')">{{ t('storage.viewInStorage') }}</button>
      <DossierUsageRow v-if="usage" :task-id="taskId" :usage="usage" :can-free-up="!!files?.FreeUp" @free-up="emit('freeUp')" @expanded="emit('expanded', $event)" />
    </div>
    <section ref="viewEl" class="afl-view">
      <p v-if="!selDoc" class="afl-faint">{{ t('actionCodename.files.pick') }}</p>
      <template v-else>
        <header class="afl-vhead">
          <b>{{ baseName(selDoc.path) }}</b>
          <span class="wb-tag">{{ t('actionCodename.files.version', { n: slice?.version ?? selDoc.version }) }}</span>
          <span v-if="slice?.finalizedAt" class="wb-tag ok">{{ t('actionCodename.files.final') }} · {{ dateText(slice.finalizedAt) }}</span>
          <span class="wb-faint afl-size">{{ sizeText(slice?.path === selDoc.path ? slice.size : selDoc.bytes) }}</span>
          <button v-if="slice" type="button" class="afl-dl" :disabled="downloading" data-testid="afl-download" @click="download">
            <i class="wb-ico" style="--src: url(/icons/wb/download.svg)" aria-hidden="true"></i>{{ downloading ? t('actionCodename.files.downloading') : generated ? t('actionCodename.files.downloadGenerated') : t('actionCodename.files.download') }}
          </button>
          <KSelect
            v-if="versions.length > 1" class="afl-ver" variant="pill" :model-value="String(slice?.version ?? '')" :options="versionOptions"
            :label="t('actionCodename.files.versions')" testid="afl-ver" @change="(v) => openFile(sel, Number(v))"
          />
        </header>
        <p v-if="loading" class="afl-faint">{{ t('actionCodename.loading') }}</p>
        <p v-else-if="failed" class="afl-faint">{{ t('actionCodename.loadFailed') }}</p>
        <p v-if="generated && !loading && !failed" class="afl-faint afl-gen" data-testid="afl-generated">{{ t('actionCodename.files.generatedNote') }}</p>
        <p v-if="downloadFailed" class="afl-err" role="alert" data-testid="afl-download-failed">{{ t('actionCodename.files.downloadFailed') }}</p>
        <template v-if="loading || failed" />
        <figure v-else-if="slice && imageType(slice.path)" class="afl-img" data-testid="afl-image">
          <img v-if="image" :src="image" :alt="t('actionCodename.files.imageAlt', { name: baseName(slice.path) })" @error="imageFailed = true" />
          <p v-else-if="imageFailed" class="afl-faint">{{ t('actionCodename.files.imageFailed') }}</p>
          <p v-else class="afl-faint">{{ t('actionCodename.loading') }}</p>
        </figure>
        <p v-else-if="slice?.binary" class="afl-faint" data-testid="afl-binary">{{ t('actionCodename.files.binary') }}</p>
        <div v-else-if="slice" class="afl-text" data-testid="afl-text">
          <MarkdownRenderer v-if="isMarkdown" :text="slice.text" />
          <pre v-else>{{ slice.text }}</pre>
          <p v-if="slice.truncated" class="afl-more-text">{{ t('actionCodename.files.more') }} <button type="button" class="afl-link" @click="more">{{ t('actionCodename.files.loadMore') }}</button></p>
        </div>
      </template>
    </section>
  </div>
  <PopupMenu :open="!!menuRow" :anchor="menuAnchor" :items="menuItems" :label="t('storage.menu.more')" testid="afl-menu" @close="menuRow = null" />
  <component :is="files.Dialog" v-if="files" :flow="flow" />
  <ConfirmDialog v-else :open="!!flow.error" :title="t('storage.cleanup.titleMany')" message="" danger :confirm-label="t('storage.retry')" :cancel-label="t('common.cancel')" @confirm="flow.retry()" @cancel="flow.cancel()">
    <p class="cleanup-error" role="alert">{{ flow.error }}</p>
  </ConfirmDialog>
</template>

<style scoped>
.afl { display: grid; grid-template-columns: minmax(200px, 270px) minmax(0, 1fr); gap: 16px; height: 100%; min-height: 0; }
.afl-side { display: flex; flex-direction: column; gap: 8px; min-height: 0; }
.afl-tree { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding-right: 4px; }
.afl-pad { padding: 6px 8px; }
.afl-count { font-size: 11px; color: var(--ink-faint); }
.afl-more { display: inline-grid; place-items: center; width: 24px; height: 24px; border: 0; border-radius: 6px; background: none; color: var(--ink-faint); cursor: pointer; }
.afl-more:hover { background: var(--paper-3); color: var(--ink); }
.afl-more:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.afl-more .wb-ico { width: 15px; height: 15px; }
.afl-note { margin: 0; padding: 6px 10px; border-radius: 8px; background: var(--teal-wash); color: var(--teal-ink); font-size: 12px; }
.afl-result { margin: 0; font-size: 12px; }
.cleanup-error { color: var(--verm-ink); font-size: 13px; line-height: 1.6; }
.afl-trash { flex: none; border-top: 1px solid var(--line-2); padding-top: 6px; }
.afl-trash-head { display: flex; align-items: center; gap: 6px; width: 100%; padding: 4px 6px; border: 0; border-radius: 6px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; text-align: left; cursor: pointer; }
.afl-trash-head:hover { background: var(--paper-3); }
.afl-trash-head .chev { flex: none; width: 10px; height: 10px; position: relative; transition: transform .2s; }
.afl-trash-head .chev::before { content: ''; position: absolute; left: 2px; top: 1px; width: 5px; height: 5px; border-right: 1.5px solid var(--ink-faint); border-bottom: 1.5px solid var(--ink-faint); transform: rotate(-45deg); }
.afl-trash-head .chev.open { transform: rotate(90deg); }
.afl-trash-list { max-height: 160px; margin: 4px 0 0; padding: 0; overflow-y: auto; list-style: none; }
.afl-trash-list li { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 2px 8px; align-items: baseline; padding: 4px 6px; font-size: 12.5px; }
.afl-trash-name { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.afl-trash-meta { grid-column: 1; font-size: 11.5px; }
.afl-trash-list .afl-link { grid-column: 2; grid-row: 1 / span 2; align-self: center; }
.afl-purging { color: var(--gold-ink); font-weight: 600; }
.afl-where { align-self: flex-start; padding: 2px 6px; font-size: 12px; }
.afl-view { min-width: 0; min-height: 0; overflow-y: auto; padding: 14px 18px; border: 1px solid var(--line); border-radius: 11px; background: var(--paper); }
.afl-vhead { position: sticky; top: -14px; z-index: 1; display: flex; flex-wrap: wrap; align-items: center; gap: 8px; margin: -14px -18px 12px; padding: 12px 18px; border-bottom: 1px solid var(--line-2); background: var(--paper); }
.afl-vhead b { font-size: 14px; font-weight: 600; }
.afl-size { font-size: 11.5px; }
.afl-dl { display: inline-flex; align-items: center; gap: 5px; margin-left: auto; padding: 3px 9px; border: 1px solid var(--line); border-radius: 6px; background: var(--paper-2); color: var(--ink-2); font: inherit; font-size: 12px; cursor: pointer; }
.afl-dl:hover:not(:disabled) { color: var(--azure-ink); border-color: var(--azure); }
.afl-dl:disabled { cursor: progress; opacity: .7; }
.afl-dl:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.afl-dl .wb-ico { width: 13px; height: 13px; }
.afl-dl + .afl-ver { margin-left: 0; }
.afl-err { margin: 0 0 10px; color: var(--danger, #d24); font-size: 12.5px; }
.afl-img { margin: 0; }
.afl-img img { display: block; max-width: 100%; height: auto; border: 1px solid var(--line-2); border-radius: 8px; background: var(--paper-2); }
.afl-ver { margin-left: auto; }
.afl-text { font-size: 13.5px; line-height: 1.75; }
.afl-text pre { margin: 0; white-space: pre-wrap; overflow-wrap: anywhere; font-size: 12.5px; line-height: 1.6; }
.afl-more-text { margin: 12px 0 0; color: var(--ink-faint); font-size: 12.5px; }
.afl-link { border: 0; background: none; color: var(--azure); font: inherit; cursor: pointer; }
.afl-link:disabled { opacity: .5; cursor: progress; }
.afl-faint { margin: 0; color: var(--ink-faint); font-size: 13px; }
.afl-gen { margin-bottom: 8px; }
.afl-usage-solo { margin-top: 10px; max-width: 270px; }
.afl-empty { padding: 28px; border: 1px dashed var(--line); border-radius: 11px; text-align: center; color: var(--ink-faint); font-size: 13px; }
/* 窄窗口：树在上（限高、自己滚动），文件内容在下；选中文件后滚到内容。 */
@media (max-width: 760px) {
  .afl { grid-template-columns: minmax(0, 1fr); grid-template-rows: auto minmax(0, 1fr); height: auto; }
  .afl-side { max-height: 42vh; }
  .afl-view { overflow: visible; }
}
</style>
