// 用容器开对话，并等到「受理了」或「被拒了」两者之一（冷启动要 20 秒左右，不等会话真正起来）：
//   · 受理：relay 把这台容器推进准备中 / 使用中（container.state 帧），或会话已起；
//   · 被拒：回 session.error（带码）——已有一台在用、一键使用暂停、还没确认报价……
// 受理之后监听继续留着，等同一个 requestId 的会话真的起来：记下「会话属于这台容器」，并交给调用方（通常是跳到新对话）。
// 向导与详情里的「开始对话」「重试」共用这一处。
import { watch } from 'vue'
import { kite } from '../api/ws'
import { useContainersStore } from '../stores/containers'
import type { SessionError, SessionStarted } from '../wire/events'

export type ContainerStartResult = { ok: true } | { ok: false; code: string }

const ACCEPTED = new Set(['starting', 'running', 'idle'])
/** 两个信号都没来时的兜底：按受理处理（失败仍会经容器状态里的码告诉人）。 */
const GIVE_UP_MS = 60_000
/** 会话起来的等待上限：冷启动加恢复工作区，远超一般时长就不再等了。 */
const SESSION_WAIT_MS = 10 * 60_000

export function startContainerChat(containerId: string, opts: { onSession?: (sessionId: string) => void } = {}): Promise<ContainerStartResult> {
  const containers = useContainersStore()
  const requestId = kite.newSessionRequestID()
  return new Promise((resolve) => {
    let accepted = false
    let done = false
    let offOutcome: () => void = () => {}
    let stopWatch: () => void = () => {}
    let timer: ReturnType<typeof setTimeout> | undefined
    let sessionTimer: ReturnType<typeof setTimeout> | undefined
    const cleanup = () => {
      if (done) return
      done = true
      offOutcome()
      stopWatch()
      if (timer) clearTimeout(timer)
      if (sessionTimer) clearTimeout(sessionTimer)
    }
    const accept = () => {
      if (accepted) return
      accepted = true
      stopWatch()
      if (timer) clearTimeout(timer)
      sessionTimer = setTimeout(cleanup, SESSION_WAIT_MS)
      resolve({ ok: true })
    }
    offOutcome = kite.onSessionStartOutcome((o: SessionStarted | SessionError) => {
      if (o.requestId !== requestId) return
      if ('message' in o) {
        if (!accepted) resolve({ ok: false, code: o.code ?? '' })
        cleanup()
        return
      }
      containers.bindSession(o.sessionId, containerId)
      accept()
      if (o.sessionId) opts.onSession?.(o.sessionId)
      cleanup()
    })
    stopWatch = watch(
      () => containers.get(containerId)?.state,
      (state) => { if (state && ACCEPTED.has(state)) accept() },
    )
    timer = setTimeout(accept, GIVE_UP_MS)
    kite.openContainer(containerId, requestId)
  })
}
