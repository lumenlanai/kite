// 文件格式表：对话里的文件卡、气泡附件、输入框附件共用这一份。
// 与 Go internal/wire/file_format.go 是同一张表，TestFileFormatTableMatchesWeb 逐行比对，改一处要改两处。
import { filePreviewKindOf } from './filePreviewKind'
import { useAppsStore } from '../stores/apps'

export type FileFormat =
  | 'word' | 'sheet' | 'slides' | 'pdf' | 'markdown' | 'text' | 'archive'
  | 'code' | 'image' | 'video' | 'audio' | 'web' | 'file'

// FILE_FORMAT_TABLE 的每一行：格式 → 扩展名（小写，不带点）。顺序与 Go 表一致。
export const FILE_FORMAT_TABLE: { format: FileFormat; exts: string[] }[] = [
  { format: 'word', exts: ['doc', 'docx', 'odt', 'rtf', 'pages'] },
  { format: 'sheet', exts: ['xls', 'xlsx', 'xlsm', 'ods', 'csv', 'tsv', 'numbers'] },
  { format: 'slides', exts: ['ppt', 'pptx', 'odp', 'key'] },
  { format: 'pdf', exts: ['pdf'] },
  { format: 'markdown', exts: ['md', 'markdown'] },
  { format: 'text', exts: ['txt', 'log', 'rst'] },
  { format: 'archive', exts: ['zip', 'tar', 'gz', 'tgz', 'bz2', 'xz', '7z', 'rar'] },
  { format: 'code', exts: ['sh', 'bash', 'zsh', 'ts', 'tsx', 'js', 'jsx', 'mjs', 'cjs', 'vue', 'go', 'py', 'rb', 'rs', 'java', 'kt', 'swift', 'c', 'h', 'cc', 'cpp', 'hpp', 'cs', 'php', 'json', 'yaml', 'yml', 'toml', 'ini', 'xml', 'css', 'scss', 'sql'] },
  { format: 'image', exts: ['png', 'jpg', 'jpeg', 'gif', 'webp', 'svg', 'bmp', 'heic', 'tiff', 'ico'] },
  { format: 'video', exts: ['mp4', 'm4v', 'mov', 'webm', 'ogv', 'mkv', 'avi', 'wmv', 'flv', 'mpg', 'mpeg', '3gp'] },
  { format: 'audio', exts: ['mp3', 'm4a', 'aac', 'wav', 'flac', 'ogg', 'oga', 'opus'] },
  { format: 'web', exts: ['html', 'htm'] },
]

export const FILE_FORMATS: FileFormat[] = [...FILE_FORMAT_TABLE.map((r) => r.format), 'file']

const BY_EXT = new Map<string, FileFormat>()
for (const row of FILE_FORMAT_TABLE) for (const ext of row.exts) BY_EXT.set(ext, row.format)

/** 文件名的扩展名（小写，不带点）；没有扩展名回空串。 */
export function extOf(name: string): string {
  const base = (name ?? '').split(/[/\\]/).pop() ?? ''
  const i = base.lastIndexOf('.')
  return i > 0 && i < base.length - 1 ? base.slice(i + 1).toLowerCase() : ''
}

/** 按文件名给出格式；认不出、没有扩展名都是 file。 */
export function fileFormatOf(name: string): FileFormat {
  return BY_EXT.get(extOf(name)) ?? 'file'
}

function asFormat(format?: string): FileFormat {
  return FILE_FORMATS.includes(format as FileFormat) ? (format as FileFormat) : 'file'
}

/** 格式的图标（public/icons/file/ 下的独立 SVG）。 */
export function iconOfFormat(format?: string): string {
  return `/icons/file/${asFormat(format)}.svg`
}

const COLOR: Partial<Record<FileFormat, string>> = {
  word: 'var(--azure-ink)',
  sheet: 'var(--teal-ink)',
  slides: 'var(--gold-ink)',
  pdf: 'var(--verm-ink)',
  web: 'var(--azure-ink)',
}

/** 格式图标的着色（CSS 颜色值）。 */
export function colorOfFormat(format?: string): string {
  return COLOR[asFormat(format)] ?? 'var(--ink-2)'
}

/** CSV / TSV：在预览器里以表格显示。 */
export function isDelimitedFile(name: string): boolean {
  const ext = extOf(name)
  return ext === 'csv' || ext === 'tsv'
}

/**
 * 点开能不能在网页里预览：核心富预览分类认得，或是文本 / Markdown / 代码、CSV / TSV，
 * 或已安装的文件处理应用声明能打开这个扩展名。
 */
export function previewable(name: string, format?: string): boolean {
  const f = format ? asFormat(format) : fileFormatOf(name)
  if (filePreviewKindOf(name) !== '' || f === 'text' || f === 'markdown' || f === 'code' || isDelimitedFile(name)) return true
  // Any named extension keeps a preview entry so FilePreview can query the
  // catalog on demand and offer the matching handler install guide.
  if (extOf(name) !== '') return true
  try {
    return !!useAppsStore().handlerForExt(extOf(name))
  } catch {
    return false
  }
}

/** 能当纯文字直接读的文件（输入框附件卡的文字预览用）：文本 / Markdown / 代码 / 网页源码，以及 csv / tsv。 */
export function isPlainTextFile(name: string): boolean {
  const f = fileFormatOf(name)
  if (f === 'text' || f === 'markdown' || f === 'code' || f === 'web') return true
  return f === 'sheet' && isDelimitedFile(name)
}
