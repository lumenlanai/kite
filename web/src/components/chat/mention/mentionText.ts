// 对话输入框里「@ 提到电脑」的纯规则：什么时候弹、弹层里列谁、插进去长什么样、送出时写成什么。
// 名字由服务端算好随机器列表下发（见 machine.mentionName），这里只用不算；组件只管把这些规则接到输入框上。

/** 弹层里的一行：来自机群快照。 */
export interface MentionMachine {
  id: string
  name: string
  /** 服务端算好的提到名（同名时已带区分）；插入时写进正文、送出时原样放进占位。 */
  label: string
  hostname?: string
  os?: string
  online: boolean
  purposes: string[]
  running: number
  /** 离线从哪一刻起（ISO 时间）；在线时不看。 */
  offlineSince?: string
  /** 这个对话就跑在这台上。 */
  here?: boolean
}

/**
 * 草稿里记着的一次提到：**按位置记**（正文里第 start..end 个字符是「@label」，位置按 UTF-16 单位），按机器编号认。
 * 每次正文变化都按编辑区平移；被编辑区碰到的那一段整段作废，不按显示名在正文里回找。
 */
export interface MentionRef {
  start: number
  end: number
  machineId: string
  label: string
}

export interface MentionTrigger {
  /** @ 在正文里的位置。 */
  start: number
  /** @ 之后、光标之前的那一段。 */
  query: string
}

// @ 前面是这些字符时不算触发：邮箱、路径、代码里的 @ 都长在一个 ASCII 词里。
const WORD_BEFORE = /[A-Za-z0-9_.+\-/\\]/
const QUERY_STOP = /[\s，。、；：！？,;:!?()（）[\]【】"'“”‘’<>《》]/
const MENTION_QUERY_MAX = 32

/** 弹层的 listbox 与每个选项的 DOM 编号：输入框用 aria-controls / aria-activedescendant 指向它们。 */
export const MENTION_LIST_ID = 'mpop-list'
export const mentionOptionId = (i: number) => `mpop-opt-${i}`

/**
 * 光标前有没有一个正在写的提到。
 * 行首、空白之后、或前一个字不是 ASCII 词字符（中文紧挨着写「让@」也算）才触发；
 * 全角 ＠ 与半角 @ 一样。组字期间调用方不调它。光标落在一段已插入的提到里面时不触发。
 */
export function findTrigger(text: string, caret: number, refs: MentionRef[] = []): MentionTrigger | null {
  const upto = text.slice(0, caret)
  const at = Math.max(upto.lastIndexOf('@'), upto.lastIndexOf('＠'))
  if (at < 0) return null
  if (refs.some((r) => at >= r.start && at < r.end)) return null
  const query = upto.slice(at + 1)
  if (query.length > MENTION_QUERY_MAX || QUERY_STOP.test(query)) return null
  const before = at > 0 ? upto[at - 1]! : ''
  if (before && WORD_BEFORE.test(before)) return null
  return { start: at, query }
}

export interface MentionGroups {
  /** 可以插入的：在线的。 */
  online: MentionMachine[]
  /** 只显示、不能插入的：写了字且命中的离线电脑。 */
  offline: MentionMachine[]
  /** 这个账号一台在线的都没有（不论写没写字）。 */
  noneOnline: boolean
}

/** 按名字、主机名、用途找；名字开头命中排前，这个对话所在的那台排最前。离线的只在写了字时列出，且不可选。 */
export function filterMachines(list: MentionMachine[], query: string): MentionGroups {
  const q = query.trim().toLowerCase()
  const score = (m: MentionMachine): number => {
    if (!q) return 1
    const name = m.name.toLowerCase()
    if (name.startsWith(q)) return 3
    if (name.includes(q)) return 2
    if ((m.hostname ?? '').toLowerCase().includes(q) || m.purposes.some((p) => p.toLowerCase().includes(q))) return 1
    return 0
  }
  const hits = list.map((m) => ({ m, s: score(m) })).filter((x) => x.s > 0)
  hits.sort((a, b) => Number(!!b.m.here) - Number(!!a.m.here) || b.s - a.s || a.m.name.localeCompare(b.m.name))
  return {
    online: hits.filter((x) => x.m.online).map((x) => x.m),
    offline: q ? hits.filter((x) => !x.m.online).map((x) => x.m) : [],
    noneOnline: !list.some((m) => m.online),
  }
}

/**
 * 选中一台：把「@已写的那段」换成「@名字 」，返回新正文、新光标位置与新的引用列表。
 * caret 是替换范围的终点——有选区时是选区终点，免得选中的那段旧查询词留在名字后面。
 * 终点后面原本就是空格时直接借用它，不叠出第二个空格；光标总是落在那个空格之后。
 */
export function insertMention(
  text: string,
  trig: MentionTrigger,
  caret: number,
  m: MentionMachine,
  refs: MentionRef[],
): { text: string; caret: number; refs: MentionRef[] } {
  const label = m.label
  const end = Math.max(caret, trig.start + 1)
  const token = `@${label}${text[end] === ' ' ? '' : ' '}`
  const next = text.slice(0, trig.start) + token + text.slice(end)
  const shifted = shiftRefs(text, next, refs)
  const ref: MentionRef = { start: trig.start, end: trig.start + 1 + label.length, machineId: m.id, label }
  return { text: next, caret: trig.start + 1 + label.length + 1, refs: [...shifted, ref].sort((a, b) => a.start - b.start) }
}

/**
 * 正文从 prev 变成 next：按「共同前缀 / 共同后缀」找出被改的那一段，编辑区之前的引用不动、之后的平移，
 * 与编辑区相交的整段作废。最后再核一遍每段仍是「@label」，对不上的作废。
 */
export function shiftRefs(prev: string, next: string, refs: MentionRef[]): MentionRef[] {
  if (prev === next) return validRefs(next, refs)
  let p = 0
  const max = Math.min(prev.length, next.length)
  while (p < max && prev[p] === next[p]) p++
  let s = 0
  while (s < max - p && prev[prev.length - 1 - s] === next[next.length - 1 - s]) s++
  const oldEnd = prev.length - s
  const delta = next.length - prev.length
  const out: MentionRef[] = []
  for (const r of refs) {
    if (r.end <= p) out.push(r)
    else if (r.start >= oldEnd) out.push({ ...r, start: r.start + delta, end: r.end + delta })
  }
  return validRefs(next, out)
}

/** 只留下在正文里仍是「@label」的那些：冲突合并、整段替换、旧草稿之后位置可能对不上。 */
export function validRefs(text: string, refs: MentionRef[]): MentionRef[] {
  const ok = refs.filter((r) => r.start >= 0 && r.end > r.start && text.slice(r.start, r.end) === `@${r.label}`)
  return ok.length === refs.length ? refs : ok
}

/**
 * 光标正好停在一段提到的末尾时，退格整段删掉（它是一个整体，不让人删出半个名字）。
 * 刚插入的提到后面跟着一个空格、光标在空格之后（afterInsert）：这一下退格连空格一起删，一次删干净；
 * 其余情况空格是人自己打的，退格只删空格。
 */
export function deleteMentionBefore(
  text: string,
  caret: number,
  refs: MentionRef[],
  afterInsert = false,
): { text: string; caret: number; refs: MentionRef[] } | null {
  const hit = refs.find((r) => r.end === caret) ?? (afterInsert ? refs.find((r) => r.end + 1 === caret && text[r.end] === ' ') : undefined)
  if (!hit) return null
  const cut = hit.end === caret ? hit.end : caret
  const next = text.slice(0, hit.start) + text.slice(cut)
  return { text: next, caret: hit.start, refs: shiftRefs(text, next, refs.filter((r) => r !== hit)) }
}

// 占位里的名字要能原样放进 {{…}}：去掉会截断占位的 { } |。
const safeLabel = (s: string) => s.replace(/[{}|]/g, '')

/** 送出时的形态：每段提到换成「编号 + 提到名」的占位交给服务端，其余字符一个不改。 */
export function toWireText(text: string, refs: MentionRef[]): string {
  let out = ''
  let pos = 0
  for (const r of validRefs(text, refs).slice().sort((a, b) => a.start - b.start)) {
    out += text.slice(pos, r.start) + `{{kite:machine:${r.machineId}|${safeLabel(r.label)}}}`
    pos = r.end
  }
  return out + text.slice(pos)
}

// 与 wire/mention.go 同形（名字不能为空，也不含 { } |）。
const WIRE_TOKEN = /\{\{kite:machine:([A-Za-z0-9_-]+)\|([^{}|]+)\}\}/g

/** 正文里有没有占位。 */
export function hasWireToken(wire: string): boolean {
  return wire.includes('{{kite:machine:') && new RegExp(WIRE_TOKEN.source).test(wire)
}

/** 服务端送达时的展开：每个占位换成占位里存的名字（不带 @、不带编号）。只用来在记录回来之前显示本机刚发的那条。 */
export function expandWireText(wire: string): string {
  return hasWireToken(wire) ? wire.replace(WIRE_TOKEN, (_, _id: string, label: string) => label) : wire
}

/** 存储形态 → 显示形态：占位显示成「@名字」，名字取占位里存的那个；返回的引用可直接做高亮与编辑。 */
export function wireToDisplay(wire: string): { text: string; refs: MentionRef[] } {
  let text = ''
  let pos = 0
  const refs: MentionRef[] = []
  for (const m of wire.matchAll(WIRE_TOKEN)) {
    const label = m[2]!
    text += wire.slice(pos, m.index)
    refs.push({ start: text.length, end: text.length + 1 + label.length, machineId: m[1]!, label })
    text += `@${label}`
    pos = m.index! + m[0].length
  }
  return { text: text + wire.slice(pos), refs }
}

/** 把正文按引用切成「普通 / 提到」两种片段，供气泡、暂存列表、输入框底下那层高亮用。 */
export function mentionSegments(text: string, refs: MentionRef[]): { t: string; m: boolean }[] {
  const out: { t: string; m: boolean }[] = []
  let pos = 0
  for (const r of validRefs(text, refs)) {
    if (r.start > pos) out.push({ t: text.slice(pos, r.start), m: false })
    out.push({ t: text.slice(r.start, r.end), m: true })
    pos = r.end
  }
  if (pos < text.length) out.push({ t: text.slice(pos), m: false })
  return out
}
