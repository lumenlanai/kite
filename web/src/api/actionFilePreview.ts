// 会话文件给文件预览器用的读取：取某一版的原件，拼成与其他来源同形的读取结果。
import { downloadDoc } from './actionDossier'
import type { FileReadResponse } from '../wire/events'
import { extOf } from '../util/fileFormat'
import { filePreviewKindOf } from '../util/filePreviewKind'
import { t } from '../i18n'

export interface ActionFilePreview {
  taskId: string
  path: string
  version: number
  size: number
}

const IMAGE_MIME: Record<string, string> = { svg: 'image/svg+xml', jpg: 'image/jpeg', ico: 'image/x-icon' }

function base64Of(bytes: Uint8Array): string {
  let bin = ''
  for (let i = 0; i < bytes.length; i += 0x8000) bin += String.fromCharCode(...bytes.subarray(i, i + 0x8000))
  return btoa(bin)
}

export async function readActionFileContent(f: ActionFilePreview, name: string): Promise<FileReadResponse> {
  const base: FileReadResponse = { reqId: '', status: 'ok', name, size: f.size }
  let blob: Blob
  try {
    blob = await downloadDoc(f.taskId, f.path, f.version)
  } catch {
    return { ...base, status: 'error', error: t('preview.state.retry') }
  }
  const kind = filePreviewKindOf(name)
  // 播放器自己按需取，不整份解码；这个地址由预览器在关闭时释放。
  if (kind === 'video' || kind === 'audio') return { ...base, kind, mode: 'presigned', getUrl: URL.createObjectURL(blob) }
  const bytes = new Uint8Array(await blob.arrayBuffer())
  const ext = extOf(name)
  if (kind) return { ...base, kind, contentB64: base64Of(bytes), ...(kind === 'image' ? { mimeType: IMAGE_MIME[ext] ?? `image/${ext}` } : {}) }
  if (bytes.subarray(0, 8192).includes(0)) return { ...base, binary: true, contentB64: base64Of(bytes), lang: ext === 'md' ? 'markdown' : ext }
  return { ...base, contentB64: base64Of(bytes), lang: ext === 'md' ? 'markdown' : ext }
}

/** 把这一版的原件存到本机；取不到返回 false，由调用方提示。 */
export async function saveActionFile(f: ActionFilePreview): Promise<boolean> {
  let blob: Blob
  try {
    blob = await downloadDoc(f.taskId, f.path, f.version)
  } catch {
    return false
  }
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = f.path.split('/').pop() || 'file'
  a.click()
  window.setTimeout(() => URL.revokeObjectURL(url), 30_000)
  return true
}
