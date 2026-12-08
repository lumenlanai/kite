// 通过 file.stat 为 chatPaths 批量查询对话中的路径。
// 宿主（对话页）给出会话所在的电脑与允许访问的根目录，并决定「点开小卡」怎么打开；这里只管问与答。
import { fileStat } from '../../api/files'
import { interpolate, locale } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import { MAX_FILE_STAT_PATHS } from '../../wire/events'
import { dirLabelOf, type ChatPathSource, type FileProbe, type ResolvedPath } from './chatPaths'
import type { FileStatEntry } from '../../wire/events'

export interface ChatPathContext {
  machineId: string
  /** 会话的工作目录：只认它之下的东西，与文件页同一套根目录。 */
  root: string
  /** 对话页带上：电脑据此也认这场对话的智能体自己的文件夹。 */
  sessionId?: string
  /** 智能体的显示名：写进产物文件夹里文件的「所在位置」。 */
  agentName?: string
}

/** 一条 file.stat 结果 → 结论：在且是文件才算 ok；不在看 reason，旧 daemon 不给 reason 就是「没问到」，不猜成已删除。 */
function probeOf(ctx: ChatPathContext, e: FileStatEntry): FileProbe {
  if (e.exists && e.kind === 'file' && e.relPath) {
    const name = e.relPath.split('/').pop() || e.relPath
    // 电脑回了 root：文件在智能体自己的文件夹里，用它作根打开，位置写「{agent} 生成的文件」（子目录再接 · 目录）。
    const root = e.root || ctx.root
    const dirLabel = e.root && ctx.agentName ? agentFilesLabel(ctx.agentName, e.root, e.relPath) : dirLabelOf(root, e.relPath)
    return { state: 'ok', loc: { machineId: ctx.machineId, root, relPath: e.relPath, name, dirLabel }, size: e.size }
  }
  if (e.exists && e.kind === 'dir') return { state: 'outside' }
  if (e.reason === 'missing') return { state: 'missing' }
  if (e.reason === 'outside' || e.reason === 'denied' || e.reason === 'not_file') return { state: 'outside' }
  return { state: 'unknown' }
}

function agentFilesLabel(agent: string, root: string, relPath: string): string {
  const label = interpolate(chatMessages[locale.value].agentFiles, { agent })
  return relPath.includes('/') ? `${label} · ${dirLabelOf(root, relPath)}` : label
}

export function createChatPathSource(
  context: () => ChatPathContext | null,
  open: (file: ResolvedPath, from: MouseEvent) => void = () => {},
): ChatPathSource {
  async function probe(paths: string[]): Promise<Record<string, FileProbe>> {
    const ctx = context()
    // 没有可问的电脑：抛出而不是答「不在」，这样不会被记成「不在」，下次看见再问。
    if (!ctx) throw new Error('chat paths: no machine')
    const out: Record<string, FileProbe> = {}
    const batches: string[][] = []
    for (let i = 0; i < paths.length; i += MAX_FILE_STAT_PATHS) batches.push(paths.slice(i, i + MAX_FILE_STAT_PATHS))
    const replies = await Promise.all(batches.map((batch) => fileStat(ctx.machineId, ctx.root, batch, ctx.sessionId)))
    for (const reply of replies) {
      if (reply.status !== 'ok') throw new Error(reply.error || 'chat paths: stat failed')
      for (const e of reply.entries ?? []) out[e.path] = probeOf(ctx, e)
    }
    return out
  }
  return {
    probe,
    // 正文里的路径记号只要「在、能打开」的那一半；目录、不在、问不到都保持原文，不做成点不开的假链接。
    async resolve(paths) {
      const r = await probe(paths)
      const out: Record<string, ResolvedPath | null> = {}
      for (const p of paths) {
        const v = r[p]
        out[p] = v?.state === 'ok' ? v.loc : null
      }
      return out
    },
    open,
    locate(path) {
      const ctx = context()
      if (!ctx) return null
      const base = `${ctx.root.replace(/\/+$/, '')}/`
      if (!path.startsWith(base) || path.includes('/../')) return null
      const relPath = path.slice(base.length)
      if (!relPath) return null
      return { machineId: ctx.machineId, root: ctx.root, relPath, name: relPath.split('/').pop() || relPath, dirLabel: dirLabelOf(ctx.root, relPath) }
    },
  }
}
