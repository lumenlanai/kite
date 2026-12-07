// daemon 返回该文件相对于会话起点的统一 diff 文本，
// 这里只拆成一行一行好画红绿，不重算、不猜。二进制文件只认 git 自己那句「Binary files … differ」。

export type DiffLine =
  | { type: 'hunk'; text: string }
  | { type: 'ctx'; old: number; new: number; text: string }
  | { type: 'add'; new: number; text: string }
  | { type: 'del'; old: number; text: string }

export type ParsedDiff = { kind: 'binary' } | { kind: 'text'; lines: DiffLine[]; truncated: boolean }

const HUNK = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@(.*)$/

export function parseUnifiedDiff(raw: string, maxLines = 2000): ParsedDiff {
  const src = raw.split('\n')
  if (src.some((l) => /^Binary files .* differ$/.test(l) || l === 'GIT binary patch')) return { kind: 'binary' }
  const lines: DiffLine[] = []
  let o = 0
  let n = 0
  let inHunk = false
  let truncated = false
  for (const l of src) {
    const h = HUNK.exec(l)
    if (h) {
      o = Number(h[1])
      n = Number(h[2])
      inHunk = true
      if (lines.length >= maxLines) {
        truncated = true
        break
      }
      lines.push({ type: 'hunk', text: h[3]!.trim() })
      continue
    }
    // 文件头（diff --git / index / --- / +++）在第一个块之前，不画。
    if (!inHunk) continue
    if (lines.length >= maxLines) {
      truncated = true
      break
    }
    const c = l[0]
    const text = l.slice(1)
    if (c === '+') lines.push({ type: 'add', new: n++, text })
    else if (c === '-') lines.push({ type: 'del', old: o++, text })
    else if (c === ' ') lines.push({ type: 'ctx', old: o++, new: n++, text })
    // 「\ No newline at end of file」与末尾空行不是内容。
  }
  return { kind: 'text', lines, truncated }
}
