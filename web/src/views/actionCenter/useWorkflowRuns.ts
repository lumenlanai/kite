import { ref, type Ref } from 'vue'
import { listWorkflowRuns, WORKFLOW_TERMINAL, type WorkflowRunSummary } from '../../api/workflows'

/**
 * 受控工作流行动的列表（左栏）：刷新只带「没到终态的」（一次给全）+ 已结束的最近一页，
 * 更早的在历史分组滚到底时再取（loadMore）。形态同行动列表（useProjectLoader 里的 loadMoreProjects）。
 *
 * 翻页开始后，已显示过的已结束行动在后续刷新里继续保留（刷新只带最新一页）：游标停在更早的位置，
 * 被新动静挤出第一页的行不会再被翻到。
 */
export function useWorkflowRuns(runs: Ref<WorkflowRunSummary[]>) {
  const next = ref('')
  const paging = ref<'idle' | 'loading' | 'error'>('idle')
  let pagingStarted = false
  let refreshSeq = 0

  const isEnded = (run: WorkflowRunSummary) => WORKFLOW_TERMINAL.includes(run.status)

  /** 重新读一遍：没结束的整份换成最新的，已结束的第一页换新、翻过的更早那些保留。失败交给调用方决定要不要吭声。 */
  async function refresh() {
    const seq = ++refreshSeq
    const [open, ended] = await Promise.all([listWorkflowRuns('open'), listWorkflowRuns('ended')])
    if (seq !== refreshSeq) return // 被更新的一次刷新取代了
    const fresh = new Set([...open.items, ...ended.items].map((run) => run.id))
    const kept = pagingStarted ? runs.value.filter((run) => isEnded(run) && !fresh.has(run.id)) : []
    runs.value = [...open.items, ...ended.items, ...kept]
    if (!pagingStarted) next.value = ended.next
  }

  async function loadMore() {
    if (paging.value === 'loading' || !next.value) return
    paging.value = 'loading'
    const seq = refreshSeq
    try {
      const page = await listWorkflowRuns('ended', next.value)
      if (seq !== refreshSeq) { // 翻页期间又刷新过：这一页的游标已经过时，等下一次滚动重来
        paging.value = 'idle'
        return
      }
      const have = new Set(runs.value.map((run) => run.id))
      const fresh = page.items.filter((run) => !have.has(run.id))
      if (fresh.length) runs.value = [...runs.value, ...fresh]
      pagingStarted = true
      next.value = page.next
      paging.value = 'idle'
    } catch {
      paging.value = 'error'
    }
  }

  return { next, paging, refresh, loadMore }
}
