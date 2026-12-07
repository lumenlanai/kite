// Codex 的工具授权面板（「Field 1/1 / Allow download from … ? / origin: …」，四个选项）在对话里是一张审批卡，
// 题面与选项都是终端原文（英文）。这里只负责认出它、把网址与来源原样取出来；说什么话由卡去查文案。
// 认不全就返回 null，卡保持终端原文，不猜。

export interface ToolFieldView {
  /** 要下载的网址，原样（不含题面末尾的问号）。 */
  url: string
  /** 来源，原样；面板没给就没有。 */
  origin?: string
}

const HEAD = /^Field \d+\/\d+$/
const DOWNLOAD = /^Allow download from (\S+)\?$/
const ORIGIN = /^origin:\s*(\S+)$/

export function parseToolField(prompt: string | undefined): ToolFieldView | null {
  if (!prompt) return null
  const lines = prompt.split('\n').map((l) => l.trim()).filter((l) => l && !HEAD.test(l))
  const m = DOWNLOAD.exec(lines[0] ?? '')
  if (!m) return null
  const origin = lines.slice(1).map((l) => ORIGIN.exec(l)?.[1]).find(Boolean)
  return origin ? { url: m[1]!, origin } : { url: m[1]! }
}

export type ToolFieldOptionKey = 'toolFieldAllowOnce' | 'toolFieldAllowSession' | 'toolFieldAllowAlways' | 'toolFieldDeny'

const OPTION_KEYS: Record<string, ToolFieldOptionKey> = {
  Allow: 'toolFieldAllowOnce',
  'Allow for this session': 'toolFieldAllowSession',
  'Always allow': 'toolFieldAllowAlways',
  Cancel: 'toolFieldDeny',
}

/** 面板四个选项的文案键；认不出的选项返回 undefined（保持原文）。 */
export function toolFieldOptionKey(label: string): ToolFieldOptionKey | undefined {
  return OPTION_KEYS[label.trim()]
}
