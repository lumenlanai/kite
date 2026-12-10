// 会话生命周期态单一真相源：从旧会话页抽出，桌面与移动会话页共用同一份判据，
// 防 headless 复发漂移。**红线**：生命周期态一律以 **fleet 快照为权威**（current.running / suspendedAt /
// endedAt / tui / vendor），**绝不**读事件驱动的 session store（isRunning/isSuspended）——后者跨 relay 重启 /
// web 重连会残留 stale-true（漏收 session.done），致 ended 短路失效、已结束会话被误塞进 headless 分支渲染
// Composer/快捷栏/「正在跑」（MEMORY 多次记的真机根因）。relay 每次会话态变更都 broadcastFleet，故 fleet
// 既即时又重连安全；这些字段早于 #212 即存在于所有已部署 relay，只发 web 即修，不依赖 relay 重新部署。
import { computed, type Ref } from 'vue'
import type { Session } from '../wire/view'
import { isArchivableSession } from '../util/sessionDelete'
import { useAgentFactsStore } from '../stores/agentFacts'

export function useSessionLifecycle(current: Ref<Session | null>) {
  const facts = useAgentFactsStore()
  // 在线可交互：挂起时 phase 仍存活，但暂时不能向 daemon 发送输入。
  const running = computed(() => !!current.value?.running && !current.value?.suspendedAt)
  // 挂起·可重连中间态（[修 #13]）：daemon 离线但会话槽未真结束——有挂起起点（suspendedAt）且尚未真结束
  // （无 endedAt）。区别于真 ended，daemon 回来即恢复。
  const suspended = computed(() => !!current.value?.suspendedAt && !current.value?.endedAt)
  // 已结束·只读态：既不在跑、也非挂起·可重连 = 真结束。
  const ended = computed(() => !running.value && !suspended.value)
  // 真·交互 TUI 镜像模式：daemon 权威上报（current.tui）。为真则渲 xterm 终端镜像。
  const isTUI = computed(() => !!current.value?.tui)
  // 归档是否可回看：智能体会话都可回放（看承载与类别，不看是哪一家）；仅 shell / ssh 不归档。与删除文案同口径。
  const archivable = computed(() => isArchivableSession(current.value))
  // 这家恢复后接不上之前的上下文（红线 G1 如实告知）：后台明确报 false 才提示；缺失（旧版 daemon）与 true 都不提示。
  const resumeContextNote = computed(() => {
    const session = current.value
    if (!suspended.value || !session) return false
    return facts.cap(facts.bySession(session), 'resumeKeepsContext') === false
  })
  return { running, suspended, ended, isTUI, archivable, resumeContextNote }
}
