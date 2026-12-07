import { defineStore } from 'pinia'
import { reactive, shallowReactive } from 'vue'
import { getStaged, postStaged, stagedOp, type StagedFailure, type StagedResult } from '../api/stagedApi'
import type { StagedAttachment, StagedItem, StagedList } from '../wire/events'

// 忙时暂存列表：服务端那份是唯一的真相，这里只缓存最近一次收到的整份列表（session.staged 帧 / 接口回包），
// 不在本地推演任何状态。每个改动都带上当前版本；被拒就换成服务端回的最新列表，由页面如实说一句原因，不自动重试。
//   · 只有被「观看」的会话才缓存：对话页挂载时 watch，卸载时释放。
//   · 编辑租约：本页开始编辑某一条后每 20 秒续一次约（60 秒到期）；续不上就收起编辑框。
const LEASE_RENEW_MS = 20_000

/** 页面上要说的原因：服务端的被拒码，加上编辑租约丢了。 */
export type StagedNotice = StagedFailure | 'lease'

export const useStagedStore = defineStore('staged', () => {
  const lists = shallowReactive<Record<string, StagedList>>({})
  const notice = reactive<Record<string, StagedNotice | ''>>({})
  /** 本页正在编辑的那一条（别处在编辑只在列表里标 editing，本页不开编辑框）。 */
  const editing = reactive<Record<string, string>>({})
  const pending = reactive<Record<string, boolean>>({})
  /** 本页正在保存 / 取消的那一条编辑：这段时间里列表上它的编辑标记没了，是自己收的，不是租约到期。 */
  const finishing = new Map<string, string>()
  const watchers = new Map<string, number>()
  const leases = new Map<string, ReturnType<typeof setInterval>>()

  const list = (sid: string): StagedList | undefined => lists[sid]
  const has = (sid: string, id: string) => !!lists[sid]?.items.some((x) => x.id === id)

  function stopLease(sid: string) {
    const t = leases.get(sid)
    if (t) clearInterval(t)
    leases.delete(sid)
    delete editing[sid]
  }

  /** 收到整份列表（帧或回包）：版本更旧的丢掉；本页正编辑的那条没了或租约没了，收起编辑框。 */
  function apply(next: StagedList) {
    const cur = lists[next.sessionId]
    if (cur && next.rev < cur.rev) return
    lists[next.sessionId] = next
    const id = editing[next.sessionId]
    if (!id) return
    const it = next.items.find((x) => x.id === id)
    if (!it) stopLease(next.sessionId)
    else if (!it.editing) {
      stopLease(next.sessionId)
      if (finishing.get(next.sessionId) !== id) notice[next.sessionId] = 'lease'
    }
  }

  async function load(sid: string) {
    const r = await getStaged(sid)
    if (r.ok && 'list' in r) apply(r.list)
  }

  /** 对话页挂载时调：读一次，之后靠帧保持最新。返回释放函数。 */
  function watch(sid: string): () => void {
    watchers.set(sid, (watchers.get(sid) ?? 0) + 1)
    void load(sid)
    let released = false
    return () => {
      if (released) return
      released = true
      const n = (watchers.get(sid) ?? 1) - 1
      if (n > 0) {
        watchers.set(sid, n)
        return
      }
      watchers.delete(sid)
      stopLease(sid)
      delete lists[sid]
      delete notice[sid]
    }
  }

  /** 断线重连之后：每个还在看的会话重新读一次。 */
  function resync() {
    for (const sid of watchers.keys()) void load(sid)
  }

  /** 一个改动的外壳：带上当前版本，成功换新列表，被拒换成服务端的最新列表并记下原因。同一会话同时只放一个在途改动。 */
  async function act(sid: string, call: (rev: number) => Promise<StagedResult>): Promise<StagedResult | null> {
    const cur = lists[sid]
    if (!cur || pending[sid]) return null
    pending[sid] = true
    notice[sid] = ''
    try {
      const r = await call(cur.rev)
      if (r.ok) {
        if ('list' in r) apply(r.list)
        return r
      }
      if (r.list) apply(r.list)
      notice[sid] = r.reason
      return r
    } finally {
      pending[sid] = false
    }
  }

  /** 网页发一条的唯一入口：服务端按会话阶段决定，忙就进列表，不忙就直接送（回包带送达记录）。被拒时列表与原因都更新，原文留在输入框由调用方处理。 */
  async function stage(sid: string, body: { id: string; text: string; attachments?: StagedAttachment[] }): Promise<StagedResult> {
    notice[sid] = ''
    const r = await postStaged(sid, body)
    if (r.ok) {
      if ('list' in r) apply(r.list)
    } else {
      if (r.list) apply(r.list)
      notice[sid] = r.reason
    }
    return r
  }

  async function startEdit(sid: string, id: string) {
    if (editing[sid]) return
    const r = await act(sid, (rev) => stagedOp(sid, 'edit', rev, { id }))
    if (!r?.ok || !has(sid, id)) return
    editing[sid] = id
    leases.set(
      sid,
      setInterval(() => {
        void stagedOp(sid, 'lease', lists[sid]?.rev ?? 0, { id }).then((lr) => {
          if (lr.ok && 'list' in lr) return apply(lr.list)
          if (!lr.ok && lr.reason !== 'unavailable') {
            if (lr.list) apply(lr.list)
            stopLease(sid)
            notice[sid] = 'lease'
          }
        })
      }, LEASE_RENEW_MS),
    )
  }
  /** 保存 / 取消编辑的外壳：请求在途期间，列表（回包或推送帧）里这一条编辑标记没了是预期的结果。 */
  async function finishEdit(sid: string, id: string, call: (rev: number) => Promise<StagedResult>) {
    finishing.set(sid, id)
    try {
      return await act(sid, call)
    } finally {
      finishing.delete(sid)
    }
  }
  async function saveEdit(sid: string, id: string, text: string) {
    const r = await finishEdit(sid, id, (rev) => stagedOp(sid, 'save', rev, { id, text }))
    // 保存成功，或这一条已经不在了：都不再编辑；被拒（比如空消息）留着编辑框，让人改。
    if (r?.ok || !has(sid, id)) stopLease(sid)
    return r
  }
  async function cancelEdit(sid: string, id: string) {
    const r = await finishEdit(sid, id, (rev) => stagedOp(sid, 'cancel', rev, { id }))
    if (r?.ok || !has(sid, id)) stopLease(sid)
    return r
  }
  /** 立即发送（口径 3）：把排队条上的这一条送进终端排队，不打断这一轮。 */
  const insertNow = (sid: string, id: string) => act(sid, (rev) => stagedOp(sid, 'send', rev, { id }))
  const remove = (sid: string, id: string) => act(sid, (rev) => stagedOp(sid, 'remove', rev, { id }))
  const removeAll = (sid: string) => act(sid, (rev) => stagedOp(sid, 'removeAll', rev))
  const undoMerge = (sid: string) => act(sid, (rev) => stagedOp(sid, 'undoMerge', rev))
  const resume = (sid: string) => act(sid, (rev) => stagedOp(sid, 'resume', rev))

  /** 合并前先看合并后的样子（不改列表）。 */
  async function previewMerge(sid: string, ids: string[]): Promise<StagedItem | null> {
    const r = await act(sid, (rev) => stagedOp(sid, 'merge', rev, { ids, newId: newId(), preview: true }))
    return r?.ok && r.result === 'preview' ? r.preview : null
  }
  const merge = (sid: string, ids: string[]) => act(sid, (rev) => stagedOp(sid, 'merge', rev, { ids, newId: newId() }))

  function clearNotice(sid: string) {
    notice[sid] = ''
  }

  return { lists, notice, editing, pending, list, has, apply, load, watch, resync, stage, startEdit, saveEdit, cancelEdit, insertNow, remove, removeAll, undoMerge, resume, previewMerge, merge, clearNotice }
})

function newId(): string {
  return globalThis.crypto?.randomUUID?.() ?? `sg_${Date.now()}_${Math.round(Math.random() * 1e9)}`
}
