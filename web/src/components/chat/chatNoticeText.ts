// 云鸢提醒的显示加工：只做去重复的标签与取一句摘要，不参与「这是不是提醒」的判断（那由送达来源决定）。

// 正文开头已经带着的「【……】」标签：行首「云鸢提醒」已经说了这是谁发的，正文里不再重复一遍。
const LEADING_TAG = /^【[^】\n]*】\s*/

/** 去掉正文开头的标签后的全文。 */
export function noticeBody(text: string): string {
  return text.replace(LEADING_TAG, '').trim()
}

/** 一句摘要：第一行有实质内容就取它；第一行只是「……：」这样的引子，就取它后面的第一条（去掉列表符号）。 */
export function noticeSummary(text: string): string {
  const lines = noticeBody(text)
    .split('\n')
    .map((l) => l.trim())
    .filter(Boolean)
  if (!lines.length) return ''
  const first = lines[0]!
  const intro = /[：:]$/.test(first)
  const pick = intro && lines.length > 1 ? lines[1]! : first
  return pick.replace(/^[-•·*]\s*/, '')
}

/** 超过这么多行，或这么多字，云鸢送的话默认收起（任务单：约 6 行 / 约 400 字）。 */
const SENT_FOLD_LINES = 6
const SENT_FOLD_CHARS = 400

/** 去掉开头标签后的正文是不是「长」：行数（含空行之间的段）或字数超过阈值。 */
export function isLongSent(text: string): boolean {
  const body = noticeBody(text)
  return body.length > SENT_FOLD_CHARS || body.split('\n').filter((l) => l.trim() !== '').length > SENT_FOLD_LINES
}

/** 首段：第一个空行之前的那一段（收起时显示它）；整段都没有空行就取前几行。 */
export function firstParagraph(text: string): string {
  const body = noticeBody(text)
  const para = body.split(/\n\s*\n/)[0] ?? body
  const lines = para.split('\n')
  const cut = lines.length > 4 ? lines.slice(0, 4).join('\n') : para
  return cut.length > 240 ? cut.slice(0, 240).trimEnd() + '…' : cut
}

/**
 * 旧数据兜底（仅此两种）：新版本在送入那一刻就带着类别，经配对账本落盘；升级前留下的记录、或还没升级的电脑
 * 上的会话没有类别，只能认这两句云鸢自己写的固定开头。范围就这两种——别的「【云鸢 · …】」开头不认，
 * 用户亲手敲的话也不会被它改样子。
 */
export function legacySentClass(text: string): 'resume' | 'dispatch' | undefined {
  if (text.startsWith('【云鸢 · 行动续接】')) return 'resume' // i18n-allow: 旧记录里云鸢自己写进对话的固定开头，要按原文匹配，不是界面文案
  if (/^先用 lumenlan\.kite\.read_action_doc 读取行动 \S+ 的 \S+（version=\d+），再执行以下任务。\n/.test(text)) return 'dispatch' // i18n-allow: 旧记录里云鸢自己写进对话的固定开头，要按原文匹配，不是界面文案
  return undefined
}
