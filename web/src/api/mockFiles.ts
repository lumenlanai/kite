// dev-only mock 文件响应（M3：修「mock 模式不支持文件中转」硬 reject → 文件树报错、富预览进不去）。
// 提供图片、PDF、HTML、文本和压缩包样本，供浏览器测试 FilePreview 与文件树，
// 恢复离线演示 / E2E 保真——与同仓其它 mock 分支一致。仅覆盖**预览/读/树**路径；写/上传/下载仍不支持
// （预览无需）。真模式走 daemon 文件字节旁路，本模块零参与。
import type { FileTreeResponse, FileReadResponse, FileStatResponse, FileEntry } from '../wire/events'
import zhaoyeHeroUrl from '../assets/zhaoye-mobile-hero.png'

// ── 富预览样本字节（base64）──
// 1x1 透明 PNG。
const PNG_B64 =
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=='
// 静态 HTML（含内联 <script> + 远程 <img>）：验沙箱不执行脚本 + CSP 拦远程资源（安全红线）。
const HTML_B64 =
  'PCFkb2N0eXBlIGh0bWw+PGh0bWw+PGhlYWQ+PHN0eWxlPmgxe2NvbG9yOiNjMDM5MmJ9PC9zdHlsZT48L2hlYWQ+PGJvZHk+PGgxIGlkPSJtYXJrZXIiPk1vY2sgSFRNTCDpooTop4g8L2gxPjxwPumdmeaAgSBIVE1MK0NTUyDkv53nnJ/muLLmn5PjgII8L3A+PHNjcmlwdD53aW5kb3cuX19raXRlTW9ja1NjcmlwdD0xO2RvY3VtZW50LmJvZHkuc3R5bGUuYmFja2dyb3VuZD0icmVkIjwvc2NyaXB0PjxpbWcgc3JjPSJodHRwczovL2V2aWwuZXhhbXBsZS9iZWFjb24ucG5nIj48L2JvZHk+PC9odG1sPg=='
// markdown / 文本样本。
const MD_B64 =
  'IyBNb2NrIOW9kuahoyAvIOaWh+S7tumihOiniAoK6L+Z5piv5LiA5q61ICoqbWFya2Rvd24qKiDmlofmnKzmoLfmnKzvvJoKCi0g5YiX6KGo6aG5IEEKLSDliJfooajpobkgQgoKYGBganMKY29uc29sZS5sb2coImhpIikKYGBgCg=='
// 最小合法单页 PDF（xref 偏移正确，pdf.js 可解析）。
const PDF_B64 =
  'JVBERi0xLjQKMSAwIG9iago8PCAvVHlwZSAvQ2F0YWxvZyAvUGFnZXMgMiAwIFIgPj4KZW5kb2JqCjIgMCBvYmoKPDwgL1R5cGUgL1BhZ2VzIC9LaWRzIFszIDAgUl0gL0NvdW50IDEgPj4KZW5kb2JqCjMgMCBvYmoKPDwgL1R5cGUgL1BhZ2UgL1BhcmVudCAyIDAgUiAvTWVkaWFCb3ggWzAgMCAzMDAgMTQ0XSAvUmVzb3VyY2VzIDw8IC9Gb250IDw8IC9GMSA1IDAgUiA+PiA+PiAvQ29udGVudHMgNCAwIFIgPj4KZW5kb2JqCjQgMCBvYmoKPDwgL0xlbmd0aCA1OCA+PgpzdHJlYW0KQlQgL0YxIDI0IFRmIDQwIDgwIFRkIChNb2NrIFBERiBwcmV2aWV3KSBUaiBFVAplbmRzdHJlYW0KZW5kb2JqCjUgMCBvYmoKPDwgL1R5cGUgL0ZvbnQgL1N1YnR5cGUgL1R5cGUxIC9CYXNlRm9udCAvSGVsdmV0aWNhID4+CmVuZG9iagp4cmVmCjAgNgowMDAwMDAwMDAwIDY1NTM1IGYgCjAwMDAwMDAwMDkgMDAwMDAgbiAKMDAwMDAwMDA1OCAwMDAwMCBuIAowMDAwMDAwMTE1IDAwMDAwIG4gCjAwMDAwMDAyNDEgMDAwMDAgbiAKMDAwMDAwMDMzNyAwMDAwMCBuIAp0cmFpbGVyCjw8IC9TaXplIDYgL1Jvb3QgMSAwIFIgPj4Kc3RhcnR4cmVmCjQwNwolJUVPRgo='

// 音频样本：运行时现造一段 0.6 秒的静音 WAV（8kHz / 8bit / 单声道）。
// 造而不是内嵌 base64——一坨几 KB 的字符串塞进源码只为演示一个播放器，不值当；这几行反而说清了它是什么。
function silentWavDataUrl(): string {
  const rate = 8000
  const frames = Math.round(rate * 0.6)
  const buf = new ArrayBuffer(44 + frames)
  const view = new DataView(buf)
  const tag = (offset: number, text: string) => {
    for (let i = 0; i < text.length; i++) view.setUint8(offset + i, text.charCodeAt(i))
  }
  tag(0, 'RIFF')
  view.setUint32(4, 36 + frames, true)
  tag(8, 'WAVE')
  tag(12, 'fmt ')
  view.setUint32(16, 16, true) // fmt 块长度
  view.setUint16(20, 1, true) // PCM
  view.setUint16(22, 1, true) // 单声道
  view.setUint32(24, rate, true)
  view.setUint32(28, rate, true) // 字节率 = 采样率 ×1 声道 ×1 字节
  view.setUint16(32, 1, true) // 块对齐
  view.setUint16(34, 8, true) // 位深
  tag(36, 'data')
  view.setUint32(40, frames, true)
  new Uint8Array(buf, 44).fill(128) // 8bit PCM 的静音中点
  let bin = ''
  const bytes = new Uint8Array(buf)
  for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i])
  return `data:audio/wav;base64,${btoa(bin)}`
}

// 视频样本：dev server 的 public 下随手投一个 mp4 即可（仓库不留存几百 KB 的演示视频）。
// 没投时 <video> 会触发 error，界面走「无法在浏览器里播放，可下载后观看」的诚实提示——
// 那本身也是这条路该有的样子，不会白屏。
const MOCK_VIDEO_URL = '/mock-sample.mp4'

const MTIME = 1_720_000_000 // 固定演示时间戳（避免 Date.now() 抖动）

// 演示文件树：覆盖 image/pdf/html/text/zip 各分支 + 一个子目录。
const ROOT_ENTRIES: FileEntry[] = [
  { name: 'src', size: 0, mtime: MTIME, isDir: true },
  { name: 'preview.html', size: 340, mtime: MTIME, isDir: false },
  { name: 'sample.png', size: 1_500_000, mtime: MTIME, isDir: false },
  { name: 'doc.pdf', size: 590, mtime: MTIME, isDir: false },
  { name: 'readme.md', size: 160, mtime: MTIME, isDir: false },
  { name: 'archive.zip', size: 2048, mtime: MTIME, isDir: false },
  { name: 'clip.mp4', size: 420 << 20, mtime: MTIME, isDir: false },
  { name: 'voice.mp3', size: 4844, mtime: MTIME, isDir: false },
]
const SRC_ENTRIES: FileEntry[] = [
  { name: 'main.ts', size: 120, mtime: MTIME, isDir: false },
]

// mockFileTree 回演示文件树（根目录 + src 子目录）。
export function mockFileTree(payload: { reqId: string; machineId: string; root: string; relPath?: string; known?: string }): FileTreeResponse {
  const rel = (payload.relPath ?? '').replace(/^\/+|\/+$/g, '')
  const entries = rel === 'src' ? SRC_ENTRIES : ROOT_ENTRIES
  const version = mockTreeVersion(entries)
  const head = { reqId: payload.reqId, machineId: payload.machineId, root: payload.root, relPath: rel, version }
  // 带着上次的版本来、目录没变：只回「没变」，不再重传整列。
  if (payload.known && payload.known === version) return { ...head, entries: [], unchanged: true }
  return { ...head, entries }
}

// 演示用的目录版本：按名字、大小、修改时间、是否目录算一个摘要（真实的由那台电脑算）。
function mockTreeVersion(entries: FileEntry[]): string {
  let h = 0xcbf29ce4
  for (const ch of [...entries].sort((a, b) => a.name.localeCompare(b.name)).map((e) => `${e.name}|${e.size}|${e.mtime}|${e.isDir}`).join('\n')) {
    h = Math.imul(h ^ ch.charCodeAt(0), 0x01000193) >>> 0
  }
  return h.toString(16).padStart(8, '0').repeat(2)
}

// mockFileStat：演示根目录里有的文件算「在」，其余算「不在」（与真实一样不报错、带上原因：根目录外 outside，其余 missing）。
export function mockFileStat(payload: { reqId: string; machineId: string; root: string; paths: string[] }): FileStatResponse {
  const known = new Map<string, 'file' | 'dir'>([
    ...ROOT_ENTRIES.map((e) => [e.name, e.isDir ? 'dir' : 'file'] as [string, 'file' | 'dir']),
    ...SRC_ENTRIES.map((e) => [`src/${e.name}`, 'file'] as [string, 'file' | 'dir']),
  ])
  const entries = payload.paths.map((path) => {
    // 演示会话的目录写成 ~/work/myrepo：路径判断拿到的绝对路径（/home/me/…）按同一个家目录展开后比较。
    const base = payload.root.replace(/^~/, '/home/me').replace(/\/$/, '') + '/'
    if (path.startsWith('/') && !path.startsWith(base)) return { path, exists: false, reason: 'outside' as const }
    const rel = path.replace(/^\.\//, '').replace(base, '')
    const kind = known.get(rel)
    return kind ? { path, exists: true, kind, relPath: rel } : { path, exists: false, reason: 'missing' as const }
  })
  return { reqId: payload.reqId, machineId: payload.machineId, status: 'ok', entries }
}

// mockFileRead 据文件扩展名回富预览响应（≤1MB 内联 contentB64，不走旁路）。
export function mockFileRead(payload: { reqId: string; machineId: string; root: string; relPath: string }): FileReadResponse {
  const name = payload.relPath.split('/').pop() || payload.relPath
  const ext = (name.split('.').pop() || '').toLowerCase()
  const base = { reqId: payload.reqId, machineId: payload.machineId, status: 'ok' as const, name }
  switch (ext) {
    case 'html':
    case 'htm':
      return { ...base, kind: 'html', contentB64: HTML_B64, mimeType: 'text/html', size: 340 }
    case 'png':
    case 'jpg':
    case 'jpeg':
    case 'gif':
    case 'webp':
    case 'svg':
      // 主样图复用本轮手机应用视觉资产，方便真实浏览器验收缩放/拖拽/全屏；仅 dev mock 动态分包可达。
      if (name === 'sample.png') {
        return {
          ...base,
          kind: 'image',
          mode: 'presigned',
          getUrl: zhaoyeHeroUrl,
          mimeType: 'image/png',
          size: 1_500_000,
        }
      }
      return { ...base, kind: 'image', contentB64: PNG_B64, mimeType: ext === 'svg' ? 'image/svg+xml' : 'image/png', size: 68 }
    case 'pdf':
      return { ...base, kind: 'pdf', contentB64: PDF_B64, mimeType: 'application/pdf', size: 590 }
    case 'mp4':
    case 'm4v':
    case 'mov':
    case 'webm':
      // 媒体恒走旁路、只回地址（真链路上是对象存储的预签名直链，浏览器自己发 Range 边下边播）。
      return { ...base, kind: 'video', mode: 'presigned', ref: 'mock-video', getUrl: MOCK_VIDEO_URL, mimeType: 'video/mp4', size: 420 << 20 }
    case 'mp3':
    case 'm4a':
    case 'wav':
    case 'flac':
    case 'ogg':
      return { ...base, kind: 'audio', mode: 'presigned', ref: 'mock-audio', getUrl: silentWavDataUrl(), mimeType: 'audio/wav', size: 4844 }
    case 'zip':
    case 'bin':
    case 'exe':
      // 二进制非富预览 → 诚实「不可在线预览，请下载」。
      return { ...base, binary: true, mimeType: 'application/zip', size: 2048 }
    default:
      // 文本 / 代码 → 文本预览（无 kind），lang 供高亮。
      return { ...base, contentB64: MD_B64, lang: ext || 'markdown', size: 160 }
  }
}
