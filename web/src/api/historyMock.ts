// 仅 dev（mock 模式）：回看的示例数据——记录快照、继续可用性、检索、旧链接定位。只被 api/history.ts 与 ws 的 mock 分支动态引用，生产构建会摇掉。
// ?mockContinue= / ?mockConv= 见 api/config.ts。
import { config } from './config'
import { mockSnapshot } from './mockChat'
import { useFleetStore } from '../stores/fleet'
import type { SnapshotWindow } from '../stores/conv'
import type { ArchiveLocate, ConvItem, ConvRecordMeta, ConvSnapshot, ConvSnapshotDenied, HistoryContinue, HistorySearchItem, HistorySearchPage } from '../wire/events'

const wait = (ms: number) => new Promise((r) => setTimeout(r, ms))

// i18n-allow-block: 只在 dev 的 mock 分支存在的示例对话正文与口令，生产构建会摇掉
const CONTENT = [
  '我先把发布说明里的版本号核对一遍，再看中英文案有没有漏翻的地方。',
  '分页接口在最后一页多返回了一条，前端按游标去重之后就不重复了。',
  '历史页的搜索改成按会话标题和对话内容一起搜，结果按最近打开排序。',
  '会话列表的取数拆成进行中和历史两段，历史只取最近三十天。',
  '这次发布之前先在测试账号上走一遍主路径，确认继续按钮能接上。',
]
const FAIL_QUERY = '出错'
// i18n-allow-block-end

/** 记录里没有「还开着」的东西：定格时在跑的轮 / 动作 / 等待都收成终态。 */
function closeOpen(items: ConvItem[]): ConvItem[] {
  return items
    .filter((it) => !it.provisional)
    .map((it) => {
      if (it.kind === 'turn' && it.state === 'running') return { ...it, state: 'ended' as const }
      if (it.kind === 'action' && it.state === 'running') return { ...it, state: 'interrupted' as const }
      // 子任务也一样：对话结束时还在跑的，记录里是「已停止」（不当成完成，也不留着在跑）。
      if (it.kind === 'action' && it.subtask?.state === 'running') return { ...it, subtask: { ...it.subtask, state: 'stopped' as const, endedAt: it.subtask.startedAt + 60_000, failure: 'session_ended' } }
      if (it.kind === 'waiting' && it.state === 'open') return { ...it, state: 'withdrawn' as const, phase: undefined, drive: undefined }
      return it
    })
}

const REASON: Record<string, string> = { pending: 'record_pending', failed: 'record_failed', gone: 'record_missing' }

/** ws 的 mock 分支：记录视图的快照 / 否定回答。切窗口（往上 / 往后 / 以某条为锚）与导航索引与直播视图同一套（mockSnapshot）。 */
export function mockRecordReply(sid: string, requestId: string, window: SnapshotWindow): { snap?: ConvSnapshot; denied?: ConvSnapshotDenied } {
  const reason = REASON[config.mockConv]
  if (reason) return { denied: { sessionId: sid, requestId, reason } }
  const live = mockSnapshot(sid, requestId, window)
  const items = closeOpen(live.items)
  const now = Date.now()
  const textOnly = config.mockConv === 'textOnly'
  const record: ConvRecordMeta = {
    version: 1,
    source: textOnly ? 'legacy_text' : 'native',
    complete: config.mockConv !== 'partial',
    startedAt: now - 3 * 3600_000,
    endedAt: now - 2 * 3600_000,
    outcome: { code: 'done' },
    counts: { messages: items.filter((i) => i.kind === 'user' || i.kind === 'text').length, actions: items.filter((i) => i.kind === 'action').length, questions: items.filter((i) => i.kind === 'waiting').length, textBytes: 0 },
  }
  const snap: ConvSnapshot = { ...live, epoch: 'rec:mock', rev: 0, items, record, compacting: null }
  delete snap.live
  delete snap.turn
  return { snap }
}

export async function mockContinueCheck(_sessionId: string): Promise<HistoryContinue> {
  await wait(200)
  const m = config.mockContinue
  if (m === 'none') return { available: false, reason: 'native_missing' }
  if (m === 'resuming') return { available: false, reason: 'resuming' }
  return { available: true }
}

function endedRows() {
  const fleet = useFleetStore()
  return fleet.sessions.filter((s) => s.endedAt && s.task).map((s, i) => ({ s, i }))
}

function snippetOf(text: string, q: string): string | undefined {
  const at = text.toLowerCase().indexOf(q.toLowerCase())
  if (at < 0) return undefined
  const from = Math.max(0, at - 12)
  const to = at + q.length + 24
  return (from > 0 ? '…' : '') + text.slice(from, to) + (to < text.length ? '…' : '')
}

export async function mockSearch(q: string): Promise<HistorySearchPage> {
  await wait(350)
  if (q === FAIL_QUERY) throw new Error('mock')
  const hits: HistorySearchItem[] = []
  for (const { s, i } of endedRows()) {
    const title = s.title || s.id
    const end = s.endedAt ? Date.parse(s.endedAt) : undefined
    const byTitle = snippetOf(title, q)
    if (byTitle) {
      hits.push({ taskId: s.task!.id, sessionId: s.id, title, endedAt: end, historyAt: end, hit: { field: 'title', snippet: byTitle } })
      continue
    }
    const byContent = snippetOf(CONTENT[i % CONTENT.length]!, q)
    if (byContent) hits.push({ taskId: s.task!.id, sessionId: s.id, title, endedAt: end, historyAt: end, hit: { field: 'content', snippet: byContent } })
  }
  // 历史分组里那 75 条已结束的行动（与行动列表的演示数据同一份命名），按标题命中。
  const taskTitles = ['整理发布说明', '核对中英文案', '排查流量面板的分页问题', '给归档页加搜索', '重构会话列表的取数'] // i18n-allow: 只在 dev 的 mock 分支存在的演示行动标题，与 mockFeed 同一份命名
  for (let k = 0; k < 75; k++) {
    const title = `${taskTitles[k % taskTitles.length]} ${k + 1}`
    const byTitle = snippetOf(title, q)
    if (!byTitle) continue
    const end = Date.UTC(2026, 9, 18, 12) - k * 5 * 3600 * 1000
    hits.push({ taskId: `tk_mock_hist_${String(k).padStart(3, '0')}`, title, endedAt: end, historyAt: end, hit: { field: 'title', snippet: byTitle } })
  }
  const rank = { title: 0, outcome: 1, content: 2 } as const
  hits.sort((a, b) => rank[a.hit.field] - rank[b.hit.field] || (b.historyAt ?? 0) - (a.historyAt ?? 0))
  return { items: hits.slice(0, 20) }
}

export async function mockLocate(archiveId: string): Promise<ArchiveLocate | null> {
  await wait(150)
  if (archiveId.startsWith('gone')) return null
  if (archiveId.startsWith('old')) return { archiveId, record: 'ready' }
  const first = endedRows()[0]?.s
  return first ? { taskId: first.id, sessionId: first.id } : null
}

export async function mockDeleteRecord(_archiveId: string): Promise<void> {
  await wait(200)
}
