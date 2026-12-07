import { watch } from 'vue'
import { kite } from '../api/ws'
import { useFleetStore } from '../stores/fleet'
import { LATE_SUCCESS_MS, startReceipt } from './startReceipt'
import type { SessionPurpose } from '../wire/events'

/**
 * 从任意页面「带着一句话头开一个会话」，并等到它**真的进了权威机群快照**才算数。
 *
 * 🔴 关联、计时、成功优先与晚到成功都在 startReceipt.ts（新建页、陪同行动与这里共用同一处），这里不再自己计时：
 *   · 30 秒没回音只是还在打开，不当失败；150 秒仍没有回音才按 timeoutText 报没等到；
 *   · 先收到起会话错误、之后同一个 requestId 又成功了：done 已按失败收口，成功证据到了改调 onLate（照常带用户过去）；
 *   · 回执到了不等于会话在 store 里：还要等它出现在权威快照里。
 */
export interface StartAgentSessionOptions {
  /** requestId 前缀，只用于关联回执。 */
  requestPrefix: string
  machineId: string
  agent: string
  workspace: string
  firstWord: string
  purpose?: SessionPurpose
  /** 开不起来时的兜底文案（daemon 没给原因时用）。 */
  failedText: string
  /** 一直没有回音时的文案。 */
  timeoutText: string
  /** 已经按失败 / 没回音收口之后，这次请求又成功了：调用方照常带用户去那个会话。 */
  onLate?: (sessionId: string) => void
}

export function startAgentSession(opts: StartAgentSessionOptions): { done: Promise<string>; cancel: () => void } {
  const fleet = useFleetStore()
  const requestId = kite.newSessionRequestID(opts.requestPrefix)
  let cancel = () => {}
  const done = new Promise<string>((resolve, reject) => {
    let settled = false
    let landed = ''
    const cleanup = () => {
      offOutcome()
      stopWatch()
    }
    const finish = (run: () => void) => {
      if (settled) return
      settled = true
      run()
    }
    // 按失败 / 没回音收口后还留着监听，等晚到的成功证据；窗口过了再收。
    const rejectAndLinger = (message: string) => {
      finish(() => reject(new Error(message)))
      window.setTimeout(cleanup, LATE_SUCCESS_MS + 5_000)
    }
    const receipt = startReceipt({
      requestId,
      target: { machineId: opts.machineId, workspace: opts.workspace, agent: opts.agent },
      baselineSessionIds: new Set(fleet.sessions.map((session) => session.id)),
      onPhase: (phase) => {
        if (phase === 'unconfirmed') rejectAndLinger(opts.timeoutText)
      },
      onError: (outcome) => rejectAndLinger(outcome.message || opts.failedText),
      onLanding: (sessionId, info) => {
        landed = sessionId
        if (info.lateAfterFailure || settled) {
          cleanup()
          opts.onLate?.(sessionId)
          return
        }
        // 回执到了不等于会话在 store 里：还要等它出现在权威快照里（下面这个 watch）。
        if (fleet.hasSession(sessionId)) {
          finish(() => resolve(sessionId))
          cleanup()
        }
      },
    })
    cancel = () => {
      receipt.invalidate()
      cleanup()
      finish(() => reject(new Error(opts.failedText)))
    }
    const offOutcome = kite.onSessionStartOutcome((outcome) => void receipt.feedOutcome(outcome))
    const stopWatch = watch(
      () => fleet.sessions.map((session) => session.id).join(','),
      () => {
        receipt.feedSessions(fleet.sessions)
        if (landed && fleet.hasSession(landed)) {
          finish(() => resolve(landed))
          cleanup()
        }
      },
    )
    kite.startSession(
      opts.machineId, opts.agent, opts.workspace, undefined, opts.firstWord,
      undefined, undefined, requestId, opts.purpose,
    )
    receipt.sent()
  })
  return { done, cancel }
}
