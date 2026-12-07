// 不在总表里、但允许版本插件改写的独立词表。
// 插件在 messages 里写 table.<表>.<路径> 形式的键，registerMessages 交给这里写进对应的词表；路径不存在当场抛错。
import type { Locale } from './messages'
import { agentKeyMessages, resetAgentKeyWordsCache } from './agentKey'
import { chatMessages } from './chat'
import { dsrUIErrors, dsrUINextSteps } from './dsrUIErrors'
import { dsrRDErrors } from './dsrRDErrors'
import { REGISTERED_APPS, type RegisteredApp } from './ecoApps'

export type TextTable = 'agentKey' | 'chat' | 'dsrUIErrors' | 'dsrUINextSteps' | 'dsrRDErrors' | 'apps'
/** 插件 messages 里改写独立词表的键：table.<表>.<路径>。 */
export type TableTextKey = `table.${TextTable}.${string}`

type Node = { [k: string]: Node | string | undefined }
type CodeTable = Record<string, { zh: string; en: string } | undefined>

const agentKeyRoot = agentKeyMessages as unknown as Record<Locale, Node>
const chatRoot = chatMessages as unknown as Record<Locale, Record<string, string>>
const codeTables: Record<'dsrUIErrors' | 'dsrUINextSteps' | 'dsrRDErrors', CodeTable> = {
  dsrUIErrors: dsrUIErrors as CodeTable,
  dsrUINextSteps: dsrUINextSteps as CodeTable,
  dsrRDErrors: dsrRDErrors as CodeTable,
}
const appsRoot = REGISTERED_APPS as Record<string, RegisteredApp>

interface Slot {
  get(loc: Locale): string | undefined
  set(loc: Locale, value: string): void
}

function unknownKey(key: string): never {
  throw new Error(`unknown table text: ${key}`)
}

/** 路径 → 读写口；路径不存在回 undefined。 */
function slotOf(key: string): Slot | undefined {
  const m = /^table\.(\w+)\.(.+)$/.exec(key)
  if (!m) return undefined
  const [, table, rest] = m
  if (table === 'agentKey') {
    const path = rest.split('.')
    const parentOf = (loc: Locale): Node | undefined => {
      let node: Node | string | undefined = agentKeyRoot[loc]
      for (const seg of path.slice(0, -1)) node = typeof node === 'object' ? node[seg] : undefined
      return typeof node === 'object' ? node : undefined
    }
    const last = path[path.length - 1]
    const has = (loc: Locale) => typeof parentOf(loc)?.[last] === 'string'
    if (!has('zh') && !has('en')) return undefined
    return {
      get: (loc) => (has(loc) ? (parentOf(loc)![last] as string) : undefined),
      set: (loc, value) => {
        const parent = parentOf(loc)
        if (!parent || typeof parent[last] !== 'string') unknownKey(key)
        parent[last] = value
        resetAgentKeyWordsCache()
      },
    }
  }
  if (table === 'chat') {
    if (typeof chatRoot.zh[rest] !== 'string' && typeof chatRoot.en[rest] !== 'string') return undefined
    return {
      get: (loc) => (typeof chatRoot[loc][rest] === 'string' ? chatRoot[loc][rest] : undefined),
      set: (loc, value) => {
        if (typeof chatRoot[loc][rest] !== 'string') unknownKey(key)
        chatRoot[loc][rest] = value
      },
    }
  }
  if (table === 'dsrUIErrors' || table === 'dsrUINextSteps' || table === 'dsrRDErrors') {
    const entry = codeTables[table][rest]
    if (!entry) return undefined
    // 一律就地改内层字段：dsrErrors.ts 把几张错误表浅拷贝成一张，内层 {zh,en} 对象是共享引用。
    return { get: (loc) => entry[loc], set: (loc, value) => void (entry[loc] = value) }
  }
  if (table === 'apps') {
    const [code, form, extra] = rest.split('.')
    const app = appsRoot[code]
    if (!app || extra !== undefined) return undefined
    if (form === undefined) return { get: (loc) => app[loc], set: (loc, value) => void (app[loc] = value) }
    if (form === 'inline' || form === 'start') {
      const field = form === 'inline' ? 'enInline' : 'enStart'
      return {
        get: (loc) => (loc === 'en' ? app[field] : undefined),
        set: (loc, value) => {
          if (loc !== 'en') unknownKey(key)
          app[field] = value
        },
      }
    }
    return undefined
  }
  return undefined
}

/** 读独立词表里的一条（测试与云版比对用）；路径不存在回 undefined。 */
export function tableText(key: TableTextKey, loc: Locale): string | undefined {
  return slotOf(key)?.get(loc)
}

function leafPaths(node: Node, prefix: string[] = []): string[] {
  return Object.entries(node).flatMap(([k, v]) => (typeof v === 'string' ? [[...prefix, k].join('.')] : v ? leafPaths(v, [...prefix, k]) : []))
}

/** 列出全部可改写条目的键（i18n 零命中的测试逐条扫）。 */
export function tableTextKeys(): TableTextKey[] {
  const keys: string[] = []
  const paths = new Set([...leafPaths(agentKeyRoot.zh), ...leafPaths(agentKeyRoot.en)])
  for (const p of paths) keys.push(`table.agentKey.${p}`)
  for (const k of new Set([...Object.keys(chatRoot.zh), ...Object.keys(chatRoot.en)])) keys.push(`table.chat.${k}`)
  for (const table of ['dsrUIErrors', 'dsrUINextSteps', 'dsrRDErrors'] as const) {
    for (const code of Object.keys(codeTables[table])) keys.push(`table.${table}.${code}`)
  }
  for (const code of Object.keys(appsRoot)) keys.push(`table.apps.${code}`, `table.apps.${code}.inline`, `table.apps.${code}.start`)
  return keys as TableTextKey[]
}

/** registerMessages 内部调用：写一条；路径不存在抛 Error(`unknown table text: ${key}`)。 */
export function setTableText(key: TableTextKey, loc: Locale, value: string): void {
  const slot = slotOf(key)
  if (!slot) unknownKey(key)
  slot.set(loc, value)
}
