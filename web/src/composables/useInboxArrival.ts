import { ref, watch } from 'vue'
import { config } from '../api/config'
import { useDecisionsStore } from '../stores/decisions'
import { useAgentWorkStore } from '../stores/agentWork'
import { opsDeskHook } from '@lumenlanai/kite-web/hooks'
import { useInboxCount } from './useWaitingCount'

// 新事到达（主持 10-12 定）：不再弹任何提示层，只让顶栏那个「等你决定 N」入口自己提示一次——
// 数字跳一下、整块短暂亮一下（尊重 prefers-reduced-motion）。另外把总数写进浏览器标签页标题「(N) 云鸢」：
// 它不是第二个入口，只是在别的标签页、或窄屏没有顶栏时，让人知道这里有事在等。
//
// 哪些算新到的：仍待处理、还没提示过的事（decisions store 的 noteFresh）；
// 提问与会话停顿看这个浏览器记的「提示过没」，离线期间错过的上线后补提示一次，超过一天的不再提示；
// 页面请求看服务端的 surfacedAt（空 = 还没出现在任何屏幕上）。页面在后台时先不播，转到前台再判。

/** 每来一批新事 +1；顶栏入口据此播一次到达动效。 */
export const inboxArrivalSeq = ref(0)
/** 这一批里有哪几件是页面请求：顶栏实际播了提示后，要为它们回报「已出现在屏幕上」（inbox.surfaced）。 */
export const inboxArrivalViewIds = ref<string[]>([])

let installed = false
export function installInboxArrival() {
  if (installed) return
  installed = true
  const decisions = useDecisionsStore()
  const agentWork = useAgentWorkStore()
  const opsDesk = opsDeskHook()
  const total = useInboxCount()

  watch(() => decisions.pending.map((d) => [d.id, d.createdAt] as const), (list) => {
    for (const [id, createdAt] of list) decisions.noteFresh({ kind: 'decision', id, createdAt })
  }, { immediate: true })
  // 等你确认的运营操作（汇流 DC-3）：原来是一个弹框，现在是牌堆里的卡，到达时同样只让入口提示一次。
  watch(() => (opsDesk?.cards() ?? []).map((d) => [d.id, d.createdAt] as const), (list) => {
    for (const [id, createdAt] of list) decisions.noteFresh({ kind: 'decision', id, createdAt })
  }, { immediate: true })
  watch(() => agentWork.answerableSessions.map((x) => [x.id, x.updatedAt] as const), (list) => {
    for (const [id, at] of list) decisions.noteFresh({ kind: 'session', id, createdAt: at, key: `${id}@${at}` })
  }, { immediate: true })
  watch(() => decisions.views.map((v) => [v.id, v.createdAt, v.surfacedAt ?? ''] as const), (list) => {
    for (const [id, createdAt] of list) decisions.noteFresh({ kind: 'view', id, createdAt })
  }, { immediate: true })

  // 有新到的就播一次，播完清掉（只是「来过一次提示」，不是一个要人去点掉的状态）。
  watch(() => decisions.fresh.length, (n) => {
    if (n > 0) {
      inboxArrivalViewIds.value = decisions.consumeFresh().filter((x) => x.kind === 'view').map((x) => x.id)
      inboxArrivalSeq.value++
    }
  })

  // 页面从后台回到前台：还没出现在屏幕上的页面请求，现在才算「到了」。
  if (typeof document !== 'undefined') {
    document.addEventListener('visibilitychange', () => {
      if (document.visibilityState !== 'visible') return
      for (const v of decisions.views) decisions.noteFresh({ kind: 'view', id: v.id, createdAt: v.createdAt })
    })
  }

  // 标签页标题：「(3) 云鸢」。没事时恢复原标题。
  if (typeof document !== 'undefined') {
    const strip = (s: string) => s.replace(/^\(\d+\+?\)\s*/, '')
    watch(total, (n) => {
      const base = strip(document.title)
      document.title = n > 0 ? `(${n > 99 ? '99+' : n}) ${base}` : base
    }, { immediate: true })
  }

  // 样例（?inbox=）没有真连接来触发上线补拉：自己拉一次。
  if (config.mock && config.mockInbox) {
    if (!decisions.loaded && !decisions.loading) void decisions.load()
  }
}
