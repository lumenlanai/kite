import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { kite } from '../api/ws'
import { getOpPwStatus } from '../api/opPassword'
import { useFleetStore } from '../stores/fleet'
import { useOpPasswordStore } from '../stores/opPassword'
import { rememberWorkspace } from '../stores/dir'
import { t } from '../i18n'
import { startReceipt, type ReceiptPhase, type StartReceipt } from './startReceipt'
import { toast } from './useToast'
import type { SessionError, SessionStarted, ShellProfile, TierFallback } from '../wire/events'

// 起一个会话（智能体 PTY 或原生终端）并等它真的起来：从新建弹框里搬出来的那一套，新建页用。
//   · 关联、计时、成功优先与晚到成功都在 startReceipt.ts（三个入口共用那一处）：这里只管发请求、操作密码和把阶段交给界面。
//   · 终端会话要先过操作密码；被要求补验时同一个 requestId 至多重发一次。
//   · 30 秒没回音只说「还在打开」（灰字），150 秒才说没等到回音；失败显示后同一次请求又成功了，照常跳转。
export type StartPhase = 'idle' | 'sending' | 'waiting' | 'slow' | 'unconfirmed' | 'failed'

export interface StartSpec {
  machineId: string
  /** 没有 daemon 的终端目标：带它 machineId 留空；ssh 为真走服务器（openSSH），否则是团队主机（openHostShell）。 */
  serverId?: string
  ssh?: boolean
  workspace: string
  shell?: boolean
  shellProfile?: ShellProfile
  agent?: string
  permissionMode?: string
  model?: string
  effort?: string
  // 一次性任务形态的智能体：任务文本是启动参数，必须随 session.start 一起下发。
  initialPrompt?: string
  attachments?: string[]
}

interface Pending extends StartSpec {
  requestId: string
  retriedAfterPIN: boolean
  fallbackShown?: boolean
  receipt: StartReceipt
}

interface SessionStarterDeps {
  /** 会话起好了（只会调用一次）。requestId 就是随启动带上的首条消息的送达编号。 */
  onStarted: (sessionId: string, spec: StartSpec, requestId: string) => void
  /** 被拒的码说成用户话；返回空串就用默认说法。 */
  failureText: (outcome: SessionError, spec: StartSpec) => string
  /** 团队版：档位的模型对这位成员不可用，会话照常开、改用了默认选择（每次启动只回报一次）。 */
  onTierFallback?: (fallback: TierFallback, spec: StartSpec) => void
  /** Dock launches select their own surface and keep failure wording localized. */
  trackSelection?: boolean
  onSent?: (requestId: string) => void
}

export function createSessionStarter(deps: SessionStarterDeps) {
  const fleet = useFleetStore()
  const opPassword = useOpPasswordStore()
  const phase = ref<StartPhase>('idle')
  const error = ref('')
  // 「还没回音」（unconfirmed）不再锁住按钮：用户可以去列表看，也可以改一改再点开始（那样旧请求作废）。
  const busy = computed(() => phase.value === 'sending' || phase.value === 'waiting' || phase.value === 'slow')
  let pending: Pending | null = null
  let disposed = false

  function toStartPhase(p: ReceiptPhase): StartPhase {
    return p === 'landing' ? 'idle' : p
  }

  function newPending(spec: StartSpec, reuseRequestId?: string): Pending {
    const requestId = reuseRequestId || kite.newSessionRequestID()
    const attempt: Pending = {
      ...spec,
      requestId,
      retriedAfterPIN: false,
      receipt: startReceipt({
        requestId,
        target: { machineId: spec.machineId, serverId: spec.serverId, workspace: spec.workspace, shell: spec.shell, agent: spec.agent },
        baselineSessionIds: new Set(fleet.sessions.map((s) => s.id)),
        onPhase: (p) => {
          if (pending?.requestId !== requestId) return
          phase.value = toStartPhase(p)
          if (p === 'slow' || p === 'unconfirmed') error.value = ''
        },
        onError: (outcome) => {
          if (pending?.requestId !== requestId) return
          error.value = deps.failureText(outcome, attempt) || outcome.message || t('newTerm.startFailed')
        },
        onLanding: (sessionId, info) => {
          if (pending?.requestId !== requestId) return
          pending = null
          phase.value = 'idle'
          error.value = ''
          if (info.lateAfterFailure) toast(t('newTerm.lateSuccess'), 6000)
          rememberWorkspace(attempt.machineId, attempt.workspace)
          if (deps.trackSelection !== false && !attempt.serverId) fleet.trackSession(attempt.machineId, attempt.shell ? 'shell' : attempt.agent!, sessionId)
          deps.onStarted(sessionId, attempt, attempt.requestId)
        },
      }),
    }
    return attempt
  }

  function send(attempt: Pending) {
    phase.value = 'sending'
    error.value = ''
    deps.onSent?.(attempt.requestId)
    if (attempt.serverId) {
      if (attempt.ssh) kite.openSSH(attempt.serverId, attempt.requestId)
      else kite.openHostShell(attempt.serverId, attempt.requestId)
    } else if (attempt.shell) {
      if (attempt.shellProfile) kite.openShell(attempt.machineId, attempt.workspace, undefined, attempt.requestId, attempt.shellProfile)
      else kite.openShell(attempt.machineId, attempt.workspace, undefined, attempt.requestId)
    } else {
      const args = [
        attempt.machineId,
        attempt.agent!,
        attempt.workspace,
        attempt.model || undefined,
        attempt.initialPrompt,
        attempt.permissionMode,
        'pty',
        attempt.requestId,
      ] as const
      // 选了思考深度才多带这一个参数（第 10 位，第 9 位是会话用途，这里不用）；没选就和以前一模一样。
      if (attempt.attachments?.length) kite.startSession(...args, undefined, attempt.effort, attempt.attachments)
      else if (attempt.effort) kite.startSession(...args, undefined, attempt.effort)
      else kite.startSession(...args)
    }
    // mock 会话可能在 send() 还在栈上时就已完成。
    if (pending?.requestId === attempt.requestId) attempt.receipt.sent()
  }

  // 快照是跨断线、跨漏帧仍可靠的权威态（回执先于快照到达是常态）：每次变化都交给回执状态机。
  const stopSnapshotWatch = watch(
    () => fleet.sessions,
    (current) => pending?.receipt.feedSessions(current),
  )

  async function onOutcome(outcome: SessionStarted | SessionError) {
    const attempt = pending
    if (!attempt) return
    if (!outcome.requestId) {
      // 旧 daemon 不回显 requestId。成功由权威快照兜底；这里只接同机且无 sessionId 的启动期错误，
      // 避免把同机已有会话的运行期 session.error 劫持成本次启动失败。
      if (!('message' in outcome) || outcome.sessionId || outcome.machineId !== attempt.machineId) return
      outcome = { ...outcome, requestId: attempt.requestId }
    } else if (outcome.requestId !== attempt.requestId) return
    if ('message' in outcome && outcome.code === 'op_password_required' && attempt.shell && !attempt.retriedAfterPIN) {
      phase.value = 'sending'
      const ok = await opPassword.promptForGate()
      if (pending?.requestId !== attempt.requestId) return
      if (!ok) {
        attempt.receipt.invalidate()
        pending = null
        phase.value = 'failed'
        error.value = t('newTerm.startCancelled')
        return
      }
      attempt.retriedAfterPIN = true
      send(attempt) // 同一个 requestId，至多一次
      return
    }
    if (!('message' in outcome) && outcome.tierFallback && !attempt.fallbackShown) {
      attempt.fallbackShown = true
      deps.onTierFallback?.(outcome.tierFallback, attempt)
    }
    attempt.receipt.feedOutcome(outcome)
  }
  const stopOutcome = kite.onSessionStartOutcome((outcome) => void onOutcome(outcome))

  async function shellPasswordReady(): Promise<boolean> {
    const status = await getOpPwStatus()
    if (!status.required) return true
    const freshUntil = status.freshUntil ? Date.parse(status.freshUntil) : 0
    if (freshUntil > Date.now()) return true
    return await opPassword.runChallenge(status.hasPin)
  }

  // requestId：没等到回音（unconfirmed）后重试沿用原来的键，服务端按它认出同一次提交；不传就生成新键（其他调用方行为不变）。
  async function start(spec: StartSpec, opts?: { requestId?: string }) {
    if (disposed || busy.value) return
    // 再点开始：上一次还没回音 / 已失败的请求作废，之后它的回执不再认。
    pending?.receipt.invalidate()
    if (spec.shell) {
      phase.value = 'sending'
      try {
        if (!(await shellPasswordReady())) {
          phase.value = 'failed'
          error.value = t('newTerm.startCancelled')
          return
        }
      } catch (e) {
        phase.value = 'failed'
        error.value = e instanceof Error ? e.message : t('newTerm.startFailed')
        return
      }
    }
    if (disposed) return
    pending = newPending(spec, opts?.requestId)
    send(pending)
  }

  /** 给调用方在别的失败路径（例如行动先存下了）上把阶段标成失败 / 空闲。 */
  function fail(message: string) {
    pending?.receipt.invalidate()
    pending = null
    phase.value = 'failed'
    error.value = message
  }
  function reset() {
    pending?.receipt.invalidate()
    pending = null
    phase.value = 'idle'
    error.value = ''
  }

  function dispose() {
    disposed = true
    pending?.receipt.invalidate()
    pending = null
    stopSnapshotWatch()
    stopOutcome()
  }

  /** 这一次提交的键（同时是随启动带上的首条消息的送达编号）；没有在途提交时为 null。 */
  const requestId = () => pending?.requestId ?? null

  return { phase, error, busy, start, fail, reset, requestId, dispose }
}

export function useSessionStarter(deps: SessionStarterDeps) {
  const starter = createSessionStarter(deps)
  onBeforeUnmount(starter.dispose)
  return starter
}
