import { computed, type MaybeRefOrGetter, toValue } from 'vue'
import { useDecisionsStore } from '../stores/decisions'
import { useAgentWorkStore } from '../stores/agentWork'
import type { DecisionView } from '../wire/events'
import type { DebugAsk } from '../api/debugTunnels'
import type { Session } from '../wire/view'
import { opsDeskHook } from '@lumenlanai/kite-web/hooks'

// 「等你决定」里要你作答的数：智能体问你的、还没答的事 + 等你确认的运营操作 + 停下来、且网页认出了选项的派出会话
// （只能「打开终端看看」的停顿只做通知，不算在这里）。
// 只用来决定入口的颜色（有停着等你的事才用金色）；入口上显示的是 useInboxCount() 的总数。
export function useWaitingCount() {
  const decisions = useDecisionsStore()
  const agentWork = useAgentWorkStore()
  const opsDesk = opsDeskHook()
  return computed(() => decisions.pending.length + (opsDesk?.cards().length ?? 0) + agentWork.answerableSessions.length)
}

// 入口上的总数（用户 10-12 定：入口只留一个数）：停着等你的 + 想请你看一眼的页面。
// 颜色仍按有没有停着等你的事区分（useWaitingCount() > 0 才用金色），数字只有一个。
export function useInboxCount() {
  const waiting = useWaitingCount()
  const decisions = useDecisionsStore()
  return computed(() => waiting.value + decisions.viewCount)
}

// 某一条行动自己的「等你决定」：与顶栏同一套来源，只留属于这条行动的——
//   asks：本行动主持发的、或本行动成员问的，还在等你的提问卡；
//   sessions：本行动成员里停下来、网页认出了选项的会话；
//   views：本行动成员请你看一眼的页面（只在数字里计入，不发金光）。
// count = 三者之和（与行动概览「你的工位」上的数字同源）；gold 只看 asks + sessions（与入口的金色同一判据）。
export interface TaskWaiting {
  asks: DecisionView[]
  sessions: Session[]
  views: DebugAsk[]
  count: number
  gold: boolean
}

export function useTaskWaiting(taskId: MaybeRefOrGetter<string>) {
  const decisions = useDecisionsStore()
  const agentWork = useAgentWorkStore()
  return computed<TaskWaiting>(() => {
    const id = toValue(taskId)
    const mine = new Set(agentWork.groups.find((g) => g.taskId === id)?.sessions.map((s) => s.id) ?? [])
    const asks = id ? decisions.pending.filter((d) => d.taskId === id || (!!d.sessionId && mine.has(d.sessionId))) : []
    const sessions = agentWork.answerableSessions.filter((s) => mine.has(s.id))
    const views = decisions.views.filter((v) => !!v.sessionId && mine.has(v.sessionId))
    return { asks, sessions, views, count: asks.length + sessions.length + views.length, gold: asks.length + sessions.length > 0 }
  })
}
