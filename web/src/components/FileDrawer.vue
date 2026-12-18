<script setup lang="ts">
// 远程文件面板（内嵌右栏 + 右键菜单 + 上传进度 + 去黑话）：
// 以当前会话 workspace 为根，懒加载浏览文件树 + 上传 + 下载 + 删除 / 重命名 / 新建目录 / 移动。
// 字节走 OSS 旁路（relay 不过文件字节，见 api/files.ts）。
//
// 改造：① 由独立浮层抽屉改为**右栏内嵌面板**——填满父容器、定高可滚动（终端保满高）；
// ② 文件/文件夹行右键弹 ContextMenu（上传 / 下载 / 删除），下载与删除二次确认；行内下载钮垂直居中；
// ③ 上传给进度/spinner 反馈 + 上传中同名去重；④ UI 可见文案全去「投喂 / 取走」黑话（i18n）；
// ⑤ 面板内 Ctrl+V 取剪贴板文件 → 弹确认框（文件名/大小/目标目录）→ 上传到当前目录。
import { ref, watch, computed, onBeforeUnmount } from 'vue'
import { toast, toastError, toastSuccess } from '../composables/useToast'
import { useConnStore } from '../stores/conn'
import { useFleetStore } from '../stores/fleet'
import { kite } from '../api/ws'
import { PAGE_ID } from '../api/pageIdentity'
import { useOverlayHost } from '../composables/useOverlayHost'
import type { FileEntry, FileTreeDelta } from '../wire/events'
import { treeCache, cachePut, nextTreeWatchSeq } from '../util/fileTreeCache'
import { naturalCompare } from '../util/naturalCompare'
import { fileTree, fileTreeUnwatch, fileOp, uploadFileToWorkspace, downloadFileFromWorkspace } from '../api/files'
import FolderIcon from './icons/FolderIcon.vue'
import FileIcon from './icons/FileIcon.vue'
import UploadIcon from './icons/UploadIcon.vue'
import DownloadIcon from './icons/DownloadIcon.vue'
import ConfirmDialog from './ConfirmDialog.vue'
import ContextMenu, { type MenuItem } from './ContextMenu.vue'
import FilePreviewModal from './FilePreviewModal.vue'
import FilePreview from './FilePreview.vue'
import CopyButton from './CopyButton.vue'
import { extractPasteFiles, readClipboardImageFile, hasNonTextClipboard, isEditableTarget } from '../util/clipboard'
import { useLongPress } from '../composables/useLongPress'
import { useBrowserGuard } from '../composables/useBrowserGuard'
import { locale, t } from '../i18n'
import { folderErrMessages } from '../i18n/folderErr'

// 下载守门：微信/内嵌壳里 <a download> 会被 X5 拦 / 转内置预览 → 改弹「浏览器打开」卡，
// 不假装下载成功（红线 G1）。非内嵌壳正常走 downloadFileFromWorkspace。
const { guard } = useBrowserGuard()

// singleTap（默认 false 保桌面双击语义不变）：移动端文件页传 true → 文件行**单击**即预览
// （桌面仍双击预览、目录单击进），并启用「长按 = 右键」唤出 ContextMenu。零回归靠默认值 + v-on 条件 gate。
// initialRelPath（默认空保旧「从根开始」语义）：挂载/换根时初始定位到该子路径而非树根，
// 供 MachineFilesPanel 切会话时把面板跳到会话 workspace 所在子目录。相对 root 的 POSIX 子路径。
// split / toolsTo（评审稿，主持转用户 v5 评审 A）：设备页「文件管理」宽弹框用——左栏列表、右栏就地预览选中的文件，
// 上传 / 新建目录 / 刷新挪进弹框标题行（toolsTo 是标题行里那一格的选择器）。窄屏（≤760）只留列表，点文件照旧弹预览框。
// 会话页右栏不传这两个，形态不变。
const props = defineProps<{
  machineId: string
  root: string
  active: boolean
  singleTap?: boolean
  initialRelPath?: string
  split?: boolean
  toolsTo?: string
}>()

const narrow = ref(false)
if (props.split && typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
  const mq = window.matchMedia('(max-width: 760px)')
  narrow.value = mq.matches
  const onMq = (e: MediaQueryListEvent) => (narrow.value = e.matches)
  mq.addEventListener?.('change', onMq)
  onBeforeUnmount(() => mq.removeEventListener?.('change', onMq))
}
/** 右栏就地预览：宽弹框且不是窄屏。 */
const inline = computed(() => !!props.split && !narrow.value)
// 弹框挂到 body，开在模态 <dialog> 里时挂进那个 dialog：规则见 composables/useOverlayHost。
const overlayHost = useOverlayHost()
const rootName = computed(() => props.root.replace(/[\\/]+$/, '').split(/[\\/]/).pop() || props.root)

// sanitizeRel：把初始子路径归一为安全的 relPath——反斜杠→正斜杠、去空/`.`/`..` 段（防路径穿越/越界）。
function sanitizeRel(p: string): string {
  return p
    .replace(/\\/g, '/')
    .split('/')
    .filter((seg) => seg && seg !== '.' && seg !== '..')
    .join('/')
}

const relPath = ref('')
// 目录在前、同类内自然序（daemon 返回序不可依赖：旧版是字节字典序）。
function sortEntriesNatural(list: FileEntry[]): FileEntry[] {
  return [...list].sort((a, b) => {
    if (!!a.isDir !== !!b.isDir) return a.isDir ? -1 : 1
    return naturalCompare(a.name, b.name)
  })
}
const entries = ref<FileEntry[]>([])
const loading = ref(false)
const error = ref('')

// 上传 / 新建 / 重命名 / 删除局部态
const fileInput = ref<HTMLInputElement | null>(null)
const dragOver = ref(false)
const mkdirActive = ref(false)
const mkdirName = ref('')
const renaming = ref<string | null>(null)
const renameValue = ref('')
const confirmDel = ref<FileEntry | null>(null)
const confirmDownload = ref<FileEntry | null>(null)
const pendingOverwrite = ref<{ file: File; rel: string } | null>(null)
const pendingPaste = ref<File | null>(null)
// 上传中态：name → true，给行内/抽屉 spinner + 同名去重防重复投放。
const uploading = ref<Record<string, boolean>>({})
const anyUploading = computed(() => Object.keys(uploading.value).length > 0)

// 在线预览：双击文本文件打开**独立大弹框**预览/编辑。
// 改造缘由：旧形态为 ~250px 窄右栏内的 absolute 覆盖层 → 预览内容被父容器宽度压成一条窄列，无法读 md/代码。
// 改为 fixed 全屏遮罩 + 居中大白卡弹框（复用 ConfirmDialog 的弹框范式），FilePreview 不动、自然撑满大卡。
// preview={name,relPath}。Esc 关 + 点遮罩关 + FilePreview emit close 关。
const preview = ref<{ name: string; relPath: string } | null>(null)
// 最近预览过的那一个：弹框关掉之后行上仍留选中态，用户能认出刚才看的是哪个文件。
const selected = ref<{ dir: string; name: string } | null>(null)
// 关掉弹框的那一下点击不能漏成下一次双击：点遮罩关闭 → 紧接着落在同一位置的
// 第二下会被浏览器数成 dblclick、打在底下的文件行上，弹框刚关又开。关闭后给一小段冷却。
const previewClosedAt = ref(0)
const PREVIEW_REOPEN_COOLDOWN_MS = 400
function openPreview(entry: FileEntry) {
  if (entry.isDir) return
  if (Date.now() - previewClosedAt.value < PREVIEW_REOPEN_COOLDOWN_MS) return
  selected.value = { dir: relPath.value, name: entry.name }
  preview.value = { name: entry.name, relPath: join(relPath.value, entry.name) }
}
function closePreview() {
  preview.value = null
  previewClosedAt.value = Date.now()
}
// 右栏里的预览有未保存改动时，换选别的文件先挡下（与弹框的 Esc / 点遮罩同一条守卫）。
const paneDirty = ref(false)
function onRowClick(entry: FileEntry) {
  if (props.split) {
    if (entry.isDir) return enterDir(entry.name)
    if (!inline.value) return openPreview(entry)
    if (preview.value?.relPath === join(relPath.value, entry.name)) return
    if (paneDirty.value) return warnToast(t('files.preview.unsaved'))
    selected.value = { dir: relPath.value, name: entry.name }
    preview.value = { name: entry.name, relPath: join(relPath.value, entry.name) }
    return
  }
  if (props.singleTap && !entry.isDir) openPreview(entry)
}
function closePane() {
  preview.value = null
  paneDirty.value = false
}
function isSelected(entry: FileEntry): boolean {
  return !!selected.value && selected.value.dir === relPath.value && selected.value.name === entry.name
}

// 拖拽源：拖文件/目录行 → 写自定义 MIME 携 {machineId,root,relPath,isDir}，
// 终端放置目标据此发 term.attach-path 注入引用。同时给文本回退（拖到别处也能见路径）。
function onRowDragStart(e: DragEvent, entry: FileEntry) {
  if (!e.dataTransfer) return
  const rel = join(relPath.value, entry.name)
  const data = { machineId: props.machineId, root: props.root, relPath: rel, isDir: entry.isDir }
  e.dataTransfer.setData('application/x-kite-fileref', JSON.stringify(data))
  e.dataTransfer.setData('text/plain', rel) // 文本回退
  e.dataTransfer.effectAllowed = 'copy'
}

// 右键菜单：复用 ContextMenu + MenuItem（MachineTree 同款）。
const ctxOpen = ref(false)
const ctxX = ref(0)
const ctxY = ref(0)
const ctxItems = ref<MenuItem[]>([])

const crumbs = computed(() => relPath.value.split('/').filter(Boolean))
const dirLabel = computed(() => relPath.value || t('files.paste.dirRoot'))

// 当前目录**绝对路径**（workspace 根 + relPath 拼接，供一键复制粘给 agent/终端）。
// 按 root 的分隔符风格拼（Windows 盘符/反斜杠 → `\` 且 relPath 的 `/` 转 `\`；否则 Unix `/`），
// 避免 `C:\foo/bar` 混排。relPath 空则就是 workspace 根。
const currentAbsPath = computed(() => joinAbsPath(props.root, relPath.value))
function joinAbsPath(root: string, rel: string): string {
  const base = root.replace(/[\\/]+$/, '') // 去尾分隔符
  if (!rel) return base
  const win = /\\/.test(root) || /^[A-Za-z]:/.test(root)
  const sep = win ? '\\' : '/'
  const relNative = win ? rel.replace(/\//g, '\\') : rel
  return `${base}${sep}${relNative}`
}

function join(base: string, name: string): string {
  return base ? `${base}/${name}` : name
}

// 文件夹请求被拒时 relay 回的稳定码 → 本语言文案；表外的码用原句，原句也没有就说通用的一句。
const FILE_ERROR_KEYS = {
  machine_unavailable: 'filesMachineUnavailable',
  not_authorized: 'filesNotAuthorized',
  bad_path: 'filesBadPath',
} as const
function fileErrorText(resp: { error?: string; errorCode?: string }): string {
  const words = folderErrMessages[locale.value]
  const key = FILE_ERROR_KEYS[(resp.errorCode ?? '') as keyof typeof FILE_ERROR_KEYS]
  if (key) return words[key]
  if (resp.error && resp.error !== resp.errorCode) return resp.error
  return words.filesUnknown
}

// ── 目录列表：缓存 + 版本 + 增量 ──
// 打开目录先显示缓存里的那份（不转圈），再请求；这台电脑声明支持增量时请求带上次的版本与订阅编号，
// 没变就保留缓存，变了由增量（file.tree.delta）原位更新。请求代次递增，回来时目录已经换了的结果直接丢弃。
const treeKey = (machineId = props.machineId, root = props.root, rel = relPath.value) => `${machineId}\0${root}\0${rel}`

const fleet = useFleetStore()
const conn = useConnStore()
const watchCapable = computed(() => fleet.machines.find((m) => m.id === props.machineId)?.fileTreeWatch === true)
const version = ref<string | undefined>()
let reqGen = 0
// 当前订阅：一个打开的目录一个编号；换目录、隐藏、卸载时退订。
let sub: { id: string; machineId: string; root: string; relPath: string } | null = null
let renewTimer: ReturnType<typeof setInterval> | undefined
const RENEW_MS = 30_000

function unwatch() {
  if (renewTimer !== undefined) clearInterval(renewTimer)
  renewTimer = undefined
  const cur = sub
  sub = null
  if (cur) fileTreeUnwatch(cur.machineId, cur.root, cur.relPath, cur.id)
}
function watchDir(): string | undefined {
  if (!props.active || !watchCapable.value) return undefined
  if (sub && (sub.machineId !== props.machineId || sub.root !== props.root || sub.relPath !== relPath.value)) unwatch()
  if (!sub) {
    sub = { id: `${PAGE_ID}:${nextTreeWatchSeq()}`, machineId: props.machineId, root: props.root, relPath: relPath.value }
    // 每 30 秒续一次租约；续约顺带核对版本，没变就不重传。
    renewTimer = setInterval(() => void refresh({ silent: true }), RENEW_MS)
  }
  return sub.id
}

/** full：不带上次的版本，整列重取（增量对不上或被收回时用）。silent：续约，不转圈，失败也不打扰。 */
async function refresh(opts: { full?: boolean; silent?: boolean } = {}) {
  if (!props.machineId || !props.root) return
  const gen = ++reqGen
  const key = treeKey()
  const cached = treeCache.get(key)
  if (cached) {
    if (!opts.silent) cachePut(key, cached)
    entries.value = cached.entries
    version.value = cached.version
    error.value = ''
  } else if (!opts.silent) {
    loading.value = true
    error.value = ''
  }
  const watchId = watchDir()
  const showing = !!cached
  try {
    const resp = await fileTree(props.machineId, props.root, relPath.value, watchId ? { watch: true, watchId, ...(!opts.full && cached?.version ? { known: cached.version } : {}) } : undefined)
    if (gen !== reqGen) return
    if (resp.error || resp.errorCode) {
      failed(fileErrorText(resp), showing, opts.silent)
    } else if (resp.unchanged && cached) {
      version.value = resp.version ?? cached.version
      cachePut(key, { entries: cached.entries, version: version.value })
    } else {
      // 自然序重排：daemon 侧 Go 字节序（13 排 1 后）在 web 兜正——目录在前不变、
      // 同类内数字感知；旧 daemon 的错序同样立即被纠正。
      entries.value = sortEntriesNatural(resp.entries ?? [])
      version.value = resp.version
      cachePut(key, { entries: entries.value, version: resp.version })
    }
  } catch (e) {
    if (gen !== reqGen) return
    failed(e instanceof Error ? e.message : String(e), showing, opts.silent)
  } finally {
    if (gen === reqGen) loading.value = false
  }
}
/** 有缓存可看时保留它，用一条提醒浮层说明（带「重试」）；没有缓存才换成错误态。续约失败不打扰。 */
function failed(message: string, showing: boolean, silent?: boolean) {
  if (showing) {
    if (!silent) toast(t('files.refreshFailed'), 6000, 'warn', { label: t('files.retry'), run: () => void refresh() })
    return
  }
  if (silent) return
  error.value = message
  entries.value = []
}

// 增量：只认当前打开的这个目录；基准版本对得上才原位应用，对不上或监听被收回就整列重取。
function onDelta(d: FileTreeDelta) {
  if (!props.active || !sub || d.machineId !== props.machineId || d.root !== props.root || d.relPath !== relPath.value) return
  if (d.dropped || !version.value || d.baseVersion !== version.value) {
    // 先放掉旧编号再换新编号重订，电脑那边不会留着一份没人认的订阅。
    unwatch()
    void refresh({ full: true })
    return
  }
  const added = d.added ?? []
  const changed = d.changed ?? []
  const gone = new Set([...(d.removed ?? []), ...changed.map((e) => e.name), ...added.map((e) => e.name)])
  entries.value = sortEntriesNatural([...entries.value.filter((e) => !gone.has(e.name)), ...changed, ...added])
  version.value = d.version
  cachePut(treeKey(), { entries: entries.value, version: d.version })
}
const offDelta = kite.onFileTreeDelta(onDelta)
// 隐藏（不再显示这个面板）就退订；连接断开重连后电脑那边的订阅已经没了，对还在看的目录换个新编号重新订。
watch(() => props.active, (on) => { if (!on) unwatch() })
// 机群快照晚到：这台电脑支持增量了，对正在看的目录补订一次。
watch(watchCapable, (on) => { if (on && props.active && !sub) void refresh({ silent: true }) })
watch(() => conn.connected, (now, was) => {
  if (now && was === false && props.active && watchCapable.value) {
    sub = null
    if (renewTimer !== undefined) clearInterval(renewTimer)
    renewTimer = undefined
    void refresh({ silent: true })
  }
})
onBeforeUnmount(() => {
  offDelta()
  unwatch()
})

function enterDir(name: string) {
  relPath.value = join(relPath.value, name)
  cancelInlineEdits()
  void refresh()
}
function goUp() {
  const parts = relPath.value.split('/').filter(Boolean)
  parts.pop()
  relPath.value = parts.join('/')
  cancelInlineEdits()
  void refresh()
}
function goCrumb(idx: number) {
  relPath.value = crumbs.value.slice(0, idx + 1).join('/')
  cancelInlineEdits()
  void refresh()
}
function goRoot() {
  relPath.value = ''
  cancelInlineEdits()
  void refresh()
}

function cancelInlineEdits() {
  mkdirActive.value = false
  mkdirName.value = ''
  renaming.value = null
}

// 操作结果一律走浮层，不往列表里插提示条：成功 success 级、失败 error 级、需要留意的 warn 级。
const warnToast = (msg: string) => toast(msg, 4000, 'warn')

// ── 上传 ──
function pickFiles() {
  fileInput.value?.click()
}
function onFilePicked(e: Event) {
  const files = (e.target as HTMLInputElement).files
  if (files) void uploadAll(Array.from(files))
  if (fileInput.value) fileInput.value.value = ''
}
function onDrop(e: DragEvent) {
  // 编辑控件里的拖放归控件自己（往正文里拖一段文本 ≠ 往当前目录上传文件），见 isEditableTarget 注。
  if (isEditableTarget(e.target)) {
    dragOver.value = false
    return
  }
  e.preventDefault()
  dragOver.value = false
  const files = e.dataTransfer?.files
  if (files && files.length) void uploadAll(Array.from(files))
}

async function uploadAll(files: File[], overwrite = false) {
  for (const file of files) {
    // 同名去重：上传中再投放同名文件直接拦下、诚实提示，不产生重复上传。
    if (!overwrite && uploading.value[file.name]) {
      warnToast(t('files.uploadDup', { name: file.name }))
      continue
    }
    const rel = join(relPath.value, file.name)
    uploading.value = { ...uploading.value, [file.name]: true }
    toast(t('files.uploading', { name: file.name }))
    try {
      const res = await uploadFileToWorkspace(props.machineId, props.root, rel, file, overwrite)
      if (res.status === 'exists') {
        pendingOverwrite.value = { file, rel }
        clearUploading(file.name)
        return // 等用户二次确认，暂停本批
      }
      if (res.status === 'error') {
        toastError(t('files.uploadFailed', { name: file.name, err: res.error || t('err.generic.unknown') }))
        continue
      }
      toastSuccess(t('files.uploaded', { name: file.name }))
    } catch (e) {
      toastError(t('files.uploadFailed', { name: file.name, err: e instanceof Error ? e.message : String(e) }))
    } finally {
      clearUploading(file.name)
    }
  }
  await refresh()
}

function clearUploading(name: string) {
  const next = { ...uploading.value }
  delete next[name]
  uploading.value = next
}

async function confirmOverwrite() {
  const p = pendingOverwrite.value
  pendingOverwrite.value = null
  if (!p) return
  await uploadAll([p.file], true)
}

// ── 下载（二次确认后才下）──
// 确认框记下要下的是哪一个（相对 root 的路径）：从预览里点的那份可能不在当前目录。
const confirmDownloadRel = ref('')
function askDownload(entry: FileEntry, rel = join(relPath.value, entry.name)) {
  confirmDownloadRel.value = rel
  confirmDownload.value = entry
}
// 预览打不开时文件卡上的「下载」：与列表里的下载同一条路、同一道确认与内嵌浏览器守门。
function downloadPreviewed() {
  const p = preview.value
  if (p) askDownload({ name: p.name, size: 0, mtime: 0, isDir: false }, p.relPath)
}
// 下载进度卡：悬浮在抽屉右下角，不再挤在列表上方把文件行往下推；
// 两个阶段都要说话——「那台机器正在送上来」与「正在下载到本机」之间此前是一段空白，用户会以为卡住了。
const download = ref<{ name: string; phase: 'fetching' | 'downloading' | 'done' | 'failed'; err?: string } | null>(null)
let downloadHide: ReturnType<typeof setTimeout> | null = null
function setDownload(next: typeof download.value, hideAfterMs = 0) {
  if (downloadHide) {
    clearTimeout(downloadHide)
    downloadHide = null
  }
  download.value = next
  if (next && hideAfterMs > 0) {
    downloadHide = setTimeout(() => {
      if (download.value === next) download.value = null
    }, hideAfterMs)
  }
}
const downloadText = computed(() => {
  const d = download.value
  if (!d) return ''
  if (d.phase === 'fetching') return t('files.dl.fetching', { name: d.name })
  if (d.phase === 'downloading') return t('files.dl.downloading', { name: d.name })
  if (d.phase === 'done') return t('files.downloaded', { name: d.name })
  return t('files.downloadFailed', { name: d.name, err: d.err ?? '' })
})
async function doDownload() {
  const entry = confirmDownload.value
  confirmDownload.value = null
  if (!entry) return
  const rel = confirmDownloadRel.value || join(relPath.value, entry.name)
  // 微信/内嵌壳内 → guard 弹「浏览器打开」卡且不执行（返 false）；否则真下载。
  guard('download', async () => {
    setDownload({ name: entry.name, phase: 'fetching' })
    try {
      await downloadFileFromWorkspace(props.machineId, props.root, rel, {
        onPhase: (phase) => setDownload({ name: entry.name, phase }),
      })
      setDownload({ name: entry.name, phase: 'done' }, 4000)
    } catch (e) {
      setDownload({ name: entry.name, phase: 'failed', err: e instanceof Error ? e.message : String(e) }, 8000)
    }
  })
}

// ── 新建目录 ──
function startMkdir() {
  mkdirActive.value = true
  mkdirName.value = ''
  renaming.value = null
}
async function commitMkdir() {
  const name = mkdirName.value.trim()
  if (!name) {
    mkdirActive.value = false
    return
  }
  const rel = join(relPath.value, name)
  const res = await fileOp(props.machineId, props.root, 'mkdir', rel)
  mkdirActive.value = false
  mkdirName.value = ''
  if (res.status !== 'ok') toastError(t('files.mkdirFailed', { err: res.error || '' }))
  await refresh()
}

// ── 重命名 / 移动 ──
function startRename(entry: FileEntry) {
  renaming.value = entry.name
  renameValue.value = entry.name
  mkdirActive.value = false
}
async function commitRename(entry: FileEntry) {
  const next = renameValue.value.trim()
  renaming.value = null
  if (!next || next === entry.name) return
  const src = join(relPath.value, entry.name)
  // 含 '/' → 视为移动（root 相对路径）；否则同目录重命名。daemon 两者同为 os.Rename。
  const isMove = next.includes('/')
  const dest = isMove ? next : join(relPath.value, next)
  const res = await fileOp(props.machineId, props.root, isMove ? 'move' : 'rename', src, dest)
  if (res.status !== 'ok') toastError(isMove ? t('files.moveFailed', { err: res.error || '' }) : t('files.renameFailed', { err: res.error || '' }))
  await refresh()
}

// ── 删除 ──
async function doDelete() {
  const entry = confirmDel.value
  confirmDel.value = null
  if (!entry) return
  const rel = join(relPath.value, entry.name)
  const res = await fileOp(props.machineId, props.root, 'delete', rel)
  if (res.status !== 'ok') toastError(t('files.deleteFailed', { err: res.error || '' }))
  await refresh()
}

// ── 右键菜单：上传 / 下载 / 删除。上传走已有弹框不重复提示；下载、删除二次确认。──
function openContextAt(x: number, y: number, entry: FileEntry) {
  ctxX.value = x
  ctxY.value = y
  const items: MenuItem[] = [{ label: t('files.ctx.upload'), onClick: () => pickFiles() }]
  if (!entry.isDir) items.push({ label: t('files.ctx.download'), onClick: () => askDownload(entry) })
  items.push({ label: t('files.renameMove'), onClick: () => startRename(entry) })
  items.push({ label: t('files.ctx.delete'), danger: true, onClick: () => (confirmDel.value = entry) })
  ctxItems.value = items
  ctxOpen.value = true
}
function openContext(e: MouseEvent, entry: FileEntry) {
  openContextAt(e.clientX, e.clientY, entry)
}
// 移动端长按 = 右键：单一 useLongPress，按下时记录目标行，回调按触点开同一 ContextMenu。
const longPressEntry = ref<FileEntry | null>(null)
const lp = useLongPress((x, y) => {
  if (longPressEntry.value) openContextAt(x, y, longPressEntry.value)
})
function onRowTouchStart(e: TouchEvent, entry: FileEntry) {
  longPressEntry.value = entry
  lp.onTouchStart(e)
}

function fmtSize(n: number): string {
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  return `${(n / 1024 / 1024).toFixed(1)} MB`
}

// ── 面板内 Ctrl+V：取剪贴板文件 → 弹确认框（文件名/大小/目标目录）→ 上传到当前目录。
// 取不到剪贴板文件诚实提示（不静默，红线 G1）。文本粘贴在文件面板里无意义，忽略。
function onPaste(e: ClipboardEvent) {
  // 编辑控件（预览弹框的正文 textarea、重命名 / 新建目录输入框）里的粘贴归控件自己，面板不插手。
  // 不加这道让路，从浏览器复制的纯文本（剪贴板同时带 text/html）会被下方 hasNonTextClipboard 分支
  // preventDefault 吞掉 → 正文贴不进去还误报「剪贴板里没有文件」。详见 isEditableTarget 注。
  if (isEditableTarget(e.target)) return
  const dt = e.clipboardData
  if (!dt) return
  const files = extractPasteFiles(dt)
  if (files.length) {
    e.preventDefault()
    pendingPaste.value = files[0]
    return
  }
  // 无标准 file item：可能是微信/QQ 截图（私有格式 / text/html 带 <img>）。含非文本 → 异步兜底取图。
  if (hasNonTextClipboard(dt.types)) {
    e.preventDefault()
    const html = dt.getData('text/html')
    void (async () => {
      const f = await readClipboardImageFile(html)
      if (f) pendingPaste.value = f
      else warnToast(t('files.paste.noFile'))
    })()
  }
}
async function confirmPaste() {
  const f = pendingPaste.value
  pendingPaste.value = null
  if (f) await uploadAll([f])
}

// 挂载/换机/换根/换初始子路径时重置定位：默认树根（''），有 initialRelPath 则初始定位该子目录。
// initialRelPath 越界/不存在（relay 返错）→ 安全回落根、不停在错误态、不白屏。
async function resetTo(rel: string) {
  relPath.value = rel
  cancelInlineEdits()
  await refresh()
  if (error.value && relPath.value) {
    // 初始子路径打不开（越界/已删）→ 回落根重取。
    relPath.value = ''
    await refresh()
  }
}
watch(
  () => [props.active, props.machineId, props.root, props.initialRelPath] as const,
  ([active]) => {
    if (active) void resetTo(sanitizeRel(props.initialRelPath ?? ''))
  },
  { immediate: true },
)
</script>

<template>
  <div
    v-if="active"
    class="filepanel"
    tabindex="0"
    @dragover.prevent="dragOver = true"
    @dragleave="dragOver = false"
    @drop="onDrop"
    @paste="onPaste"
  >
    <Teleport :to="toolsTo || 'body'" :disabled="!toolsTo" defer>
      <div class="fd-head" :class="{ split }" data-testid="file-tools">
        <span v-if="!split" class="fd-title">{{ t('files.title') }}<span v-if="anyUploading" class="fd-uploading"><span class="spin"></span></span></span>
        <span v-else-if="anyUploading" class="fd-uploading"><span class="spin"></span></span>
        <div class="fd-tools">
          <button class="fd-icon" :title="t('files.upload')" :aria-label="t('files.upload')" @click="pickFiles"><UploadIcon :size="16" /><span v-if="split" class="fd-tool-l">{{ t('files.upload') }}</span></button>
          <button class="fd-icon" :title="t('files.mkdir')" :aria-label="t('files.mkdir')" @click="startMkdir"><FolderIcon :size="16" /><span v-if="split" class="fd-tool-l">{{ t('files.mkdir') }}</span></button>
          <button v-if="split" class="fd-icon" :title="t('files.refresh')" :aria-label="t('files.refresh')" @click="refresh()"><i class="wb-ico fd-reload" style="--src: url(/icons/wb/reload.svg)" aria-hidden="true"></i></button>
          <button v-else class="fd-icon" :title="t('files.refresh')" @click="refresh()">⟳</button>
        </div>
        <input ref="fileInput" type="file" multiple style="display: none" @change="onFilePicked" />
      </div>
    </Teleport>

    <!-- 面包屑 -->
    <div class="fd-crumbs" :class="{ split }">
      <slot name="root" />
      <!-- 宽弹框：工作区下拉已经写着根目录，停在根上时不再重复一段；进了子目录才出根目录这一段供点回。 -->
      <template v-if="split">
        <template v-if="crumbs.length">
          <span class="sep">›</span>
          <button class="crumb" :title="root" data-testid="file-crumb-root" @click="goRoot">{{ rootName }}</button>
        </template>
      </template>
      <button v-else class="crumb" @click="goRoot">workspace</button>
      <template v-for="(c, i) in crumbs" :key="i">
        <span class="sep">{{ split ? '›' : '/' }}</span>
        <button class="crumb" :class="{ cur: i === crumbs.length - 1 }" @click="goCrumb(i)">{{ c }}</button>
      </template>
      <!-- 复制当前目录绝对路径（诚实成功/失败反馈，复用 CopyButton）。 -->
      <CopyButton class="fd-crumb-copy" :text="currentAbsPath" :label="t('files.copyPath')" />
    </div>

    <!-- 下载进度卡：右下角悬浮，不占列表位置。 -->
    <div v-if="download" class="fd-dl" :class="download.phase" role="status" data-testid="file-download-status">
      <span v-if="download.phase === 'fetching' || download.phase === 'downloading'" class="spin"></span>
      <span class="fd-dl-text">{{ downloadText }}</span>
      <button type="button" class="fd-dl-x" :aria-label="t('common.close')" @click="setDownload(null)">×</button>
    </div>
    <div class="fd-main" :class="{ split: inline }">
    <div class="fd-drop" :class="{ over: dragOver }">
      <div v-if="error" class="fd-err">{{ error }}</div>
      <div v-else-if="loading" class="fd-empty">{{ t('files.loading') }}</div>
      <template v-else>
        <!-- 新建目录内联输入 -->
        <div v-if="mkdirActive" class="fd-row edit">
          <span class="ic"><FolderIcon :size="15" /></span>
          <input
            v-model="mkdirName"
            class="fd-input"
            :placeholder="t('files.newDirName')"
            autofocus
            @keyup.enter="commitMkdir"
            @keyup.esc="mkdirActive = false"
          />
          <button class="mini" @click="commitMkdir">{{ t('files.create') }}</button>
        </div>

        <div v-if="relPath" class="fd-row up" @click="goUp"><span class="ic">↑</span>{{ t('files.up') }}</div>
        <div v-if="!entries.length && !mkdirActive" class="fd-empty">{{ t('files.empty') }}</div>

        <div
          v-for="e in entries"
          :key="e.name"
          class="fd-row"
          :class="{ dir: e.isDir, 'single-tap': singleTap, pick: split, sel: isSelected(e) }"
          :data-selected="isSelected(e) ? '1' : undefined"
          :draggable="renaming !== e.name"
          @contextmenu.prevent="openContext($event, e)"
          @dragstart="onRowDragStart($event, e)"
          @dblclick="!singleTap && !split && !e.isDir && openPreview(e)"
          @click="renaming !== e.name && onRowClick(e)"
          @touchstart="singleTap && onRowTouchStart($event, e)"
          @touchmove="singleTap && lp.onTouchMove($event)"
          @touchend="singleTap && lp.onTouchEnd()"
          @touchcancel="singleTap && lp.onTouchCancel()"
        >
          <!-- 重命名内联输入 -->
          <template v-if="renaming === e.name">
            <span class="ic"><FolderIcon v-if="e.isDir" :size="15" /><FileIcon v-else :size="15" :name="e.name" /></span>
            <input
              v-model="renameValue"
              class="fd-input"
              autofocus
              @keyup.enter="commitRename(e)"
              @keyup.esc="renaming = null"
            />
            <button class="mini" @click="commitRename(e)">{{ t('files.rename.commit') }}</button>
          </template>
          <template v-else>
            <span class="ic"><FolderIcon v-if="e.isDir" :size="15" /><FileIcon v-else :size="15" :name="e.name" /></span>
            <!-- 全名放 title：窄栏里名字被省略号截掉，悬停能看到全名才分得清同前缀的文件。 -->
            <span class="nm" :class="{ link: e.isDir }" :title="e.name" @click="e.isDir && !split && enterDir(e.name)">{{ e.name }}</span>
            <span v-if="uploading[e.name]" class="row-spin"><span class="spin"></span></span>
            <span v-else-if="!e.isDir" class="sz">{{ fmtSize(e.size) }}</span>
            <span class="acts">
              <button v-if="!e.isDir" class="act" :title="t('files.download')" @click.stop="askDownload(e)">
                <DownloadIcon :size="14" />
              </button>
            </span>
          </template>
        </div>
      </template>
    </div>
    <!-- 右栏就地预览（宽弹框）：同一个 FilePreview，看图 / 读文本 / 播放 / 编辑都在这里。 -->
    <section v-if="inline" class="fd-pane" data-testid="file-preview-pane">
      <FilePreview
        v-if="preview"
        :key="preview.relPath"
        :machine-id="machineId"
        :root="root"
        :rel-path="preview.relPath"
        :name="preview.name"
        :download="downloadPreviewed"
        embedded
        @dirty="paneDirty = $event"
        @close="closePane"
      />
      <div v-else class="fd-pane-empty" data-testid="file-preview-empty">
        <FileIcon :size="28" name="" />
        <p>{{ t('files.pane.empty') }}</p>
      </div>
    </section>
    </div>

    <!-- 在线预览/编辑弹框。
         壳自抽进 FilePreviewModal——会话临时文件那一侧要用同一个，
         留在这里另一侧就只能再抄一遍。 -->
    <Teleport v-if="preview && !inline" :to="overlayHost()">
      <FilePreviewModal
        :machine-id="machineId"
        :root="root"
        :rel-path="preview.relPath"
        :name="preview.name"
        :download="downloadPreviewed"
        @blocked="warnToast(t('files.preview.unsaved'))"
        @close="closePreview"
      />
    </Teleport>

    <ContextMenu :open="ctxOpen" :x="ctxX" :y="ctxY" :items="ctxItems" @close="ctxOpen = false" />

    <ConfirmDialog
      :open="!!confirmDel"
      :title="t('files.confirmDelete.titleFile', { name: confirmDel?.name ?? '' })"
      :message="confirmDel?.isDir ? t('files.confirmDelete.msgDir') : t('files.confirmDelete.msgFile')"
      danger
      @confirm="doDelete"
      @cancel="confirmDel = null"
    />
    <ConfirmDialog
      :open="!!confirmDownload"
      :title="t('files.confirmDownload.title', { name: confirmDownload?.name ?? '' })"
      :message="t('files.confirmDownload.msg')"
      @confirm="doDownload"
      @cancel="confirmDownload = null"
    />
    <ConfirmDialog
      :open="!!pendingOverwrite"
      :title="t('files.confirmOverwrite.title', { name: pendingOverwrite?.file.name ?? '' })"
      :message="t('files.confirmOverwrite.msg')"
      danger
      @confirm="confirmOverwrite"
      @cancel="pendingOverwrite = null"
    />
    <ConfirmDialog
      :open="!!pendingPaste"
      :title="t('files.paste.title')"
      :message="t('files.paste.msg', { name: pendingPaste?.name ?? '', size: fmtSize(pendingPaste?.size ?? 0), dir: dirLabel })"
      @confirm="confirmPaste"
      @cancel="pendingPaste = null"
    />
  </div>
</template>

<style scoped>
/* 内嵌右栏面板：填满父容器、定高可滚动——不再 fixed/独立宽度浮层。
   height:100% + 列表区 min-height:0 让 overflow-y:auto 真正生效（修附带①：终端满高 + 列表有滚动条）。 */
.filepanel {
  position: relative;
  display: flex;
  flex-direction: column;
  height: 100%;
  min-height: 0;
  outline: none;
}
/* 下载进度卡：悬浮在抽屉右下角。 */
.fd-dl {
  position: absolute;
  right: 8px;
  bottom: 8px;
  z-index: 3;
  display: flex;
  align-items: center;
  gap: 8px;
  max-width: calc(100% - 16px);
  padding: 7px 10px;
  border-radius: 8px;
  font-size: 11.5px;
  line-height: 1.4;
  color: var(--azure);
  background: var(--paper-2);
  border: 1px solid var(--line-strong);
  box-shadow: 0 10px 28px -12px rgba(var(--shadow-rgb), 0.5);
}
.fd-dl.failed {
  color: var(--vermilion, #b91c1c);
}
.fd-dl-text {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.fd-dl-x {
  flex: none;
  border: none;
  background: transparent;
  color: var(--ink-faint);
  font-size: 15px;
  line-height: 1;
  cursor: pointer;
  padding: 0 2px;
}
.fd-row.sel {
  background: var(--azure-wash);
  box-shadow: inset 2px 0 0 var(--azure);
}
/* 在线预览/编辑弹框：
   fixed 全屏遮罩 + 居中大白卡——复用 ConfirmDialog 弹框范式（同款遮罩色 / 圆角 / 阴影 / z-index）。
   旧形态是 ~250px 窄右栏内的 absolute 覆盖层，预览被父容器宽度压成窄列、读不了 md/代码。 */
.fd-head {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 4px;
  border-bottom: 1px solid var(--line);
  flex: none;
}
.fd-title {
  flex: 1;
  font-size: 13px;
  font-weight: 600;
  color: var(--ink-2);
  display: inline-flex;
  align-items: center;
  gap: 6px;
}
.fd-uploading {
  display: inline-flex;
}
.fd-tools {
  display: flex;
  gap: 4px;
}
.fd-icon {
  border: none;
  background: none;
  color: var(--ink-faint);
  font-size: 15px;
  cursor: pointer;
  padding: 3px 5px;
  border-radius: 6px;
  line-height: 1;
}
.fd-icon:hover {
  background: var(--azure-wash);
  color: var(--azure);
}
.fd-crumbs {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 2px;
  padding: 6px 4px;
  font-size: 11.5px;
  border-bottom: 1px solid var(--line);
  flex: none;
}
/* 复制按钮推到面包屑右端。 */
.fd-crumb-copy {
  margin-left: auto;
}
.crumb {
  border: none;
  background: none;
  color: var(--azure);
  cursor: pointer;
  font-size: 11.5px;
  padding: 0 2px;
}
.sep {
  color: var(--ink-faint);
}
/* 列表滚动容器：flex:1 + min-height:0 拿到确定高度，overflow-y:auto 才真正出滚动条（修附带①-②）。 */
.fd-drop {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  scrollbar-gutter: stable;
  padding: 4px 0;
}
.fd-drop.over {
  background: var(--azure-wash);
  outline: 2px dashed var(--azure);
  outline-offset: -4px;
}
.fd-row {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 5px 4px;
  font-size: 12.5px;
}
.fd-row:hover {
  background: var(--azure-wash);
}
.fd-row .ic {
  color: var(--ink-faint);
  flex: none;
  width: 16px;
  text-align: center;
  display: inline-flex;
  align-items: center;
  justify-content: center;
}
.fd-row.dir .ic {
  color: var(--azure);
}
.fd-row .nm {
  flex: 1;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.fd-row .nm.link {
  cursor: pointer;
  color: var(--ink-1);
}
.fd-row .nm.link:hover {
  color: var(--azure);
}
.fd-row .sz {
  font-size: 11px;
  color: var(--ink-faint);
  flex: none;
}
.fd-row.up {
  color: var(--ink-faint);
  cursor: pointer;
}
/* 行操作区：常显（不再 hover 才出，避免「以为没功能」）+ 按钮垂直居中。 */
.fd-row .acts {
  display: inline-flex;
  align-items: center;
  gap: 2px;
  flex: none;
}
.act {
  border: none;
  background: none;
  color: var(--ink-faint);
  cursor: pointer;
  padding: 2px 3px;
  border-radius: 5px;
  line-height: 0;
  display: inline-flex;
  align-items: center;
  justify-content: center;
}
.act:hover {
  background: var(--paper-2);
  color: var(--azure);
}
.row-spin {
  flex: none;
  display: inline-flex;
  align-items: center;
}
/* 上传中 spinner。 */
.spin {
  width: 11px;
  height: 11px;
  flex: none;
  border-radius: 50%;
  border: 2px solid var(--azure);
  border-top-color: transparent;
  animation: fd-spin 0.7s linear infinite;
}
@keyframes fd-spin {
  to {
    transform: rotate(360deg);
  }
}
.fd-input {
  flex: 1;
  font-size: 12.5px;
  padding: 3px 6px;
  border: 1px solid var(--azure);
  border-radius: 5px;
  font-family: inherit;
}
.mini {
  border: 1px solid var(--azure);
  background: var(--azure);
  color: var(--on-accent);
  font-size: 11px;
  padding: 3px 8px;
  border-radius: 5px;
  cursor: pointer;
}
.fd-empty,
.fd-err {
  padding: 16px;
  font-size: 12px;
  color: var(--ink-faint);
  text-align: center;
}
.fd-err {
  color: var(--vermilion);
}
/* 宽弹框分栏（评审稿 v5 A）：左栏列表定宽、右栏预览占满；两栏各自滚动。 */
.fd-main {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
}
.fd-main.split {
  display: grid;
  grid-template-columns: minmax(260px, 340px) minmax(0, 1fr);
  grid-template-rows: minmax(0, 1fr);
  border: 1px solid var(--line);
  border-radius: 10px;
  overflow: hidden;
}
.fd-main.split .fd-drop {
  padding: 6px;
  border-right: 1px solid var(--line);
}
.fd-row.pick {
  padding: 7px 8px;
  border-radius: 7px;
  cursor: pointer;
  font-size: 13px;
}
.fd-row.pick.sel {
  box-shadow: none;
  background: var(--azure-wash);
  color: var(--ink);
}
.fd-row.pick .nm.link {
  color: var(--ink);
}
.fd-pane {
  display: flex;
  flex-direction: column;
  min-width: 0;
  min-height: 0;
  overflow: hidden;
  background: var(--paper);
}
.fd-pane-empty {
  flex: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 10px;
  color: var(--ink-faint);
}
.fd-pane-empty p {
  margin: 0;
  font-size: 13px;
}
.fd-head.split {
  padding: 0;
  border-bottom: 0;
}
.fd-head.split .fd-tools {
  gap: 6px;
}
.fd-head.split .fd-icon {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 32px;
  padding: 0 10px;
  font: inherit;
  font-size: 13px;
  color: var(--ink-2);
  border: 1px solid var(--line);
  border-radius: 8px;
  background: var(--paper);
}
.fd-head.split .fd-icon:hover {
  color: var(--azure);
  border-color: var(--azure-soft, var(--line));
  background: var(--paper);
}
.fd-reload {
  width: 15px;
  height: 15px;
}
.fd-crumbs.split {
  gap: 4px;
  padding: 0 0 10px;
  font-size: 13px;
  border-bottom: 0;
  flex-wrap: nowrap;
  min-width: 0;
}
.fd-crumbs.split .crumb {
  font-size: 13px;
  padding: 2px 4px;
  border-radius: 5px;
  color: var(--ink-2);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  max-width: 220px;
}
.fd-crumbs.split .crumb.cur {
  color: var(--ink);
  font-weight: 600;
}
.fd-crumbs.split .crumb:hover {
  background: var(--azure-wash);
  color: var(--azure);
}
/* 移动单击模式：文件行单击预览、长按唤菜单——禁系统长按选词/回调菜单干扰。 */
.fd-row.single-tap {
  cursor: pointer;
  user-select: none;
  -webkit-touch-callout: none;
}
/* 窄屏预览弹框贴满屏：桌面 min(900px,90vw) 不变，窄屏近全屏便于读 md/代码。 */
@media (max-width: 680px) {
  .fp-modal-mask {
    padding: 0;
  }
  .fp-modal-card {
    width: 100vw;
    height: 100dvh;
    border-radius: 0;
  }
}
</style>
