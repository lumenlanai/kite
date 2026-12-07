// 对话页对「阶段」的几处判断。阶段由 relay 的状态机给，这里只读：
//  · 输入框什么时候被挡：真结束（快照或阶段说已结束）、电脑离线；**本轮失败不挡**——进程还在，下一条消息就是重试；
//  · 本轮失败卡要不要画、画什么码。
import type { SessionPhase, SessionPhaseValue, TurnFailure } from '../wire/events'
import { isDsrCode } from './dsrFailure'

export function chatBlockedOf(i: { ended: boolean; offline: boolean; phase?: SessionPhaseValue }): 'ended' | 'offline' | undefined {
  if (i.ended || i.phase === 'ended') return 'ended'
  if (i.offline) return 'offline'
  return undefined
}

export interface TurnFailureShown {
  code: string
  failure?: TurnFailure | null
}

/**
 * 最近一轮失败的事实：
 *  - 阶段是 turn_failed：取阶段帧的码，没有码取 turn.done 记下的；
 *  - 旧服务端没给阶段：最近一轮记录收尾码是云鸢失败码时，同样画出来（刷新页面后也在）。
 * 阶段是别的（ready、turn_running、ended…）一律不画。
 */
export function failureShownOf(
  phase: SessionPhase | undefined,
  noted: { code: string; failure?: TurnFailure } | undefined,
  lastTurnEndReason: string | undefined,
): TurnFailureShown | null {
  if (phase) {
    if (phase.phase !== 'turn_failed') return null
    const code = phase.code || noted?.code
    return code ? { code, failure: phase.failure ?? noted?.failure ?? null } : { code: 'agent_error', failure: null }
  }
  if (lastTurnEndReason && isDsrCode(lastTurnEndReason)) return { code: lastTurnEndReason, failure: noted?.failure ?? null }
  return null
}
