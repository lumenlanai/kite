// 应用的关联：应用传来的参数怎么核对、哪些对话算本人的、选择框的改动怎么算成增删。
import type { AppLinks } from '../wire/apps'
import type { Session } from '../wire/view'
import { isForeignSession } from '../util/sessionCodename'

export interface LinkOption { code: string; text: string }
/** 选择框里勾上的一份：对话（带它在做哪几条）与会话。 */
export interface LinkPicks { sessions: Record<string, string[]>; actions: string[] }

const MAX_ITEMS = 32
const MAX_KEY_BYTES = 256

/** 非空且不超过 max 个字的文本；不是就返回空串。 */
export const plainText = (v: unknown, max: number): string => (typeof v === 'string' && v.trim() && [...v].length <= max ? v : '')

/** 关联表的键：links: 开头。 */
export const linksKey = (v: unknown): string =>
  typeof v === 'string' && v.startsWith('links:') && new TextEncoder().encode(v).length <= MAX_KEY_BYTES ? v : ''

export function codeList(v: unknown): string[] | null {
  if (v === undefined) return []
  if (!Array.isArray(v) || v.length > MAX_ITEMS || !v.every((x) => plainText(x, 64))) return null
  return [...new Set(v as string[])]
}

export function linkOptions(v: unknown): LinkOption[] | null {
  if (!Array.isArray(v) || v.length > MAX_ITEMS) return null
  const out: LinkOption[] = []
  for (const x of v as Partial<LinkOption>[]) {
    const code = plainText(x?.code, 64)
    const text = plainText(x?.text, 120)
    if (!code || !text || out.some((o) => o.code === code)) return null
    out.push({ code, text })
  }
  return out
}

/** 这个对话是不是本人的（共享电脑上看得到别人的）。 */
export const ownSession = (s: Session, owner: string): boolean => !isForeignSession(s) && (!s.startedBy || !owner || s.startedBy === owner)

export const picksOf = (links: AppLinks): LinkPicks => ({
  sessions: Object.fromEntries((links.sessions ?? []).map((s) => [s.id, [...(s.covers ?? [])]])),
  actions: (links.actions ?? []).map((a) => a.id),
})

/** 只算动过的：没动过的对话与会话两边都不出现。都没动返回 null。 */
export function linkChange(was: LinkPicks, now: LinkPicks): { add: AppLinks; remove: AppLinks } | null {
  const add: Required<Pick<AppLinks, 'sessions' | 'actions'>> = { sessions: [], actions: [] }
  const remove: Required<Pick<AppLinks, 'sessions' | 'actions'>> = { sessions: [], actions: [] }
  const without = (a: string[], b: string[]) => a.filter((x) => !b.includes(x))
  for (const [id, covers] of Object.entries(now.sessions)) {
    const before = was.sessions[id]
    const more = without(covers, before ?? [])
    const less = without(before ?? [], covers)
    if (!before || more.length) add.sessions.push({ id, ...(more.length ? { covers: more } : {}) })
    if (less.length) remove.sessions.push({ id, covers: less })
  }
  for (const id of Object.keys(was.sessions)) if (!(id in now.sessions)) remove.sessions.push({ id })
  add.actions = without(now.actions, was.actions).map((id) => ({ id }))
  remove.actions = without(was.actions, now.actions).map((id) => ({ id }))
  return [add.sessions, add.actions, remove.sessions, remove.actions].some((x) => x.length) ? { add, remove } : null
}
