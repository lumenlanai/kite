// 文件控制帧经 relay 鉴权路由；协商成功的 ≤1 MiB 会话附件直接经 relay，其他文件经 OSS。
// 上传：申请槽 → PUT OSS → commit；下载/预览：daemon PUT OSS → 浏览器 GET。

import { t, type MessageKey } from '../i18n'
import { kite } from './ws'
import { humanizeError } from './errors'
import { sha256HexOfFile } from '../util/sha256'
import { decodeText } from '../util/textDecode'
import type {
  FileTreeResponse,
  FileStatResponse,
  FilePutInitResponse,
  FilePutResult,
  FileGetResponse,
  FileOpResult,
  FileReadResponse,
  FileWriteResponse,
} from '../wire/events'

// 文件传输 10 分钟预算，加 30 秒控制回执余量；relay 来源记录保留 12 分钟。
const SMALL_ATTACHMENT_BYTES = 1024 * 1024

const XFER_TIMEOUT_MS = 10 * 60_000 + 30_000

function reqId(): string {
  return crypto.randomUUID?.() ?? `f_${Date.now()}_${Math.round(Math.random() * 1e6)}`
}

/** base64 → 原始字节 Uint8Array（富预览用：image/pdf 二进制内容，不经 TextDecoder 转换）。 */
export function decodeFileBytes(b64: string): Uint8Array {
  const bin = atob(b64)
  const bytes = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i)
  return bytes
}

/** base64(字节) → 文本（在线预览解内容；编码按 BOM / UTF-8 / GB18030 兜底，见 util/textDecode）。 */
export function decodeFileContent(b64: string): string {
  return decodeText(decodeFileBytes(b64))
}

/**
 * 列目录树（含文件）。
 * known：上次拿到的目录版本，没变就只回 unchanged；watch + watchId：顺带订阅这个目录的增量（电脑声明支持时才带）。
 */
export function fileTree(machineId: string, root: string, relPath = '', opts?: { known?: string; watch?: boolean; watchId?: string }): Promise<FileTreeResponse> {
  return kite.sendFileRequest<FileTreeResponse>('file.tree.request', {
    reqId: reqId(), machineId, root, relPath,
    ...(opts?.known ? { known: opts.known } : {}),
    ...(opts?.watch ? { watch: true } : {}),
    ...(opts?.watchId ? { watchId: opts.watchId } : {}),
  })
}

/** 不再看这个目录：退订它的增量（订阅本身也会到期，这里是尽早放掉）。 */
export function fileTreeUnwatch(machineId: string, root: string, relPath: string, watchId: string): void {
  kite.sendFileTreeUnwatch({ machineId, root, relPath, watchId })
}

/** 批量判断这些路径在不在（对话正文里的路径）：只回存在与否、类型和相对 root 的写法，不回内容。一批最多 MAX_FILE_STAT_PATHS 条。带 sessionId 时也认这场对话的智能体自己的文件夹。 */
export function fileStat(machineId: string, root: string, paths: string[], sessionId?: string): Promise<FileStatResponse> {
  return kite.sendFileRequest<FileStatResponse>('file.stat.request', { reqId: reqId(), machineId, root, paths, ...(sessionId ? { sessionId } : {}) })
}

/**
 * 预览打不开时落到哪种文件卡。
 * unsupported 只给下载的类型；failed 网页里没能打开（损坏、加密、组件没加载上）；tooLarge 超上限；
 * missing 文件已不在那台电脑上；noStorage 站点没配文件存储，重试没用；offline 电脑不在线；retry 暂时没取到（超时、中转过期、其它一切）。
 */
export type PreviewFailure = 'unsupported' | 'failed' | 'tooLarge' | 'missing' | 'offline' | 'noStorage' | 'retry' | 'uninstalled' | 'unsafe' | 'encrypted' | 'timeout' | 'hostOutdated'

// 在线预览失败时回的码 → 文件卡。表外的任何字符串（包括服务端原文）一律按「暂时没取到」，绝不原样上屏。
const PREVIEW_FAILURES: Record<string, PreviewFailure> = {
  file_transfer_too_large: 'tooLarge',
  file_not_found: 'missing',
  machine_unavailable: 'offline',
  file_storage_not_configured: 'noStorage',
  file_read_failed: 'retry',
}

/** 预览读取结果：响应本身 + 失败时落哪种文件卡（failure 只在网页侧，不上线路）。 */
export type FileReadResult = FileReadResponse & { failure?: PreviewFailure }

function previewFailureOf(code: string | undefined): PreviewFailure {
  return PREVIEW_FAILURES[code ?? ''] ?? 'retry'
}

function previewFailureKey(failure: PreviewFailure): MessageKey {
  switch (failure) {
    case 'uninstalled': return 'preview.state.unsupported'
    case 'unsafe': return 'preview.err.unsafeArchive'
    case 'encrypted': return 'preview.err.encrypted'
    case 'timeout': return 'preview.err.timeout'
    case 'hostOutdated': return 'preview.err.hostOutdated'
    case 'offline': return 'preview.state.offlineNoName'
    default: return `preview.state.${failure}`
  }
}

/**
 * 在线预览：读 workspace 内某文件内容（统一 OSS）。
 * maxBytes：这种类型能接受的最大字节数，新版电脑端超限直接不上传；
 * rawMaxBytes：文件处理应用取原始字节的上限（不含内置富类型短路）。
 */
export async function readFileContent(
  machineId: string, root: string, relPath: string,
  opts: { maxBytes?: number; rawMaxBytes?: number; sessionId?: string } = {},
): Promise<FileReadResult> {
  // 媒体（视频/音频）这一趟包含「远程机器把整份字节推上对象存储」，按上行带宽算是分钟级的事，
  // 默认 30s 会在机器还在传的时候就报超时（见 ws.ts sendFileRequest 注释）。
  const timeout = XFER_TIMEOUT_MS
  const extra = {
    ...(opts.sessionId ? { sessionId: opts.sessionId } : {}),
    ...(opts.maxBytes ? { maxBytes: opts.maxBytes } : {}),
    ...(opts.rawMaxBytes ? { rawMaxBytes: opts.rawMaxBytes } : {}),
  }
  let resp = await kite.sendFileRequest<FileReadResponse>(
    'file.read.request',
    { reqId: reqId(), machineId, root, relPath, ...extra },
    timeout,
  )
  // 那台机器记着的上次那份已经被清理，或剩下的时间不够看完：强制重传一次。每次都重新过权限检查。
  if (resp.status !== 'ok' && resp.retryUpload) {
    resp = await kite.sendFileRequest<FileReadResponse>(
      'file.read.request', { reqId: reqId(), machineId, root, relPath, ...extra, forceUpload: true }, timeout,
    )
  }
  if (resp.status === 'ok') return resp
  const failure = previewFailureOf(resp.error)
  return { ...resp, failure, error: t(previewFailureKey(failure)) }
}

/** 在线编辑保存：把新内容原子写回 workspace 内某文件（≤50MB，经 OSS）。 */
export async function writeFileContent(
  machineId: string, root: string, relPath: string, content: string,
): Promise<FileWriteResponse> {
  const file = new File([content], relPath.split('/').pop() || 'file.txt', { type: 'text/plain' })
  const { init, digest } = await stageWorkspaceFile(machineId, root, relPath, file)
  return kite.sendFileRequest<FileWriteResponse>('file.write.request', {
    reqId: reqId(), machineId, root, relPath, mode: init.mode, ref: init.ref, digest,
  }, XFER_TIMEOUT_MS)
}

/**
 * 拖 workspace 已存在文件/目录进终端 = 注入文件引用。
 * 不走 sendFileRequest（无 reqId 响应）——直接发 term.attach-path 帧；引用格式由 daemon ttySpec 决定，web 不自拼。
 * 失败（注入不成）由 daemon emit session.error，终端里诚实可见。
 */
export function attachFileRef(sessionId: string, root: string, relPath: string): void {
  kite.sendTermAttachPath(sessionId, root, relPath)
}

/** 整理：mkdir / delete / rename / move。 */
export function fileOp(
  machineId: string,
  root: string,
  op: 'mkdir' | 'delete' | 'rename' | 'move',
  relPath: string,
  destPath?: string,
): Promise<FileOpResult> {
  return kite.sendFileRequest<FileOpResult>('file.op.request', {
    reqId: reqId(),
    machineId,
    root,
    op,
    relPath,
    destPath,
  })
}

/**
 * 上传（投喂）：init → 传字节到 OSS → commit → 落盘结果。
 * 返回 status：ok=已落盘；exists=同名已存在（调用方据此二次确认后以 overwrite=true 重传）。
 */
async function stageWorkspaceFile(machineId: string, root: string, relPath: string, file: File, attachmentSessionId?: string) {
  const digest = await sha256HexOfFile(file)
  const init = await kite.sendFileRequest<FilePutInitResponse>('file.put.init', {
    reqId: reqId(), machineId, root, relPath, name: file.name, size: file.size, digest, cacheTagging: true,
    attachmentSessionId: attachmentSessionId && file.size <= SMALL_ATTACHMENT_BYTES ? attachmentSessionId : undefined,
  })
  if (init.error) throw new Error(humanizeError(init.error, t('err.file.transferUnavailable')))
  if (init.mode === 'relay' && attachmentSessionId && file.size <= SMALL_ATTACHMENT_BYTES && init.ref && digest) {
    const bytes = new Uint8Array(await file.arrayBuffer())
    let binary = ''
    for (let start = 0; start < bytes.length; start += 8192) binary += String.fromCharCode(...bytes.subarray(start, start + 8192))
    return { init, digest, contentB64: btoa(binary) }
  }
  if (init.mode !== 'presigned'  || !init.putUrl || !init.ref) throw new Error(t('err.file.transferUnavailable'))
  const put = await fetch(init.putUrl, {
    method: 'PUT', headers: { 'Content-Type': 'application/octet-stream', ...(new URL(init.putUrl).hash === '#kite-cache=1' ? { 'x-oss-tagging': 'kite-cache=1' } : {}) }, body: file,
    signal: AbortSignal.timeout(XFER_TIMEOUT_MS),
  })
  if (!put.ok) throw new Error(t('err.file.uploadOSS', { status: put.status }))
  return { init, digest }
}

export async function uploadFileToWorkspace(
  machineId: string,
  root: string,
  relPath: string,
  file: File,
  overwrite = false,
  attachmentSessionId?: string,
): Promise<FilePutResult> {
  const { init, digest, contentB64 } = await stageWorkspaceFile(machineId, root, relPath, file, attachmentSessionId)

  return kite.sendFileRequest<FilePutResult>('file.put.commit', {
    reqId: reqId(),
    machineId,
    root,
    relPath,
    name: file.name,
    mode: init.mode,
    ref: init.ref,
    overwrite,
    attachmentSessionId,
    contentB64,
    digest,
  }, XFER_TIMEOUT_MS)
}

/** 所有预览类型共用的 OSS 字节读取入口。 */
async function fetchXferBlob(
  mode: string | undefined,
  getUrl: string | undefined,
  _ref: string | undefined,
): Promise<Blob> {
  if (mode === 'presigned' && getUrl) {
    const got = await fetch(getUrl, { signal: AbortSignal.timeout(XFER_TIMEOUT_MS) })
    if (!got.ok) throw new Error(t('err.file.downloadOSS', { status: got.status }))
    return got.blob()
  }
  throw new Error(t('err.file.transferUnavailable'))
}

/** 取回文本、图片、PDF 和 HTML 预览字节。 */
export function fetchPreviewBlob(resp: Pick<FileReadResponse, 'mode' | 'getUrl' | 'ref'>): Promise<Blob> {
  return fetchXferBlob(resp.mode, resp.getUrl, resp.ref)
}

/**
 * 媒体（视频/音频）播放地址。
 *
 * 与 image/pdf/html 的取字节路子有意不同：那三类要拿到完整字节才能渲染，媒体要的却是**边下边播**——
 * 把对象存储的预签名地址原样交给 <video>，浏览器自己发 Range 请求，点开就播、进度条拖到哪儿从哪儿续，
 * 一部 400MB 的片子不必先整份落进标签页内存。所以这条路返回的是地址，不是 Blob。
 *
 * OSS 不可用时如实失败，不启用 relay 回退。
 */
export async function mediaPreviewUrl(
  resp: Pick<FileReadResponse, 'mode' | 'getUrl' | 'ref' | 'mimeType'>,
): Promise<{ url: string; revoke: boolean }> {
  if (resp.mode === 'presigned' && resp.getUrl) return { url: resp.getUrl, revoke: false }
  throw new Error(t('err.file.transferUnavailable'))
}

/**
 * 下载（取走）：file.get → daemon 上传字节 → relay 回预签名 GET → 取字节并触发浏览器下载。
 */
/** 下载的两个阶段：先由那台机器把字节送上对象存储，再由本机浏览器取下来。 */
export type DownloadPhase = 'fetching' | 'downloading'

export async function downloadFileFromWorkspace(
  machineId: string,
  root: string,
  relPath: string,
  opts: { onPhase?: (phase: DownloadPhase) => void } = {},
): Promise<void> {
  opts.onPhase?.('fetching')
  let resp = await kite.sendFileRequest<FileGetResponse>(
    'file.get.request',
    { reqId: reqId(), machineId, root, relPath },
    XFER_TIMEOUT_MS, // 远程机器要先把整份字节推上对象存储，按上行带宽算是分钟级的事
  )
  // Relay may have expired an object retained in daemon's dispensable cache.
  // Retry once with a fresh upload; every attempt still passes current scope checks.
  if (resp.status !== 'ok' && resp.retryUpload) {
    resp = await kite.sendFileRequest<FileGetResponse>(
      'file.get.request', { reqId: reqId(), machineId, root, relPath, forceUpload: true }, XFER_TIMEOUT_MS,
    )
  }
  if (resp.status !== 'ok') {
    const errors = {
      file_transfer_expired: 'err.file.transferExpired',
      file_transfer_unavailable: 'err.file.transferUnavailable',
      file_storage_not_configured: 'err.file.storageNotConfigured',
      file_download_unavailable: 'err.file.downloadUnavailable',
      file_changed_during_transfer: 'err.file.changedDuringTransfer',
    } as const
    const key = errors[resp.error as keyof typeof errors]
    throw new Error(key ? t(key) : (resp.error || t('err.file.download')))
  }
  opts.onPhase?.('downloading')

  // 有对象存储时把地址直接交给浏览器：由它原生下载（带进度、可暂停续传、几个 G 也不占标签页内存），
  // 而不是先 fetch 成 Blob——那等于把整个文件搬进这一个标签页，几百 MB 的包在移动端会直接把页面拖垮。
  // 另存的文件名由对象自带的 Content-Disposition 决定（daemon 上传时按原文件名写入）。
  if (resp.mode === 'presigned' && resp.getUrl) {
    const a = document.createElement('a')
    a.href = resp.getUrl
    a.rel = 'noopener'
    document.body.appendChild(a)
    a.click()
    a.remove()
    return
  }

  throw new Error(t('err.file.transferUnavailable'))
}
