// 右侧文件栏拖进对话输入框：把拖来的那一项变成纯路径文本（各家智能体通用，不用 @ 写法）。
// 与终端那条路不同：终端由 daemon 决定引用格式，对话页只往输入框里放字，用户看得见、改得了。

/** 文件栏拖源写的内容（FileDrawer.onRowDragStart）。 */
export interface FileRef {
  machineId: string
  root: string
  relPath: string
  isDir: boolean
}

export const FILE_REF_MIME = 'application/x-kite-fileref'

export function parseFileRef(raw: string): FileRef | null {
  try {
    const v = JSON.parse(raw) as Partial<FileRef> | null
    if (!v || typeof v.machineId !== 'string' || typeof v.root !== 'string' || typeof v.relPath !== 'string') return null
    return { machineId: v.machineId, root: v.root, relPath: v.relPath, isDir: !!v.isDir }
  } catch {
    return null
  }
}

const trimTail = (s: string) => s.replace(/[\\/]+$/, '')

/**
 * 要插进输入框的路径：文件栏根目录就是本对话工作目录时给相对路径，否则给「根 + 相对路径」的绝对路径；
 * 目录末尾加「/」（Windows 路径的目录末尾用「\」）。
 */
export function fileRefPath(ref: FileRef, workdir: string): string {
  const rel = ref.relPath.replace(/^[\\/]+/, '')
  const same = trimTail(ref.root) === trimTail(workdir) && workdir !== ''
  if (same) return rel ? (ref.isDir ? withDirTail(rel, '/') : rel) : './'
  const base = trimTail(ref.root)
  const win = /\\/.test(ref.root) || /^[A-Za-z]:/.test(ref.root)
  const sep = win ? '\\' : '/'
  const abs = rel ? `${base}${sep}${win ? rel.replace(/\//g, '\\') : rel}` : base
  return ref.isDir ? withDirTail(abs, sep) : abs
}
const withDirTail = (p: string, sep: string) => (/[\\/]$/.test(p) ? p : p + sep)

/**
 * 把一段文字放进正文的 [start, end)（光标或选区），前后各保证一个空格：前面已经是空白或开头就不再补，后面同理。
 * 返回新正文与插入后光标应停的位置（尾随空格之后）。
 */
export function insertSpaced(text: string, start: number, end: number, piece: string): { text: string; caret: number } {
  const s = Math.max(0, Math.min(start, text.length))
  const e = Math.max(s, Math.min(end, text.length))
  const before = text.slice(0, s)
  const after = text.slice(e)
  const lead = before === '' || /\s$/.test(before) ? '' : ' '
  const tail = /^\s/.test(after) ? '' : ' '
  const mid = `${lead}${piece}${tail}`
  return { text: before + mid + after, caret: before.length + mid.length }
}
