<script setup lang="ts">
// workspace 文件在线预览 + 编辑：
//   - md（lang=markdown）→ 复用 MarkdownRenderer.vue（DOMPurify 白名单 + highlight.js）。
//   - 代码（有 lang）→ hljs.highlight 高亮。
//   - 纯文本（无 lang）→ <pre> 原文转义。
//   - image（含 svg）→ <img>，作为图片加载渲染、不执行脚本，安全。
//   - pdf → 前端 pdf.js（PdfPreview.vue 懒加载分包）。
//   - html → 沙箱 iframe（srcdoc + 空 sandbox + 严格 CSP，脚本绝不执行）。
//   - video / audio → 原生播放器，src 直接指向对象存储的预签名地址：边下边播、可拖进度条，
//     几百 MB 的片子也不必先整份落进标签页内存（见 api/files.ts mediaPreviewUrl）。
//   - CSV·TSV → 核心 SheetView；其余扩展名由已装应用 fileHandlers 的视图沙箱渲染（AppFileView）。
//   - 未装处理应用时按 ext 查一次目录给按需安装引导；只给下载的类型 / 超限 / 打不开 / 读错 → PreviewFallbackCard。
// 文件字节统一取自 OSS；媒体用预签名 Range 地址，文本与其他预览类型共用取字节入口。
// 编辑态：仅对可编辑（非富预览）文件开放；textarea 改内容 → 保存走 file.write（daemon 沙箱 + 原子写）→
// 保存成功重新拉取刷新预览。
import { h, ref, shallowRef, computed, watch, nextTick, defineAsyncComponent, onBeforeUnmount, onMounted, type Component } from 'vue'
import hljs from 'highlight.js/lib/common'
import {
  readFileContent,
  writeFileContent,
  decodeFileContent,
  decodeFileBytes,
  fetchPreviewBlob,
  mediaPreviewUrl,
  type FileReadResult,
  type PreviewFailure,
} from '../api/files'
import { readSessionFileContent } from '../api/sessionFiles'
import { readGroupFileContent, type GroupFileRef } from '../api/groupFiles'
import { readActionFileContent, type ActionFilePreview } from '../api/actionFilePreview'
import { readConvBody } from '../api/chatData'
import { toast } from '../composables/useToast'
import { pluginsApi, previewAppForExt, previewCatalogFailed } from '../api/plugins'
import PreviewFallbackCard from './preview/PreviewFallbackCard.vue'
import AppFileView from './preview/AppFileView.vue'
import PreviewInstallDialog from './preview/PreviewInstallDialog.vue'
import { decodeText } from '../util/textDecode'
import { extOf, isDelimitedFile, isPlainTextFile } from '../util/fileFormat'
import { filePreviewKindOf } from '../util/filePreviewKind'
import {
  HIGHLIGHT_MAX_BYTES,
  JSON_FORMAT_MAX_BYTES,
  LARGE_FILE_HINT_BYTES,
  MARKDOWN_RENDER_MAX_BYTES,
  maxBytesOf,
  type PreviewView,
} from '../util/previewLimits'
import { useFleetStore } from '../stores/fleet'
import { useAppsStore } from '../stores/apps'
import MarkdownRenderer from './MarkdownRenderer.vue'
import { sanitizeHtml } from '../util/sanitizeHtml'
import { localImageRel } from '../util/localImage'
import { useImageZoom } from '../composables/useImageZoom'
import { buildSandboxedHtmlDoc } from '../util/sandboxHtml'
import { locale, t } from '../i18n'
import type { FileReadResponse, FilePreviewKind } from '../wire/events'
import type { PluginListing } from '../wire/plugins'

// pdf.js 体积较大，懒加载：只在真需要渲染 pdf 时才拉取该 chunk（按需分包，不撑大主包）。
// 懒加载失败要有诚实错误块：受限环境（无 DOMMatrix 等 canvas 前置，
// 如 jsdom/老 WebView）pdfjs 模块级即抛——无 errorComponent 时是**未处理拒绝**（用户端静默空白、
// vitest 慢机记 unhandled error 红 CI）。errorComponent 让 Vue 接住 loader 错误、就地降级提示。
const PdfPreview = defineAsyncComponent({
  loader: () => import('./PdfPreview.vue'),
  errorComponent: {
    setup: () => () => h('div', { class: 'fp-pdf-error' }, t('files.preview.pdfLoadFail')),
  },
})

// CSV / TSV 表格视图：只在打开表格类文件时才拉；加载失败落「没能打开」的文件卡。
const VIEW_LOADERS: Record<'csv', () => Promise<{ default: Component }>> = {
  csv: () => import('./preview/SheetView.vue'),
}

const props = defineProps<{
  machineId?: string
  root?: string
  relPath?: string
  name: string
  /**
   * 会话临时文件来源。给了它就走这条路取字节，其余渲染**一字不改**。
   *
   * 🔴 这一路不可编辑：临时文件在对象存储上，没有一个「写回去」的地方。
   * 编辑按钮在这一路整个不出现（不是点了才说不行）。
   */
  sessionFile?: { sessionId: string; fileRef: string; size: number }
  /**
   * 群文件来源（纪要、截断发言的全文）：按路径和版本取正文，Markdown 使用文档版式。
   * 与临时文件一样不可编辑：群文件只增不改，改了就是新的一版，由成员写入，不在这里改。
   */
  groupFile?: GroupFileRef
  /** 会话文件来源：某一版的原件，只读。 */
  actionFile?: ActionFilePreview
  /** 对话里某段完整输出：只读文本，按页取，翻到底再取下一页。 */
  convBody?: { sessionId: string; blobId: string; bytes: number }
  /** 嵌在文件管理弹框右栏里（评审稿 v5 A）：外面已经有弹框的「关闭」，这里不再放自己的。 */
  embedded?: boolean
  /** 宿主的下载动作：打不开时文件卡上的「下载」调它；没给就不放按钮。 */
  download?: () => void
  /** 视频：宿主已经有的播放地址（本页暂存或新鲜的缓存地址）；给了就不再向电脑要。 */
  mediaUrl?: string
  /** 视频：载入后自动播放；浏览器不让就停在控制条上、不提示。 */
  autoplay?: boolean
  /** 视频：浮层里的播放器拿到了元数据，把地址、取得时刻与时长回报给宿主。 */
  onMediaReady?: (url: string, obtainedAt: number, durationMs?: number) => void
}>()
// dirty 上抛给宿主弹框（FileDrawer）：编辑态有未保存改动时，Esc / 点遮罩不静默关掉丢稿。
const emit = defineEmits<{ close: []; dirty: [boolean] }>()

let loadGeneration = 0
const loading = ref(false)
const error = ref('')
// 打不开时落哪种文件卡；failureMessage 是宿主那条路自己的说法（临时文件已清理）。
const failure = ref<PreviewFailure | ''>('')
const failureMessage = ref('')
const failureLimit = ref(0)
const content = ref('')
// 完整输出（convBody）：下一页从哪里取（没有 = 已读到底）、这一页在取。
const bodyNext = ref<number | undefined>(undefined)
const bodyEl = ref<HTMLElement | null>(null)
// 后面的页连续取不到：满 5 次就不再自动重试（计数清在换文件与手动重试时）。
const BODY_AUTO_RETRIES = 5
let bodyFails = 0
const bodyStalled = ref(false)
let bodyBusy = false
// 后面的页取失败：按 1、2、4…最长 30 秒退避再取，同一偏移只提示一次；换文件或关掉时取消在途的读取。
let bodyRetryDelay = 0
let bodyRetryTimer: ReturnType<typeof setTimeout> | undefined
let bodyFailedAt: number | undefined
let bodyAbort: AbortController | undefined
function resetBodyPaging() {
  bodyAbort?.abort()
  bodyAbort = undefined
  clearTimeout(bodyRetryTimer)
  bodyRetryTimer = undefined
  bodyRetryDelay = 0
  bodyFailedAt = undefined
  bodyFails = 0
  bodyStalled.value = false
}
const lang = ref('')
const size = ref(0)
// 富预览态：kind 非空时走 image/pdf/html 分支，不可编辑。
const kind = ref<FilePreviewKind | ''>('')
const previewUrl = ref('') // image：blob: URL（load()/unmount 时回收）
// 媒体（video/audio）播放地址：预签名模式下是对象存储直链（不是 objectURL，不该回收）；
// mediaRevoke 仅为旧离线样例保留，生产媒体始终使用 OSS 地址。
const mediaUrl = ref('')
const mediaRevoke = ref(false)
// 取得元数据后地址失效时，刷新一次地址并恢复进度。仍失败时提供重试。
const mediaReloadFailed = ref(false)
let mediaObtainedAt = 0
let mediaMetaOk = false
const mediaRefreshed = ref(false)
let mediaRefreshing = false
let skipGivenUrl = false
let mediaResume: { at: number; paused: boolean } | null = null
const isMedia = computed(() => kind.value === 'video' || kind.value === 'audio')
const htmlSrcdoc = ref('') // html：沙箱 iframe 内容
const htmlRaw = ref('') // html：原始源码文本（供「源码」视图高亮）
// html 视图切换：默认 source（可控、不受缺 CSS 影响、裸标签也可读）；render 切回沙箱 iframe。
const htmlMode = ref<'source' | 'render'>('source')
const pdfData = shallowRef<Uint8Array | null>(null) // pdf：原始字节（浅响应，避免大 TypedArray 被深代理）
const richView = shallowRef<Component | null>(null)
// CSV / TSV：默认表格，可切「原文」（原文才可编辑）。
const isCsv = computed(() => !kind.value && isDelimitedFile(props.name))
const csvMode = ref<'table' | 'source'>('table')
const csvTable = computed(() => isCsv.value && csvMode.value === 'table' && !!richView.value)
const richProps = computed(() => ({ source: { kind: 'csv', text: content.value, name: props.name, tsv: extOf(props.name) === 'tsv' } }))
const apps = useAppsStore()
function coreHandles(name: string): boolean {
  return filePreviewKindOf(name) !== '' || isDelimitedFile(name) || isPlainTextFile(name)
}
// Built-in types always stay in the core viewers, even when an active plugin
// declares the same extension.
const activeHandlerEntry = computed(() => coreHandles(props.name) ? undefined : apps.handlerForExt(extOf(props.name)))
const handlerChoices = computed(() => coreHandles(props.name) ? [] : apps.handlersForExt(extOf(props.name)))
const activeHandlerKey = computed(() => {
  const entry = activeHandlerEntry.value
  return entry ? `${entry.app.installId}|${entry.handler.view}` : ''
})
function needsAppLookup(name: string): boolean {
  return extOf(name) !== '' && filePreviewKindOf(name) === '' && !isDelimitedFile(name) && !isPlainTextFile(name)
}
const pluginTarget = ref<{ installId: string; view: string; name: string; title: string } | null>(null)
const pluginBytes = shallowRef<Uint8Array | null>(null)
const pluginMaxBytes = ref(0)
const catalogApp = ref<PluginListing | null>(null)
const catalogBusy = ref(false)
const installOpen = ref(false)
const catalogInstalled = computed(() => {
  const listing = catalogApp.value
  if (!listing) return undefined
  return (listing.installId ? apps.byInstall(listing.installId) : undefined) ?? apps.byName(listing.name)
})
const catalogEnable = computed(() => catalogInstalled.value?.state === 'disabled')
let installedRefresh = false
const catalogTitle = computed(() => {
  const a = catalogApp.value
  if (!a) return ''
  return locale.value === 'en' ? a.displayName?.en || a.name : a.displayName?.zh || a.name
})
const fleet = useFleetStore()
const machineName = computed(() => {
  const m = fleet.machines.find((x) => x.id === props.machineId)
  return m?.displayName || m?.hostname || ''
})
// 编辑态
const editing = ref(false)
const draft = ref('')
const saving = ref(false)
const saveError = ref('')

// 2 MiB 以上的 Markdown 只显示源码（渲染 + 高亮在主线程，手机会卡死）。
const isMarkdown = computed(() => lang.value === 'markdown' && size.value <= MARKDOWN_RENDER_MAX_BYTES)
const isJson = computed(() => lang.value === 'json' || extOf(props.name) === 'json')
// 压缩成一行的 JSON 显示格式化后的文本；编辑仍编辑原文。
const displayText = computed(() => {
  const code = content.value
  if (!isJson.value || size.value > JSON_FORMAT_MAX_BYTES || code.trim().includes('\n')) return code
  try {
    return JSON.stringify(JSON.parse(code), null, 2)
  } catch {
    return code
  }
})

// 代码高亮 HTML（非 md、有内容时）：lang 命中 hljs 用 lang，否则 auto；失败回落转义纯文本。
// 输出统一过 DOMPurify 收口：hljs/escapeHtml 已转义，再过一道白名单不改变可见
// 输出、与 MarkdownRenderer 同一 sanitizeHtml 单一配置，杜绝任何 v-html 漏配缺口。
const highlighted = computed(() => {
  if (isMarkdown.value) return ''
  const code = displayText.value
  let out = ''
  // 1 MiB 以上不高亮，只转义显示（hljs 整段同步高亮会卡住主线程）。
  if (size.value <= HIGHLIGHT_MAX_BYTES && lang.value && hljs.getLanguage(lang.value)) {
    try {
      out = hljs.highlight(code, { language: lang.value, ignoreIllegals: true }).value
    } catch {
      out = escapeHtml(code)
    }
  } else {
    out = escapeHtml(code)
  }
  return sanitizeHtml(out)
})

// HTML 源码高亮：用 hljs 的 xml 语法（common 包含）；失败回落转义。统一过 sanitizeHtml。
const htmlHighlighted = computed(() => {
  if (kind.value !== 'html') return ''
  let out = ''
  try {
    out = size.value > HIGHLIGHT_MAX_BYTES ? escapeHtml(htmlRaw.value) : hljs.highlight(htmlRaw.value, { language: 'xml', ignoreIllegals: true }).value
  } catch {
    out = escapeHtml(htmlRaw.value)
  }
  return sanitizeHtml(out)
})

function escapeHtml(s: string): string {
  return s.replace(/[&<>"']/g, (c) =>
    c === '&' ? '&amp;' : c === '<' ? '&lt;' : c === '>' ? '&gt;' : c === '"' ? '&quot;' : '&#39;',
  )
}

function revokePreviewUrl() {
  if (previewUrl.value) {
    URL.revokeObjectURL(previewUrl.value)
    previewUrl.value = ''
  }
  if (mediaUrl.value) {
    if (mediaRevoke.value) URL.revokeObjectURL(mediaUrl.value)
    mediaUrl.value = ''
    mediaRevoke.value = false
  }
}

// loadRichPreview 从 OSS 取富预览字节（contentB64 仅兼容离线样例），按 kind
// 转成各分支渲染要用的形态：html 解成文本包沙箱文档；pdf 保留原始字节喂 pdf.js；image 转 blob: URL 给 <img>。
async function loadRichPreview(resp: FileReadResponse, generation: number) {
  if (isMedia.value) {
    // 媒体只要地址：字节由 <video>/<audio> 自己按需拉（Range），这里不碰。
    const got = await mediaPreviewUrl(resp)
    if (generation !== loadGeneration) return
    mediaUrl.value = got.url
    mediaRevoke.value = got.revoke || !!props.actionFile // 会话文件的播放地址是本页的 blob: 地址，用完要释放
    mediaObtainedAt = Date.now()
    return
  }
  const bytes = resp.contentB64 ? decodeFileBytes(resp.contentB64) : new Uint8Array(await (await fetchPreviewBlob(resp)).arrayBuffer())
  if (generation !== loadGeneration) return
  if (kind.value === 'html') {
    const text = decodeText(bytes)
    htmlRaw.value = text
    htmlSrcdoc.value = buildSandboxedHtmlDoc(text)
  } else if (kind.value === 'pdf') {
    pdfData.value = bytes
  } else {
    const blob = new Blob([bytes], { type: resp.mimeType || 'application/octet-stream' })
    previewUrl.value = URL.createObjectURL(blob)
  }
}

async function loadView(view: 'csv'): Promise<Component | null> {
  try {
    return (await VIEW_LOADERS[view]()).default
  } catch {
    failure.value = 'failed'
    return null
  }
}

// 视图自己打不开：CSV 退回原文。
function onViewFailed(err?: unknown) {
  console.warn('[file-preview] view failed', props.name, err)
  if (isCsv.value) {
    csvMode.value = 'source'
    richView.value = null
    return
  }
  richView.value = null
  failure.value = 'failed'
}

type PluginRawResult = { bytes?: Uint8Array; failure?: PreviewFailure; failureMessage?: string; tooLarge?: number }

async function readPluginRaw(limit: number, generation: number): Promise<PluginRawResult> {
  try {
    if (props.actionFile) {
      const resp = await readActionFileContent(props.actionFile, props.name)
      if (generation !== loadGeneration) return {}
      if (resp.status !== 'ok') return { failure: 'failed', failureMessage: resp.error || '' }
      if (resp.contentB64) return { bytes: decodeFileBytes(resp.contentB64) }
      if (resp.mode === 'presigned' && resp.getUrl) {
        const blob = await fetchPreviewBlob(resp)
        return { bytes: new Uint8Array(await blob.arrayBuffer()) }
      }
      return { failure: 'failed' }
    }
    if (props.sessionFile) {
      const resp = await readSessionFileContent(props.sessionFile.sessionId, props.sessionFile.fileRef, props.name, props.sessionFile.size)
      if (generation !== loadGeneration) return {}
      if (resp.status !== 'ok') return { failure: 'failed', failureMessage: resp.error || '' }
      if (resp.contentB64) return { bytes: decodeFileBytes(resp.contentB64) }
      if (resp.getUrl) {
        const blob = await fetchPreviewBlob(resp)
        return { bytes: new Uint8Array(await blob.arrayBuffer()) }
      }
      return { failure: 'failed' }
    }
    const resp = await readFileContent(props.machineId ?? '', props.root ?? '', props.relPath ?? '', { maxBytes: limit, rawMaxBytes: limit })
    if (generation !== loadGeneration) return {}
    if (resp.status !== 'ok') {
      if (resp.failure === 'tooLarge') return { tooLarge: limit }
      return { failure: resp.failure ?? 'retry' }
    }
    if (resp.binary) return { failure: 'failed' }
    if (resp.contentB64) return { bytes: decodeFileBytes(resp.contentB64) }
    if (resp.mode === 'presigned') {
      const blob = await fetchPreviewBlob(resp)
      return { bytes: new Uint8Array(await blob.arrayBuffer()) }
    }
    return { failure: 'failed' }
  } catch {
    return { failure: 'retry' }
  }
}

async function enableCatalogApp() {
  const installed = catalogInstalled.value
  if (!installed || catalogBusy.value) return
  catalogBusy.value = true
  try {
    await pluginsApi.setState(installed.installId, 'active')
    await apps.load(true)
  } catch {
    failure.value = 'uninstalled'
  } finally {
    catalogBusy.value = false
  }
  if (activeHandlerEntry.value) {
    catalogApp.value = null
    failure.value = ''
    void load()
  }
}
function openInstall() {
  if (!catalogApp.value) return
  if (catalogEnable.value) {
    void enableCatalogApp()
    return
  }
  installOpen.value = true
}
async function onInstalled() {
  installOpen.value = false
  installedRefresh = true
  try {
    await apps.load(true)
  } finally {
    installedRefresh = false
  }
  catalogApp.value = null
  failure.value = ''
  if (activeHandlerEntry.value) void load()
  else failure.value = 'uninstalled'
}
function onHandlerSelect(e: Event) {
  const value = (e.target as HTMLSelectElement).value
  if (!value) return
  apps.setHandlerForExt(extOf(props.name), value)
  catalogApp.value = null
  void load()
}
function onAppFailed(code: string) {
  const map: Record<string, PreviewFailure> = {
    ooxml_unsafe_archive: 'unsafe',
    ooxml_external_link_or_macro: 'unsafe',
    unsafe_archive: 'unsafe',
    external_link_or_macro: 'unsafe',
    ooxml_encrypted: 'encrypted',
    encrypted: 'encrypted',
    encrypted_file: 'encrypted',
    corrupt_file: 'failed',
    failed_timeout: 'timeout',
    timeout: 'timeout',
    host_outdated: 'hostOutdated',
    handler_not_installed: 'uninstalled',
  }
  failure.value = map[code] ?? 'failed'
  pluginTarget.value = null
  pluginBytes.value = null
}

/** 还没读到响应时按文件名猜的视图：决定这次请求带多大的 maxBytes。 */
function guessView(name: string): PreviewView {
  if (isDelimitedFile(name)) return 'csv'
  return filePreviewKindOf(name) || 'text'
}

function tooLarge(limit: number) {
  failureLimit.value = limit
  failure.value = 'tooLarge'
}

async function load() {
  const generation = ++loadGeneration
  saving.value = false
  loading.value = true
  error.value = ''
  failure.value = ''
  failureMessage.value = ''
  editing.value = false
  saveError.value = ''
  revokePreviewUrl()
  kind.value = ''
  htmlSrcdoc.value = ''
  htmlRaw.value = ''
  htmlMode.value = 'source' // 每次换文件回默认源码视图
  pdfData.value = null
  richView.value = null
  csvMode.value = 'table'
  content.value = ''
  lang.value = ''
  size.value = props.sessionFile?.size ?? props.actionFile?.size ?? 0
  pluginTarget.value = null
  pluginBytes.value = null
  pluginMaxBytes.value = 0
  catalogApp.value = null
  catalogBusy.value = false
  mediaReloadFailed.value = false
  mediaMetaOk = false
  mediaRefreshed.value = false
  mediaRefreshing = false
  mediaResume = null
  bodyNext.value = undefined
  bodyBusy = false
  resetBodyPaging()
  const maxBytes = maxBytesOf(guessView(props.name))
  try {
    if (props.convBody) {
      size.value = props.convBody.bytes
      await loadBodyPage(generation, true)
      return
    }
    if (!props.groupFile) {
      const waits = apps.loaded ? [] : [apps.load()]
      // 只有轮到应用处理的类型才读选定的处理器。
      if (!coreHandles(props.name)) waits.push(apps.loadPreferences())
      if (waits.length) await Promise.all(waits)
      if (generation !== loadGeneration) return
    }
    const handlerEntry = activeHandlerEntry.value
    if (handlerEntry && !props.groupFile) {
      const limit = handlerEntry.handler.maxBytes
      if ((props.sessionFile || props.actionFile) && size.value > limit) return tooLarge(limit)
      const raw = await readPluginRaw(limit, generation)
      if (generation !== loadGeneration) return
      if (raw.tooLarge) return tooLarge(raw.tooLarge)
      if (raw.failure) {
        failure.value = raw.failure
        failureMessage.value = raw.failureMessage ?? ''
        return
      }
      if (!raw.bytes) {
        failure.value = 'failed'
        return
      }
      if (raw.bytes.byteLength > limit) return tooLarge(limit)
      size.value = raw.bytes.byteLength
      pluginMaxBytes.value = limit
      pluginTarget.value = { installId: handlerEntry.app.installId, view: handlerEntry.handler.view, name: props.name, title: handlerEntry.app.title }
      pluginBytes.value = raw.bytes
      return
    }
    if (!props.groupFile && needsAppLookup(props.name)) {
      const ext = extOf(props.name)
      const listing = await previewAppForExt(ext)
      if (generation !== loadGeneration) return
      if (!listing && previewCatalogFailed(ext)) {
        failure.value = 'retry'
        return
      }
      if (listing) {
        catalogApp.value = listing
        failure.value = 'uninstalled'
        return
      }
    }
    // 宿主给了视频播放地址：直接用，不向电脑要。
    if (props.mediaUrl && !skipGivenUrl && !props.sessionFile && filePreviewKindOf(props.name) === 'video') {
      kind.value = 'video'
      mediaUrl.value = props.mediaUrl
      mediaObtainedAt = Date.now()
      return
    }
    // 临时文件的大小事先就知道：超限连地址都不去要。
    if ((props.sessionFile || props.actionFile) && size.value > maxBytes) return tooLarge(maxBytes)
    const resp: FileReadResult = props.actionFile
      ? await readActionFileContent(props.actionFile, props.name)
      : props.groupFile
      ? await readGroupFileContent(props.groupFile, props.name)
      : props.sessionFile
      ? await readSessionFileContent(
          props.sessionFile.sessionId, props.sessionFile.fileRef, props.name, props.sessionFile.size)
      : await readFileContent(props.machineId ?? '', props.root ?? '', props.relPath ?? '', { maxBytes })
    if (generation !== loadGeneration) return
    if (resp.status !== 'ok') {
      if (props.sessionFile || props.groupFile) {
        failure.value = 'failed'
        failureMessage.value = resp.error || ''
      } else if (resp.failure === 'tooLarge') {
        tooLarge(maxBytes)
      } else {
        failure.value = resp.failure ?? 'retry'
      }
      return
    }
    size.value = resp.size ?? size.value
    if (resp.binary) {
      failure.value = 'unsupported'
      return
    }
    // 旧版电脑端不认 maxBytes：按响应里的 size 兜底，超限就不再去取字节。
    const limit = maxBytesOf(resp.kind || (isDelimitedFile(props.name) ? 'csv' : 'text'))
    if (size.value > limit) return tooLarge(limit)
    if (resp.kind) {
      kind.value = resp.kind
      await loadRichPreview(resp, generation)
      return
    }
    if (resp.contentB64) {
      content.value = decodeFileContent(resp.contentB64)
    } else {
      const blob = await fetchPreviewBlob(resp)
      const bytes = new Uint8Array(await blob.arrayBuffer())
      if (generation !== loadGeneration) return
      if (bytes.subarray(0, 8192).includes(0)) { failure.value = 'unsupported'; return }
      content.value = decodeText(bytes)
    }
    lang.value = resp.lang ?? ''
    if (isCsv.value) {
      const view = await loadView('csv')
      if (generation !== loadGeneration) return
      if (view) richView.value = view
      else { failure.value = ''; csvMode.value = 'source' }
    }
  } catch {
    if (generation !== loadGeneration) return
    failure.value = 'retry'
  } finally {
    if (generation === loadGeneration) loading.value = false
  }
}

/** 完整输出取一页：首页取不到就收起弹框并提示；后面的页取不到只提示，已显示的内容不动。 */
async function loadBodyPage(generation: number, first: boolean) {
  const b = props.convBody
  const at = first ? 0 : bodyNext.value
  if (!b || at === undefined || bodyBusy || bodyRetryTimer || bodyStalled.value) return
  bodyBusy = true
  bodyAbort = new AbortController()
  let failed = false
  try {
    const page = await readConvBody(b.sessionId, b.blobId, at, undefined, bodyAbort.signal)
    if (generation !== loadGeneration) return
    content.value = first ? page.content : content.value + page.content
    bodyNext.value = page.nextOffset !== undefined && page.nextOffset > at ? page.nextOffset : undefined
    bodyRetryDelay = 0
    bodyFails = 0
  } catch {
    if (generation !== loadGeneration) return
    failed = true
    if (bodyFailedAt !== at) toast(t('preview.convBody.failed'), 3000)
    bodyFailedAt = at
    if (first) emit('close')
  } finally {
    bodyBusy = false
  }
  if (generation !== loadGeneration || first) return
  if (!failed) {
    await fillBody(generation)
    return
  }
  // 同一次打开里连续失败满 5 次：不再自动重试，留一个「重试」按钮等用户来点。
  if (++bodyFails >= BODY_AUTO_RETRIES) {
    bodyStalled.value = true
    return
  }
  bodyRetryDelay = Math.min(30_000, bodyRetryDelay ? bodyRetryDelay * 2 : 1000)
  bodyRetryTimer = setTimeout(() => {
    bodyRetryTimer = undefined
    void fillBody(generation)
  }, bodyRetryDelay)
}
/** 后面的页停在失败上：用户点「重试」，计数清零后接着取。 */
function retryBody() {
  bodyFails = 0
  bodyStalled.value = false
  bodyRetryDelay = 0
  void loadBodyPage(loadGeneration, false)
}
/** 内容不够一屏（没有滚动条可滚）或已翻到底时接着取下一页。 */
async function fillBody(generation: number) {
  await nextTick()
  const el = bodyEl.value
  if (generation !== loadGeneration || !el || bodyNext.value === undefined) return
  if (el.scrollHeight - el.scrollTop - el.clientHeight < 200) await loadBodyPage(generation, false)
}
watch(loading, (v) => {
  if (!v && props.convBody) void fillBody(loadGeneration)
})
function onBodyScroll() {
  if (props.convBody && !loading.value) void fillBody(loadGeneration)
}

function onMediaMeta(e: Event) {
  const v = e.target as HTMLVideoElement
  mediaMetaOk = true
  mediaRefreshing = false
  if (mediaResume) {
    v.currentTime = mediaResume.at
    if (!mediaResume.paused) void v.play().catch(() => {})
    mediaResume = null
  }
  props.onMediaReady?.(mediaUrl.value, mediaObtainedAt, Number.isFinite(v.duration) ? v.duration * 1000 : undefined)
}
async function refreshMedia(v: HTMLVideoElement) {
  const generation = loadGeneration
  mediaResume = { at: v.currentTime, paused: v.paused }
  mediaRefreshed.value = true
  mediaRefreshing = true
  mediaMetaOk = false
  try {
    const resp = await readFileContent(props.machineId ?? '', props.root ?? '', props.relPath ?? '', { maxBytes: maxBytesOf('video') })
    if (generation !== loadGeneration) return
    if (resp.status !== 'ok') throw new Error(resp.error)
    const got = await mediaPreviewUrl(resp)
    if (generation !== loadGeneration) return
    mediaUrl.value = got.url
    mediaObtainedAt = Date.now()
  } catch {
    if (generation === loadGeneration) mediaReloadFailed.value = true
  }
}
function onVideoError(e: Event) {
  if (mediaRefreshing) mediaReloadFailed.value = true
  else if (!mediaMetaOk) error.value = t('preview.mediaFailed')
  else if (!mediaRefreshed.value) void refreshMedia(e.target as HTMLVideoElement)
  else mediaReloadFailed.value = true
}
function retryMedia() {
  skipGivenUrl = true
  void load()
}

// 未保存改动（编辑态且正文与磁盘内容不同）。宿主据此守 Esc / 遮罩关闭，避免一键丢稿。
const dirty = computed(() => editing.value && draft.value !== content.value)
watch(dirty, (v) => emit('dirty', v), { immediate: true })
onBeforeUnmount(() => emit('dirty', false))

// Markdown 里指向本机文件的图片：相对路径按这份文件所在目录算，绝对路径必须落在 root 之下；读出来做成本页的 blob: 地址。
// 会话临时文件（没有目录）与跳出 root 的一律读不了，交给渲染器出「没能打开」。组件卸载时统一释放。
const localImageUrls = new Map<string, string>()
async function resolveLocalImage(src: string): Promise<string | null> {
  if (props.sessionFile || props.groupFile || props.actionFile || !props.machineId || props.root === undefined) return null
  const rel = localImageRel(src, props.root, props.relPath ?? '')
  if (!rel) return null
  const hit = localImageUrls.get(rel)
  if (hit) return hit
  const resp = await readFileContent(props.machineId, props.root, rel, { maxBytes: maxBytesOf('image') })
  if (resp.status !== 'ok') return null
  const blob = resp.contentB64 ? new Blob([decodeFileBytes(resp.contentB64) as BlobPart], { type: resp.mimeType }) : await fetchPreviewBlob(resp)
  const url = URL.createObjectURL(blob)
  localImageUrls.set(rel, url)
  return url
}
function revokeLocalImages() {
  for (const u of localImageUrls.values()) URL.revokeObjectURL(u)
  localImageUrls.clear()
}
onBeforeUnmount(revokeLocalImages)

function startEdit() {
  draft.value = content.value
  saveError.value = ''
  editing.value = true
}
function cancelEdit() {
  editing.value = false
  saveError.value = ''
}
// Ctrl+S / ⌘S 保存（编辑器通行习惯）：不掐掉浏览器默认的话会弹「保存网页」对话框。
function onEditorKeydown(e: KeyboardEvent) {
  if ((e.ctrlKey || e.metaKey) && !e.altKey && (e.key === 's' || e.key === 'S')) {
    e.preventDefault()
    if (!saving.value) void save()
  }
}
async function save() {
  // 🔴 临时文件那一路没有「写回去」的地方（字节在对象存储上）。编辑按钮本就不出现，
  // 这里再挡一道：入口没了不等于函数调不到（Ctrl+S 那条快捷键也走这里）。
  if (props.sessionFile || props.groupFile || props.actionFile || !props.machineId) return
  const generation = loadGeneration
  saving.value = true
  saveError.value = ''
  try {
    const resp = await writeFileContent(props.machineId, props.root ?? '', props.relPath ?? '', draft.value)
    if (generation !== loadGeneration) return
    if (resp.status !== 'ok') {
      saveError.value = resp.error || t('preview.saveFailed')
      return
    }
    // 保存成功：退出编辑态并重新拉取，确认看到的是 daemon 写回后的真实内容。
    editing.value = false
    await load()
  } catch (e) {
    if (generation !== loadGeneration) return
    saveError.value = e instanceof Error ? e.message : String(e)
  } finally {
    if (generation === loadGeneration) saving.value = false
  }
}

// ── 全屏：优先原生 Fullscreen API（Esc 自动退），回落 CSS 全屏铺满层。 ──
const rootEl = ref<HTMLElement | null>(null)
const isFull = ref(false) // 原生全屏态（fullscreenchange 同步）
const cssFull = ref(false) // 原生 API 不可用时的 CSS 兜底全屏态
const fullscreenActive = computed(() => isFull.value || cssFull.value)

// ── 图片查看器：适应容器为 100%，滚轮/按钮缩放，放大后拖拽平移。 ──
const imageViewport = ref<HTMLElement | null>(null)
// 缩放 / 拖动 / 捏合的算法只有 useImageZoom 那一份（对话里的看大图共用）；预览允许缩小到一半、放大到六倍。
const {
  scale: imageScale,
  dragging: imageDragging,
  transform: imageTransform,
  setScale: setImageScale,
  reset: resetImageView,
  clampPan: clampImagePan,
  onWheel: onImageWheel,
  onPointerDown: onImagePointerDown,
  onPointerMove: onImagePointerMove,
  onPointerUp: onImagePointerUp,
} = useImageZoom(imageViewport, { min: 0.5, max: 6 })
const imageZoomLabel = computed(() => `${Math.round(imageScale.value * 100)}%`)

function onFsChange() {
  isFull.value = document.fullscreenElement === rootEl.value
  requestAnimationFrame(clampImagePan)
}

async function toggleFull() {
  const el = rootEl.value
  if (!el) return
  if (fullscreenActive.value) {
    // 退出：原生优先，否则清 CSS 兜底。
    if (document.fullscreenElement) {
      try {
        await document.exitFullscreen()
      } catch {
        /* 忽略：状态由 fullscreenchange 兜底 */
      }
    }
    cssFull.value = false
    requestAnimationFrame(clampImagePan)
    return
  }
  // 进入：先试原生，抛错或无 API 则回落 CSS 全屏。
  if (typeof el.requestFullscreen === 'function') {
    try {
      await el.requestFullscreen()
      return
    } catch {
      /* 回落 CSS */
    }
  }
  cssFull.value = true
  requestAnimationFrame(clampImagePan)
}

// CSS 兜底态下按 Esc 退出（原生态由浏览器自身处理 Esc，不重复绑定）。
function onKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape' && cssFull.value) {
    e.stopPropagation()
    cssFull.value = false
  }
}

onMounted(() => {
  document.addEventListener('fullscreenchange', onFsChange)
  window.addEventListener('keydown', onKeydown, true)
  window.addEventListener('resize', clampImagePan)
})
onBeforeUnmount(() => {
  document.removeEventListener('fullscreenchange', onFsChange)
  window.removeEventListener('keydown', onKeydown, true)
  window.removeEventListener('resize', clampImagePan)
  // 卸载时若仍处原生全屏，退出避免遗留全屏态。
  if (document.fullscreenElement === rootEl.value) void document.exitFullscreen().catch(() => {})
})

// 逐项比较：宿主重渲染时传来值相同的新对象，不重新读取。
watch(
  [
    () => props.machineId, () => props.root, () => props.relPath,
    // 临时文件那一路的身份是 sessionId + ref：漏了它，面板里换一个文件不会重新加载。
    () => props.sessionFile?.sessionId, () => props.sessionFile?.fileRef,
    // 群文件那一路的身份是群 + 路径 + 版本。
    () => props.groupFile?.groupId, () => props.groupFile?.path, () => props.groupFile?.version,
    () => props.actionFile?.taskId, () => props.actionFile?.path, () => props.actionFile?.version,
    () => props.convBody?.sessionId, () => props.convBody?.blobId,
  ],
  () => {
    resetImageView()
    void load()
  },
  { immediate: true },
)
watch(activeHandlerKey, (key) => {
  if (installedRefresh || loading.value) return
  if (key && pluginTarget.value?.installId === activeHandlerEntry.value?.app.installId) return
  if (key || pluginTarget.value) void load()
})

onBeforeUnmount(() => { ++loadGeneration; resetBodyPaging(); revokePreviewUrl() })
</script>

<template>
  <div ref="rootEl" class="filepreview" :class="{ 'css-full': cssFull }">
    <div class="fp-head">
      <span class="fp-name" :title="relPath ?? groupFile?.path ?? actionFile?.path">{{ name }}</span>
      <span v-if="handlerChoices.length > 1" class="fp-handler" :title="t('preview.app.switchHandler')">
        <select class="fp-btn" :value="activeHandlerEntry?.app.installId ?? ''" :aria-label="t('preview.app.switchHandler')" data-testid="preview-handler-switch" @change="onHandlerSelect">
          <option v-for="choice in handlerChoices" :key="choice.app.installId" :value="choice.app.installId">{{ choice.app.title }}</option>
        </select>
      </span>
      <span class="fp-spacer"></span>
      <!-- 宿主要在表头加自己的操作（比如对话页变更卡里的「下载」）就放进这个槽。 -->
      <slot name="actions" />
      <!-- HTML 渲染/源码切换：默认源码高亮，可切沙箱渲染。 -->
      <!-- CSV / TSV 表格 / 原文切换：原文才可编辑。 -->
      <div v-if="isCsv && !failure && !error && !loading && !editing" class="fp-seg" role="group" data-testid="csv-mode">
        <button class="fp-seg-btn" :class="{ on: csvMode === 'table' }" :disabled="!richView" @click="csvMode = 'table'">
          {{ t('preview.sheet.table') }}
        </button>
        <button class="fp-seg-btn" :class="{ on: csvMode === 'source' }" @click="csvMode = 'source'">
          {{ t('preview.sheet.source') }}
        </button>
      </div>
      <div v-if="kind === 'html' && !error" class="fp-seg" role="group">
        <button class="fp-seg-btn" :class="{ on: htmlMode === 'source' }" @click="htmlMode = 'source'">
          {{ t('preview.html.source') }}
        </button>
        <button class="fp-seg-btn" :class="{ on: htmlMode === 'render' }" @click="htmlMode = 'render'">
          {{ t('preview.html.render') }}
        </button>
      </div>
      <button
        v-if="!failure && !kind && !error && !editing && !sessionFile && !groupFile && !actionFile && !convBody && !csvTable && !pluginTarget"
        class="fp-btn"
        :disabled="loading"
        @click="startEdit"
      >
        {{ t('preview.edit') }}
      </button>
      <template v-if="editing">
        <button class="fp-btn primary" :disabled="saving" @click="save">{{ t('preview.save') }}</button>
        <button class="fp-btn" :disabled="saving" @click="cancelEdit">{{ t('preview.cancel') }}</button>
      </template>
      <div v-if="kind === 'image' && !error && !loading" class="fp-zoom" role="group" :aria-label="t('preview.zoomControls')">
        <button
          type="button"
          class="fp-zoom-btn"
          :aria-label="t('preview.zoomOut')"
          :disabled="imageScale <= 0.5"
          @click="setImageScale(imageScale / 1.2)"
        >−</button>
        <output class="fp-zoom-value" aria-live="polite">{{ imageZoomLabel }}</output>
        <button
          type="button"
          class="fp-zoom-btn"
          :aria-label="t('preview.zoomIn')"
          :disabled="imageScale >= 6"
          @click="setImageScale(imageScale * 1.2)"
        >+</button>
        <button type="button" class="fp-zoom-reset" @click="resetImageView">{{ t('preview.zoomReset') }}</button>
      </div>
      <!-- 全屏 / 退出全屏：对图片/pdf/html/源码/文档/表格/演示文稿都生效；不含错误/加载/文件卡。 -->
      <button
        v-if="!error && !loading && !failure"
        class="fp-btn"
        :aria-pressed="fullscreenActive"
        :title="fullscreenActive ? t('preview.exitFull') : t('preview.full')"
        @click="toggleFull"
      >
        {{ fullscreenActive ? t('preview.exitFull') : t('preview.full') }}
      </button>
      <button v-if="!embedded" class="fp-btn" @click="emit('close')">{{ t('preview.close') }}</button>
    </div>

    <div v-if="saveError" class="fp-err">{{ saveError }}</div>

    <div
      ref="bodyEl"
      class="fp-body"
      @scroll.passive="onBodyScroll"
      :class="{
        centered: loading || !!error || !!failure || isMedia || kind === 'pdf',
        'image-mode': kind === 'image' && !loading && !error && !failure,
        'media-mode': isMedia && !loading && !error && !failure,
        'office-mode': csvTable && !loading && !error && !failure && !editing,
        'app-mode': !!pluginTarget && !loading && !error && !failure,
      }"
    >
      <div v-if="loading" class="fp-empty fp-loading" data-testid="file-preview-loading">
        <span class="fp-bar" aria-hidden="true"></span>
        <span>{{ t('preview.loading') }}</span>
        <span v-if="size > LARGE_FILE_HINT_BYTES" class="fp-loading-sub">{{ t('preview.loadingLarge') }}</span>
      </div>
      <div v-else-if="mediaReloadFailed" class="fp-empty fp-media-failed" data-testid="file-preview-media-reload-failed">
        <span>{{ t('preview.mediaReloadFailed') }}</span>
        <button type="button" class="fp-btn" data-testid="file-preview-media-retry" @click="retryMedia">{{ t('preview.retry') }}</button>
      </div>
      <div v-else-if="error" class="fp-empty fp-errtext" data-testid="file-preview-error">{{ error }}</div>
      <AppFileView
        v-else-if="pluginTarget && pluginBytes"
        :key="`${pluginTarget.installId}:${pluginTarget.view}:${pluginTarget.name}`"
        :install-id="pluginTarget.installId"
        :view="pluginTarget.view"
        :name="pluginTarget.name"
        :bytes="pluginBytes"
        :max-bytes="pluginMaxBytes"
        :file-handlers="activeHandlerEntry?.app.plugin.app?.fileHandlers ?? []"
        @failed="onAppFailed"
      />
      <PreviewFallbackCard
        v-else-if="failure"
        :name="name"
        :size="size"
        :state="failure"
        :limit="failureLimit"
        :machine-name="machineName"
        :message="failureMessage"
        :app="catalogApp ? { name: catalogApp.name, title: catalogTitle } : undefined"
        :enable="catalogEnable"
        :installing="catalogBusy"
        :download="download"
        @retry="load"
        @install="openInstall"
      />
      <div
        v-else-if="kind === 'image'"
        ref="imageViewport"
        class="fp-image-viewport"
        :class="{ dragging: imageDragging, zoomed: imageScale > 1 }"
        data-testid="image-viewport"
        @wheel="onImageWheel"
        @pointerdown="onImagePointerDown"
        @pointermove="onImagePointerMove"
        @pointerup="onImagePointerUp"
        @pointercancel="onImagePointerUp"
        @dblclick="resetImageView"
      >
        <img
          :src="previewUrl"
          class="fp-image"
          :alt="name"
          :style="{ transform: imageTransform }"
          draggable="false"
        />
        <span class="fp-image-help">{{ t('preview.zoomHint') }}</span>
      </div>
      <!-- 媒体在线播放：src 是对象存储预签名直链（无对象存储时才是 blob:），浏览器自己发 Range 请求，
           点开就播、拖进度条从哪儿续都行。playsinline 让 iOS 在页内播而不是自动全屏接管。 -->
      <div
        v-else-if="isMedia && mediaUrl"
        class="fp-media-wrap"
        :class="kind === 'audio' ? 'audio' : 'video'"
        data-testid="media-viewport"
      >
        <video
          v-if="kind === 'video'"
          class="fp-video"
          :src="mediaUrl"
          controls
          playsinline
          preload="metadata"
          :autoplay="autoplay && !mediaRefreshed"
          @loadedmetadata="onMediaMeta"
          @error="onVideoError"
        ></video>
        <audio
          v-else
          class="fp-audio"
          :src="mediaUrl"
          controls
          preload="metadata"
          @error="error = t('preview.mediaFailed')"
        ></audio>
      </div>
      <!-- fp-pdf-wrap 外层由本组件自己产出（分支选择 + 旁路/内联取字节是本组件职责，单测据此断言，
           不依赖内层 PdfPreview 异步子组件真渲染——那部分交给 Playwright E2E）。 -->
      <div v-else-if="kind === 'pdf' && pdfData" class="fp-pdf-wrap" :data-bytes="pdfData.length">
        <PdfPreview :data="pdfData" class="fp-pdf" />
      </div>
      <!-- html 富预览：默认「源码」高亮（可控、不受缺 CSS 影响、裸标签也可读）；
           切「渲染」= srcdoc + 空 sandbox（不含 allow-scripts / allow-same-origin 等任何 token）+
           buildSandboxedHtmlDoc 注入的严格 CSP 双保险——文档内容含任何 <script> 一律不执行。 -->
      <pre v-else-if="kind === 'html' && htmlMode === 'source'" class="fp-code"><code v-html="htmlHighlighted"></code></pre>
      <iframe v-else-if="kind === 'html'" class="fp-html-frame" sandbox="" :srcdoc="htmlSrcdoc"></iframe>
      <textarea
        v-else-if="editing"
        v-model="draft"
        class="fp-editor"
        spellcheck="false"
        @keydown="onEditorKeydown"
      ></textarea>
      <component :is="richView" v-else-if="csvTable" v-bind="richProps" @failed="onViewFailed" />
      <MarkdownRenderer v-else-if="isMarkdown" :text="content" :variant="groupFile || actionFile ? 'doc' : 'chat'" :resolve-local-image="resolveLocalImage" class="fp-md" />
      <!-- 代码 / 纯文本：高亮 HTML 已转义（escapeHtml / hljs 输出），v-html 安全。 -->
      <pre v-else class="fp-code"><code v-html="highlighted"></code></pre>
      <p v-if="convBody && !loading && !error && !failure && bodyNext === undefined" class="fp-end" data-testid="conv-body-end">{{ t('preview.convBody.end') }}</p>
      <p v-else-if="convBody && !loading && !error && !failure && bodyStalled" class="fp-end">
        <button type="button" class="fp-btn" data-testid="file-preview-body-retry" @click="retryBody">{{ t('preview.retry') }}</button>
      </p>
    </div>
  </div>
  <PreviewInstallDialog v-if="installOpen && catalogApp" :listing="catalogApp" @close="installOpen = false" @installed="onInstalled" />
</template>

<style scoped>
.filepreview {
  display: flex;
  flex-direction: column;
  height: 100%;
  min-height: 0;
}
/* 头部水平内边距与正文对齐到 24px（[修真机反馈：预览正文紧贴 900px 弹框边界、显挤]）：
   border-bottom 仍满宽（padding 在元素内、border 在边缘），标题/按钮内缩与正文左缘对齐。 */
.fp-head {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 10px 24px;
  border-bottom: 1px solid var(--line);
  flex: none;
}
.fp-name {
  font-size: 12.5px;
  font-weight: 600;
  color: var(--ink-1);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  max-width: 60%;
}
.fp-spacer {
  flex: 1;
}
/* 窄屏：表头按钮多（下载 / 编辑 / 全屏 / 关闭）时文件名独占一行，不被挤成两三个字再加省略号。 */
@media (max-width: 520px) {
  .fp-head {
    flex-wrap: wrap;
    row-gap: 6px;
    padding: 10px 14px;
  }
  .fp-name {
    flex: 1 1 100%;
    max-width: 100%;
  }
  .fp-spacer {
    display: none;
  }
}
/* 宿主放进表头 actions 槽的按钮写 class="fp-btn"，与表头自带按钮同一个样子。 */
.fp-btn, :slotted(.fp-btn) {
  border: 1px solid var(--line);
  background: none;
  color: var(--ink-2);
  font-size: 11.5px;
  padding: 3px 9px;
  border-radius: 5px;
  cursor: pointer;
}
.fp-btn:hover:not(:disabled), :slotted(.fp-btn:hover:not(:disabled)) {
  border-color: var(--azure);
  color: var(--azure);
}
.fp-btn.primary {
  background: var(--azure);
  border-color: var(--azure);
  color: var(--on-accent);
}
.fp-zoom {
  display: inline-flex;
  align-items: center;
  overflow: hidden;
  border: 1px solid var(--line);
  border-radius: 6px;
  background: var(--paper);
}
.fp-zoom button {
  min-height: 28px;
  border: 0;
  border-radius: 0;
  background: transparent;
  color: var(--ink-2);
  cursor: pointer;
}
.fp-zoom button:hover:not(:disabled) {
  background: var(--paper-3);
  color: var(--azure);
}
.fp-zoom button:disabled {
  cursor: default;
  opacity: .35;
}
.fp-zoom-btn {
  width: 29px;
  padding: 0;
  font-size: 16px;
}
.fp-zoom-value {
  min-width: 44px;
  color: var(--ink-2);
  font-size: 11px;
  text-align: center;
  font-variant-numeric: tabular-nums;
}
.fp-zoom-reset {
  padding: 0 9px;
  border-left: 1px solid var(--line) !important;
  font-size: 11px;
}
/* 渲染/源码 segmented 切换：贴 skin token、克制，选中态 azure。 */
.fp-seg {
  display: inline-flex;
  border: 1px solid var(--line);
  border-radius: 5px;
  overflow: hidden;
}
.fp-seg-btn {
  border: none;
  background: none;
  color: var(--ink-2);
  font-size: 11.5px;
  padding: 3px 10px;
  cursor: pointer;
}
.fp-seg-btn + .fp-seg-btn {
  border-left: 1px solid var(--line);
}
.fp-seg-btn:hover:not(.on) {
  color: var(--azure);
}
.fp-seg-btn.on {
  background: var(--azure);
  color: var(--on-accent);
}
.fp-btn:disabled {
  opacity: 0.5;
  cursor: default;
}
/* 正文给到与全站阅读面板一致的水平内边距（会话页用 28px、本弹框 900px 宽取 24px），
   纵向略增到 16px——此前 8px 让 md 正文/代码块紧贴弹框左右边界显挤（[修真机反馈]）。 */
.fp-body {
  flex: 1;
  min-height: 0;
  overflow: auto;
  padding: 16px 24px 20px;
}
/* PDF、音视频、文件卡和加载 / 出错提示：矮于可视区时上下居中。
   用自动外边距而不是 justify-content：内容更高时外边距归零，从顶部开始，能滚到顶和底。 */
.fp-body.centered {
  display: flex;
  flex-direction: column;
  padding-block: 16px;
}
.fp-body.centered > * {
  flex: none;
  margin-block: auto;
}
/* 媒体铺满：播放器自己有一圈控制条，再套内边距会把可视区挤小。 */
.fp-body.media-mode {
  padding: 12px;
}
.fp-body.image-mode {
  overflow: hidden;
  padding: 0;
  background:
    linear-gradient(45deg, rgb(127 151 170 / 4%) 25%, transparent 25%, transparent 75%, rgb(127 151 170 / 4%) 75%),
    linear-gradient(45deg, rgb(127 151 170 / 4%) 25%, transparent 25%, transparent 75%, rgb(127 151 170 / 4%) 75%),
    var(--paper);
  background-position: 0 0, 10px 10px;
  background-size: 20px 20px;
}
.fp-body.office-mode {
  display: flex;
  flex-direction: column;
  overflow: hidden;
}
.fp-body.office-mode > * {
  flex: 1;
  min-height: 0;
}
.fp-body.app-mode {
  display: flex;
  flex-direction: column;
  overflow: hidden;
  padding: 0;
}
.fp-body.app-mode > * {
  flex: 1 1 auto;
  min-height: 0;
}
.fp-handler select {
  height: 26px;
  padding: 0 6px;
}
.fp-loading {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 6px;
}
.fp-loading-sub {
  font-size: 11.5px;
}
/* 细进度条：不知道总进度，来回滑动表示「还在取」。 */
.fp-bar {
  position: relative;
  width: min(220px, 60%);
  height: 2px;
  margin-bottom: 6px;
  overflow: hidden;
  border-radius: 2px;
  background: var(--line);
}
.fp-bar::after {
  content: '';
  position: absolute;
  inset: 0 auto 0 0;
  width: 40%;
  border-radius: 2px;
  background: var(--azure);
  animation: fp-bar 1.2s ease-in-out infinite;
}
@keyframes fp-bar {
  from { transform: translateX(-100%); }
  to { transform: translateX(250%); }
}
@media (prefers-reduced-motion: reduce) {
  .fp-bar::after { animation: none; width: 100%; opacity: 0.5; }
}
.fp-end {
  margin: 12px 0 0;
  font-size: 11.5px;
  color: var(--ink-faint);
  text-align: center;
}
.fp-empty {
  padding: 24px 12px;
  font-size: 12px;
  color: var(--ink-faint);
  text-align: center;
}
.fp-errtext {
  color: var(--vermilion);
}
.fp-media-failed {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 10px;
}
.fp-err {
  margin: 8px 24px 0;
  padding: 5px 8px;
  font-size: 11.5px;
  color: var(--vermilion);
  background: var(--verm-wash);
  border-radius: 6px;
  flex: none;
}
.fp-code {
  margin: 0;
  font-family: var(--mono);
  font-size: 12px;
  line-height: 1.55;
  white-space: pre;
  color: var(--ink);
}
.fp-editor {
  width: 100%;
  height: 100%;
  box-sizing: border-box;
  resize: none;
  border: 1px solid var(--line);
  border-radius: 6px;
  padding: 8px;
  font-family: var(--mono);
  font-size: 12px;
  line-height: 1.55;
  color: var(--ink);
  background: var(--paper);
}
/* highlight.js token 配色（与 MarkdownRenderer 同款轻量内联，避免引整套 theme css）。 */
.fp-code :deep(.hljs-keyword),
.fp-code :deep(.hljs-built_in) {
  color: var(--azure);
}
.fp-code :deep(.hljs-string),
.fp-code :deep(.hljs-attr) {
  color: var(--teal);
}
.fp-code :deep(.hljs-comment) {
  color: var(--ink-faint);
  font-style: italic;
}
.fp-code :deep(.hljs-number),
.fp-code :deep(.hljs-literal) {
  color: var(--vermilion);
}
/* 图片查看器：由画布居中图片，但绝不把 img 元素本身拉伸成画布尺寸。
   img 按天然横纵比在 max-width/max-height 内适应；transform 只负责等比缩放和平移。 */
.fp-image-viewport {
  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  width: 100%;
  height: 100%;
  min-height: 260px;
  overflow: hidden;
  cursor: zoom-in;
  touch-action: none;
  user-select: none;
}
.fp-image-viewport.zoomed {
  cursor: grab;
}
.fp-image-viewport.dragging {
  cursor: grabbing;
}
.fp-image {
  display: block;
  flex: none;
  width: auto;
  height: auto;
  max-width: 100%;
  max-height: 100%;
  transform-origin: center center;
  will-change: transform;
}
.fp-image-help {
  position: absolute;
  left: 50%;
  bottom: 12px;
  transform: translateX(-50%);
  padding: 5px 9px;
  border: 1px solid rgb(120 147 168 / 24%);
  border-radius: 999px;
  background: rgb(8 17 27 / 70%);
  color: rgb(205 222 236 / 78%);
  font-size: 10.5px;
  line-height: 1;
  white-space: nowrap;
  pointer-events: none;
  backdrop-filter: blur(8px);
}
.fp-pdf-wrap {
  display: flex;
  flex-direction: column;
  height: 100%;
}
.fp-pdf {
  height: 100%;
}
/* 媒体播放：播放器按天然横纵比缩到容器内——不拉伸、不溢出，窄屏同理。 */
.fp-media-wrap {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 100%;
  border-radius: 8px;
  overflow: hidden;
}
/* 视频要黑底衬画面，且铺满可视区。 */
.fp-media-wrap.video {
  height: 100%;
  min-height: 220px;
  background: #000;
}
/* 音频没有画面，给它一整块黑幕只是白占地方（真机实拍：一条 54px 高的播放器躺在半屏黑底中央）。
   收成一条居中的控件带，底色跟着页面走。 */
.fp-media-wrap.audio {
  padding: 28px 0;
  background: var(--paper-2, var(--paper));
}
.fp-video {
  display: block;
  max-width: 100%;
  max-height: 100%;
  width: auto;
  height: auto;
}
.fp-audio {
  width: min(560px, 100%);
  padding: 0 16px;
}
/* 播放器是浏览器原生控件，外观不归我们画——但 color-scheme 能让它跟着应用主题走暗色，
   否则暗色页面上会杵着一枚亮白胶囊。 */
:root[data-theme='dark'] .fp-audio,
:root[data-theme='dark'] .fp-video {
  color-scheme: dark;
}
.fp-html-frame {
  width: 100%;
  height: 100%;
  border: none;
  background: #fff;
}
/* pdf 懒加载失败降级块。 */
.fp-pdf-error {
  height: auto;
  margin-block: auto;
  padding: 18px;
  font-size: 12.5px;
  color: var(--ink-faint);
  text-align: center;
}
/* 全屏：原生全屏时根元素默认黑底 → 补 paper 底 + 撑满；CSS 兜底态 fixed 铺满层。 */
.filepreview:fullscreen {
  background: var(--paper);
  width: 100vw;
  height: 100vh;
}
.filepreview.css-full {
  position: fixed;
  inset: 0;
  z-index: var(--z-top);
  background: var(--paper);
  height: 100vh;
}
</style>
