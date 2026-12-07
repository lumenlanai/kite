// Markdown 里指向「本机」的图片：不是 http(s) / data:image / blob: 的一律算（相对路径、以 / 或 ~ 开头、file://、Windows 盘符）。
// 这类 src 不能交给浏览器——它会拿去请求网页自己的域名，既是破图、又把本机路径写进网页服务器的访问日志。
// 能读的地方（文件预览）按所在文件的位置换算成电脑上的相对路径去读；读不了的地方换成占位小卡。

const REMOTE = /^(https?:|data:image\/|blob:)/i

export const isLocalImageSrc = (src: string): boolean => !REMOTE.test(src.trim())

/** 占位小卡里叫它什么：alt 不空用 alt，否则用文件名（只取最后一段，不露完整路径）。 */
export function localImageName(src: string, alt: string): string {
  const a = alt.trim()
  if (a) return a
  const last = src.trim().split(/[\\/]/).filter(Boolean).pop() ?? ''
  try {
    return decodeURIComponent(last)
  } catch {
    return last
  }
}

const slash = (p: string) => p.replace(/\\/g, '/')

/** 合并 `.` / `..`；跳出起点（`..` 多于已有层数）返回 null。 */
function segments(path: string): string[] | null {
  const out: string[] = []
  for (const s of slash(path).split('/')) {
    if (!s || s === '.') continue
    if (s === '..') {
      if (!out.length) return null
      out.pop()
    } else out.push(s)
  }
  return out
}

/**
 * 把图片 src 换算成「root 下的相对路径」；读不了（`~` 开头、跳出 root、落在 root 之外）返回 null。
 * 相对路径按所在文件 relPath 的目录拼接；绝对路径（含 file:// 与盘符）必须落在 root 之下。
 */
export function localImageRel(src: string, root: string, relPath: string): string | null {
  let s = src.trim()
  if (!s || s.startsWith('~')) return null
  if (/^file:\/\//i.test(s)) s = s.replace(/^file:\/\/(localhost)?/i, '').replace(/^\/([A-Za-z]:)/, '$1')
  try {
    s = decodeURI(s)
  } catch {
    // 保持原样
  }
  s = slash(s)
  if (s.startsWith('/') || /^[A-Za-z]:\//.test(s)) {
    const base = segments(root)
    const abs = segments(s)
    if (!base || !abs) return null
    const same = (a: string, b: string) => a === b || (/^[A-Za-z]:$/.test(a) && a.toLowerCase() === b.toLowerCase())
    if (abs.length <= base.length || !base.every((seg, i) => same(seg, abs[i]!))) return null
    return abs.slice(base.length).join('/')
  }
  const dir = slash(relPath).split('/').slice(0, -1).join('/')
  const rel = segments(`${dir}/${s}`)
  return rel?.length ? rel.join('/') : null
}
