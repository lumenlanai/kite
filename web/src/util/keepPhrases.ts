// 窄屏上一句话换行时，几个短名词（视图名、页面名）不许被拆在两行：把它们切出来，由界面给这些片段加「不断行」。
// 只认界面上固定的叫法（中英文各一份，与 i18n/uiMode.ts、设备页一致）。
const KEEP = /对话模式|极客模式|编码工具|设备页|Chat mode|Terminal mode|Coding tools|Devices page/g

export interface PhraseSegment {
  text: string
  keep: boolean
}

export function keepPhrases(text: string): PhraseSegment[] {
  const out: PhraseSegment[] = []
  let at = 0
  for (const m of text.matchAll(KEEP)) {
    const i = m.index ?? 0
    if (i > at) out.push({ text: text.slice(at, i), keep: false })
    out.push({ text: m[0], keep: true })
    at = i + m[0].length
  }
  if (at < text.length) out.push({ text: text.slice(at), keep: false })
  return out
}
