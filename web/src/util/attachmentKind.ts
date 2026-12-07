// 附件卡片按类型取预览：全在浏览器本地做，不先上传再预览。
// 对话页的气泡与新建页的输入框共用这一份。
export type AttachmentPreview = 'image' | 'video' | 'text' | 'icon'

import { extOf, fileFormatOf, iconOfFormat, isPlainTextFile } from './fileFormat'

const IMAGE_EXT = new Set(['png', 'jpg', 'jpeg', 'gif', 'webp'])

export function previewKind(name: string, mime = ''): AttachmentPreview {
  const ext = extOf(name)
  if (IMAGE_EXT.has(ext)) return 'image'
  if (fileFormatOf(name) === 'video' || mime.startsWith('video/')) return 'video'
  if (isPlainTextFile(name) || mime.startsWith('text/')) return 'text'
  return 'icon'
}

/** 附件的格式图标：与对话里的文件卡同一张格式表（util/fileFormat.ts）。 */
export function iconFor(name: string): string {
  return iconOfFormat(fileFormatOf(name))
}

export function formatSize(n?: number): string {
  if (n === undefined) return ''
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(0)} KB`
  return `${(n / 1024 / 1024).toFixed(1)} MB`
}
