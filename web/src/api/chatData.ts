// 对话页要向会话所在那台电脑取的三样东西：自会话开始以来的工作目录改动、某个文件相对基线的差异、
// 一次编辑本身的差异。都走会话自己的通道（relay 按会话认主人、查权限），网页拿不到的就如实说拿不到，不估算。
import { kite } from './ws'
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import type { WorkdirChanges } from '../components/chat/chatTypes'
import type { ConvBodyRef, ConvSubtaskProcess, SessionChangesResponse, SessionFileDiffResponse } from '../wire/events'

function reqId(): string {
  return globalThis.crypto?.randomUUID?.() ?? `cd_${Date.now()}_${Math.round(Math.random() * 1e9)}`
}

/** 相对会话工作目录的路径 → 绝对路径（动作行里的路径是绝对的，两边要能对上）；已经是绝对 / ~ 开头的原样。 */
export function inRoot(root: string, p: string): string {
  if (p.startsWith('/') || p.startsWith('~')) return p
  return `${root.replace(/\/+$/, '')}/${p}`
}

/** 绝对路径 → 相对会话工作目录（不在目录下的原样）。 */
export function relToRoot(root: string, p: string): string {
  const base = `${root.replace(/\/+$/, '')}/`
  return p.startsWith(base) ? p.slice(base.length) : p
}

/** 会话自开始以来的改动。拿不到（不是 git 仓库、基线太大、读取超时、请求失败）一律是 unavailable：小条整条不出现。 */
export async function loadSessionChanges(sessionId: string, machineId: string, root: string): Promise<WorkdirChanges> {
  let r: SessionChangesResponse
  try {
    r = await kite.sendFileRequest<SessionChangesResponse>('session.changes.request', { reqId: reqId(), sessionId })
  } catch {
    return { state: 'unavailable' }
  }
  if (r.state !== 'ok') return { state: 'unavailable' }
  return {
    state: 'ok',
    machineId,
    root,
    foreign: !!r.foreign,
    files: (r.files ?? []).map((f) => ({ path: inRoot(root, f.path), status: f.status, added: f.added, removed: f.removed, binary: f.binary })),
  }
}

/** 一个文件相对会话基线的差异原文（统一格式）；path 是相对会话工作目录的路径。 */
export async function loadSessionFileDiff(sessionId: string, path: string): Promise<string> {
  const r = await kite.sendFileRequest<SessionFileDiffResponse>('session.file-diff.request', { reqId: reqId(), sessionId, path })
  if (r.status !== 'ok') throw new Error('diff_unavailable') // 页面自己说「没读到」，这里的码只进控制台
  return r.diff ?? ''
}

/** 完整输出一页的字节数（与服务端分页一致）。 */
export const CONV_BODY_PAGE = 64 * 1024

/** 读一页完整输出最多等多久。 */
export const CONV_BODY_TIMEOUT_MS = 15_000

/** 读一段完整输出（GET /v1/sessions/:id/conv-blobs/:blobId）：offset 起最多 limit 字节；没有 nextOffset 就是读到底了。超时或 signal 取消都按失败抛出。 */
export async function readConvBody(sessionId: string, blobId: string, offset = 0, limit = CONV_BODY_PAGE, signal?: AbortSignal): Promise<{ content: string; nextOffset?: number }> {
  const token = await accessToken()
  const ctrl = new AbortController()
  const stop = () => ctrl.abort()
  const timer = setTimeout(stop, CONV_BODY_TIMEOUT_MS)
  if (signal?.aborted) stop()
  signal?.addEventListener('abort', stop, { once: true })
  try {
    const resp = await fetch(`${config.apiBase}/sessions/${encodeURIComponent(sessionId)}/conv-blobs/${encodeURIComponent(blobId)}?offset=${offset}&limit=${limit}`, {
      headers: { Authorization: `Bearer ${token}` },
      signal: ctrl.signal,
    })
    if (!resp.ok) throw new Error('body_unavailable')
    const data = (await resp.json()) as { content?: string; nextOffset?: number }
    return { content: data.content ?? '', nextOffset: data.nextOffset || undefined }
  } finally {
    clearTimeout(timer)
    signal?.removeEventListener('abort', stop)
  }
}

/** 一次编辑本身的差异原文：带引用就按引用分页读全文；没有引用取自智能体自己的编辑记录，记录里没有的如实失败。 */
export async function loadEditDiff(sessionId: string, actionId: string, index: number, ref?: ConvBodyRef): Promise<string> {
  if (ref) {
    let out = ''
    for (let at: number | undefined = 0; at !== undefined; ) {
      const page = await readConvBody(sessionId, ref.id, at)
      out += page.content
      at = page.nextOffset !== undefined && page.nextOffset > at ? page.nextOffset : undefined
    }
    return out
  }
  const r = await kite.requestConvEdit(sessionId, actionId, index)
  if (!r.ok || r.patch === undefined) throw new Error('diff_unavailable')
  return r.patch
}

/** 子任务自己的过程（按派出它的那条动作的编号）。回包原样交给弹窗：取不到的原因在 reason 里，由弹窗按码说话。 */
export async function loadSubtaskProcess(sessionId: string, actionId: string, q: { beforeSeq?: number; sinceRev?: number; epoch?: string }): Promise<ConvSubtaskProcess> {
  return kite.requestConvSubtask(sessionId, actionId, q)
}
