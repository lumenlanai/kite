// 结构化载荷的起点特征：独占一行的 JSON 开头、`Key={…}` 片段、`Name{"…` 形态、代码围栏。
// 方括号那条要求后面紧跟 JSON 形态，否则一行「[发布前] 复现…」这样的小标题会被当成载荷。
const machinePayloadMarkers: RegExp[] = [
  /(^|\n)[ \t]*\{/,
  /(^|\n)[ \t]*\[[ \t\n]*[{"']/,
  /[A-Za-z_][\w.]*\s*=\s*[{[]/,
  /[A-Za-z_][\w.]*\{["'[{]/,
  /(^|\n)[ \t]*```/,
]

// 短于这个长度的「像 JSON 的一小段」不折：那多半是人话里顺手带的一对括号，
// 折起来反而把一句完整的话切断。
const minMachinePayloadChars = 80

// 一段正文里最多切几段载荷。够用，也不让一段被精心构造的文字把渲染拖住。
const maxMachineSegments = 8

function machinePayloadIndex(text: string): number {
  let best = -1
  for (const marker of machinePayloadMarkers) {
    const match = marker.exec(text)
    if (!match) continue
    let index = match.index
    while (index < text.length && (text[index] === '\n' || text[index] === ' ' || text[index] === '\t')) {
      index += 1
    }
    if (best < 0 || index < best) best = index
  }
  return best
}

/**
 * 这段载荷在哪里结束。
 *
 * 🔴 载荷必须有**结束位**，不能从第一个标记一刀切到文末。真实的汇报常常是
 * 「一句人话 + 一段代码块 + 又一句人话」——切到文末会把后面那句结论一起折进附件里，
 * 而那句恰恰是用户最想读的。围栏按配对的 ``` 收尾，JSON 按括号配平收尾。
 */

/**
 * 这段载荷在哪里结束。
 *
 * 🔴 载荷必须有**结束位**，不能从第一个标记一刀切到文末。真实的汇报常常是
 * 「一句人话 + 一段代码块 + 又一句人话」——切到文末会把后面那句结论一起折进附件里，
 * 而那句恰恰是用户最想读的。围栏按配对的 ``` 收尾，JSON 按括号配平收尾。
 */
function machinePayloadEnd(text: string, start: number): number {
  if (text.startsWith('```', start)) {
    const close = text.indexOf('```', start + 3)
    return close < 0 ? text.length : close + 3
  }
  const openAt = (() => {
    for (let i = start; i < text.length; i += 1) {
      if (text[i] === '{' || text[i] === '[') return i
    }
    return -1
  })()
  if (openAt < 0) return text.length
  const closing: Record<string, string> = { '{': '}', '[': ']' }
  const stack: string[] = []
  let inString = false
  let quote = ''
  for (let i = openAt; i < text.length; i += 1) {
    const ch = text[i]
    if (inString) {
      if (ch === '\\') { i += 1; continue }
      if (ch === quote) inString = false
      continue
    }
    if (ch === '"' || ch === "'") { inString = true; quote = ch; continue }
    if (ch === '{' || ch === '[') { stack.push(closing[ch]); continue }
    if (ch === '}' || ch === ']') {
      if (stack.pop() !== ch) return text.length
      if (stack.length === 0) return i + 1
    }
  }
  // 没配平：多半是被上游截断过的一段载荷，整段都算它的。
  return text.length
}

export function splitMachinePayload(raw?: string): { human: string; machine: string } {
  const text = (raw ?? '').trim()
  if (!text) return { human: '', machine: '' }
  const machineParts: string[] = []
  let human = ''
  let cursor = 0
  while (cursor < text.length && machineParts.length < maxMachineSegments) {
    const rest = text.slice(cursor)
    const at = machinePayloadIndex(rest)
    if (at < 0) break
    const end = machinePayloadEnd(rest, at)
    if (end - at < minMachinePayloadChars) {
      // 太短，不折：连同这个起点一起并回人话，继续往后找。
      human += rest.slice(0, at + 1)
      cursor += at + 1
      continue
    }
    human += rest.slice(0, at)
    machineParts.push(rest.slice(at, end))
    cursor += end
  }
  if (cursor < text.length) human += text.slice(cursor)
  return { human: human.trim(), machine: machineParts.join('\n').trim() }
}

export function payloadSizeLabel(text: string): string {
  const bytes = new TextEncoder().encode(text).length
  return bytes < 1024 ? `${bytes} B` : `${(bytes / 1024).toFixed(1)} KB`
}

export function sameHumanCopy(left: string, right: string): boolean {
  return left.trim().replace(/\s+/g, ' ') === right.trim().replace(/\s+/g, ' ')
}

// 报告正文的落库上限（relay 的 maxUnattendedSummaryRunes）。
//
// 🔴 它是**服务端的常量**，这里只是为了把「只显示了前多少字」说出来。两边对不上时
// 这句话会说错一个数——所以改动服务端那个常量时，这里要跟着改（截断本身由服务端说了算，
// 界面不做任何截断，只是复述）。
export const reportSummaryCap = 8000
