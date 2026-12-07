import { defineStore } from 'pinia'
import { reactive } from 'vue'

// 等待卡 / 提问卡在本页记着的作答状态，按「会话 + 卡」存：切到极客模式、切到别的对话再回来，卡上还是原样
// （以前放在对话页组件里，组件一卸载就清空，交出去的答案和没交的勾选都跟着没了）。
//   · local：卡面的即时态（已交出：… / 没送成的原因 / 填到一半停手 / 要重新选一遍），外加交出去的那句答案原文。
//   · draft：提问卡还没交的作答（每题勾了哪几项、自己填的字、几道题时停在第几页）。
// 卡收起（已回答 / 已结束 / 已撤回）时由对话页清掉对应条目；交出去之后草稿清掉。
// 刷新：草稿、正在交的答案与答案原文存进本标签页的 sessionStorage（不跨设备、不跨标签页）；读写失败一律按没有处理。
export interface QuestionLocal {
  pending?: string
  /** 可以再试一次的失败：按码查好的一句话，草稿留着。 */
  failure?: string
  /** 替你填到一半停手了：改成请你去极客模式接着答。 */
  stopped?: boolean
  /** 没送到的答复要重新选一遍（没记住上一次的答案）：卡回到待答。 */
  reopen?: boolean
  /** 交出去的答案（卡面「已交出：…」那一句）：填写中、填到一半停手时都照这句写，卡收起才清。 */
  answer?: string
}
export interface QuestionDraft {
  page: number
  picks: number[][]
  texts: string[]
  freeOn: boolean[]
}

// 交出去之后多久还没生效就不再算「正在交」（与对话页按键生效的等待同一个时长）。
export const WAIT_TAKE_EFFECT_MS = 6000
const PREFIX = 'kite.askCard:'

interface Stored {
  sid: string
  menuId: string
  pending?: string
  pendingAt?: number
  answer?: string
  draft?: QuestionDraft
}

const isNums = (x: unknown): x is number[] => Array.isArray(x) && x.every((v) => Number.isInteger(v))
function validDraft(d: unknown): d is QuestionDraft {
  if (!d || typeof d !== 'object') return false
  const v = d as QuestionDraft
  return Number.isInteger(v.page) && Array.isArray(v.picks) && v.picks.every(isNums)
    && Array.isArray(v.texts) && v.texts.every((t) => typeof t === 'string')
    && Array.isArray(v.freeOn) && v.freeOn.every((b) => typeof b === 'boolean')
}
const str = (x: unknown) => (typeof x === 'string' && x ? x : undefined)

function readAll(): Stored[] {
  const out: Stored[] = []
  try {
    const ss = sessionStorage
    for (let i = 0; i < ss.length; i++) {
      const k = ss.key(i)
      if (!k?.startsWith(PREFIX)) continue
      try {
        const v = JSON.parse(ss.getItem(k) ?? '') as Partial<Stored>
        if (!str(v?.sid) || !str(v?.menuId)) continue
        out.push({
          sid: v.sid!, menuId: v.menuId!, pending: str(v.pending), answer: str(v.answer),
          pendingAt: typeof v.pendingAt === 'number' ? v.pendingAt : undefined,
          draft: validDraft(v.draft) ? v.draft : undefined,
        })
      } catch {
        // 坏的一条按没有处理
      }
    }
  } catch {
    // sessionStorage 不可用（隐私模式、被禁用）：只在本页记着
  }
  return out
}
const keyOf = (sid: string, menuId: string) => `${PREFIX}${JSON.stringify([sid, menuId])}`

export const useQuestionLocalStore = defineStore('questionLocal', () => {
  const locals = reactive<Record<string, Record<string, QuestionLocal>>>({})
  const drafts = reactive<Record<string, Record<string, QuestionDraft>>>({})
  const pendingAt = new Map<string, number>()
  const EMPTY: Record<string, QuestionLocal> = Object.freeze({}) as Record<string, QuestionLocal>

  function persist(sid: string, menuId: string) {
    const l = locals[sid]?.[menuId]
    const d = drafts[sid]?.[menuId]
    const k = keyOf(sid, menuId)
    const rec: Stored = { sid, menuId }
    if (l?.pending) {
      rec.pending = l.pending
      rec.pendingAt = pendingAt.get(k) ?? Date.now()
    }
    if (l?.answer) rec.answer = l.answer
    if (d) rec.draft = d
    try {
      if (!rec.pending && !rec.answer && !rec.draft) sessionStorage.removeItem(k)
      else sessionStorage.setItem(k, JSON.stringify(rec))
    } catch {
      // 存不下就只在本页记着
    }
  }

  function localsOf(sid: string): Record<string, QuestionLocal> {
    return locals[sid] ?? EMPTY
  }
  function get(sid: string, menuId: string): QuestionLocal | undefined {
    return locals[sid]?.[menuId]
  }
  function set(sid: string, menuId: string, v: QuestionLocal) {
    const k = keyOf(sid, menuId)
    if (v.pending && !locals[sid]?.[menuId]?.pending) pendingAt.set(k, Date.now())
    if (!v.pending) pendingAt.delete(k)
    ;(locals[sid] ??= {})[menuId] = v
    persist(sid, menuId)
  }
  // 交出去的那一下到点不再算「正在交」：答案原文留着，其余即时态放掉。
  function settle(sid: string, menuId: string) {
    const l = locals[sid]?.[menuId]
    if (!l) return
    if (l.answer) set(sid, menuId, { answer: l.answer })
    else drop(sid, menuId)
  }
  function drop(sid: string, menuId: string) {
    if (locals[sid]) delete locals[sid][menuId]
    pendingAt.delete(keyOf(sid, menuId))
    persist(sid, menuId)
  }
  function draftOf(sid: string, menuId: string): QuestionDraft | undefined {
    return drafts[sid]?.[menuId]
  }
  function saveDraft(sid: string, menuId: string, d: QuestionDraft) {
    ;(drafts[sid] ??= {})[menuId] = { page: d.page, picks: d.picks.map((p) => [...p]), texts: [...d.texts], freeOn: [...d.freeOn] }
    persist(sid, menuId)
  }
  function clearDraft(sid: string, menuId: string) {
    if (!drafts[sid]?.[menuId]) return
    delete drafts[sid][menuId]
    persist(sid, menuId)
  }
  // 卡收起：这张卡在本页记着的一切都不再需要。
  function clear(sid: string, menuId: string) {
    if (!locals[sid]?.[menuId] && !drafts[sid]?.[menuId]) return
    if (locals[sid]) delete locals[sid][menuId]
    if (drafts[sid]) delete drafts[sid][menuId]
    pendingAt.delete(keyOf(sid, menuId))
    persist(sid, menuId)
  }

  // 刷新后接着用本标签页存下的：「正在交」只认还在等待时长之内的，过了就只留答案原文。
  const now = Date.now()
  for (const r of readAll()) {
    if (r.draft) (drafts[r.sid] ??= {})[r.menuId] = r.draft
    const left = r.pending && r.pendingAt ? WAIT_TAKE_EFFECT_MS - (now - r.pendingAt) : 0
    const l: QuestionLocal = {}
    if (r.answer) l.answer = r.answer
    if (r.pending && left > 0) {
      l.pending = r.pending
      pendingAt.set(keyOf(r.sid, r.menuId), r.pendingAt!)
      setTimeout(() => {
        if (locals[r.sid]?.[r.menuId]?.pending === r.pending) settle(r.sid, r.menuId)
      }, left)
    }
    if (l.answer || l.pending) (locals[r.sid] ??= {})[r.menuId] = l
  }

  return { localsOf, get, set, settle, drop, draftOf, saveDraft, clearDraft, clear }
})
