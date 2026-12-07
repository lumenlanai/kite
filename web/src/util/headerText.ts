// 会话页头的两种缩写（PENDING 52 方案样例）：
//   shortTitle —— 整句目标取一个短标题：先取第一个分句，再按视觉宽度截断（中日韩字算 2，其余算 1）；
//   pathTail   —— 目录只留最后一段（家目录本身显示 ~）。完整内容由调用方放进悬停提示与浮层。

const CLAUSE = /[，。；：！？、,;:!?]|\s[-–—]\s|——/
const WIDE = /[⺀-鿿가-힯豈-﫿＀-￯]/

function width(ch: string): number {
  return WIDE.test(ch) ? 2 : 1
}

// 英文截断后不以这些虚词收尾（「Check mail cards in the…」）。
const TRAILING = /\s+(?:the|a|an|of|in|on|to|for|and|or|with|so|that|from|at|by)$/i

export function shortTitle(text: string | null | undefined, maxUnits = 34): { text: string; cut: boolean } {
  const full = (text ?? '').trim().replace(/\s+/g, ' ')
  if (!full) return { text: '', cut: false }
  // 拉丁文字一个字符窄得多：同样的视觉宽度能放下约 1.3 倍字符。
  if (!WIDE.test(full)) maxUnits = Math.round(maxUnits * 1.3)
  let head = full
  const m = CLAUSE.exec(full)
  // 第一个分句太短（如「注意：」）就不按分句取，免得标题只剩两三个字。
  if (m && m.index >= 4) head = full.slice(0, m.index).trim()
  let units = 0
  let out = ''
  for (const ch of head) {
    units += width(ch)
    if (units > maxUnits) break
    out += ch
  }
  if (out.length < head.length) {
    // 英文在词边界截断，不留半个单词。
    const sp = out.lastIndexOf(' ')
    if (!WIDE.test(out) && sp > out.length * 0.5) out = out.slice(0, sp)
    out = out.replace(/[\s，,、]+$/, '')
    while (TRAILING.test(out)) out = out.replace(TRAILING, '')
  }
  const cut = out !== full
  return { text: cut ? `${out}…` : out, cut }
}

export function pathTail(path: string | null | undefined): string {
  const p = (path ?? '').trim().replace(/[/\\]+$/, '')
  if (!p) return ''
  if (p === '~') return '~'
  const seg = p.split(/[/\\]/).pop() ?? ''
  return seg || p
}
