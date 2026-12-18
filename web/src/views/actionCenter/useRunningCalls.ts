import { computed, ref, watch, type Ref } from 'vue'
import { durationText, leadRetryReasonText } from './leadCallText'
import { listHeadlessCalls, stopHeadlessCall, type ActionProject, type HeadlessCall, type LeadInvocation } from '../../api/actionCenter'
import { t } from '../../i18n'
import { terminalStates } from './labels'

/** 在跑的调用要读的外部状态：都由行动中心页面提供。 */
export interface RunningCallsDeps {
  leadInvocations: Readonly<Ref<LeadInvocation[]>>
  machineName: (id: string) => string
  selectedId: Readonly<Ref<string>>
  selectedProject: Readonly<Ref<ActionProject | null>>
}

export function useRunningCalls(deps: RunningCallsDeps) {
  const { leadInvocations, machineName, selectedId, selectedProject } = deps

  // 在跑的调用只用于选中的、进行中的受控行动：没选中或已到终态时不拉，免得白白占请求。
  const pollWanted = computed(() => {
    const p = selectedProject.value
    return !!selectedId.value && !!p && p.id === selectedId.value && !terminalStates.includes(p.state)
  })
  // 选中的受控行动进入「进行中」那一刻读一次；之后按 5 秒一拍。
  watch(
    () => (pollWanted.value ? selectedId.value : ''),
    (id) => { if (id) void refreshRunningCalls() },
  )

  // 这一刻真的在跑的一次性调用：领队评估、目标选择、无人值守执行都走它，
  // 没有会话、不在机群树里。不可见就是不可管理，所以它在流的末尾有一条活动指示，并且只给一个
  // 动作——停。
  const runningCalls = ref<HeadlessCall[]>([])
  const stoppingCallId = ref('')

  const stopCallError = ref('')
  const nowTick = ref(Date.now())

  let clockTimer: number | undefined

  // 领队那一档此刻**服务端**认不认为它在跑。
  //
  // 🔴 界面上「领队正在安排下一步 · 已用 8m25s / 最多 20m」在那一轮早就结束之后还在计时，
  // 2026-09-03 生产上复现了三次，每次都要刷新页面才消失。两个来源说的不是同一件事：
  // 在途调用清单是拉取式的、可能慢一拍，而行动详情里的调用记录带着终态。
  // 详情说「没有一次在途」时，本地那条就不该再计时——它已经是过去时了。
  // 🔴 只在详情**真的带着调用记录**时才据它判断：记录为空说的是「这一页还没读到」，
  // 不是「没有一次在途」。把这两者混起来，会把真在跑的那一轮从界面上抹掉——
  // 那比多显示一会儿糟得多。
  const leadCallSettledOnServer = computed(() =>
    leadInvocations.value.length > 0 &&
    !leadInvocations.value.some((invocation) => invocation.outcome === 'running'),
  )

  // 刚起的那一轮要给详情投影一点追上的时间，否则会把真在跑的那条误清掉。
  const runningCallGraceMs = 20_000

  // 过了预算还挂着，说明它已经被服务端的 watchdog 收走了（那边同样按 deadline 加宽限判）。
  const runningCallDeadlineGraceMs = 30_000

  const projectRunningCalls = computed(() => {
    const projectId = selectedId.value
    if (!projectId) return []
    return runningCalls.value.filter((call) => {
      if (call.projectId !== projectId) return false
      const started = Date.parse(call.startedAt)
      const deadline = Date.parse(call.deadline)
      if (Number.isFinite(deadline) && nowTick.value > deadline + runningCallDeadlineGraceMs) {
        return false
      }
      if (call.kind === 'lead' && leadCallSettledOnServer.value &&
        Number.isFinite(started) && nowTick.value - started > runningCallGraceMs) {
        return false
      }
      return true
    })
  })

  // 领队此刻是不是正在看那些交回来的报告。
  //
  // 🔴 2026-08-25 生产实况：执行体 17:31:57 交回报告，领队 17:32:05 就被唤起做评估、
  // 跑了 8 分 43 秒才给出裁决；而那段时间里报告卡片上只摆着「接受 / 驳回」——
  // 用户读到的是「整场行动卡在我身上」，于是以为它崩了。
  // 人工拍板从来是**可以抢在领队前面**的入口，不是唯一出路。这一句把它说出来。
  const leadEvaluating = computed(() =>
    projectRunningCalls.value.some(
      (call) => call.kind === 'lead' && call.purpose === 'evaluate',
    ),
  )

  async function refreshRunningCalls() {
    try {
      runningCalls.value = await listHeadlessCalls()
    } catch {
      // 读不到就保持上一次的结果：读失败不该把它清空成「什么都没在跑」——
      // 那是一句我们并不知道的话。
    }
  }

  async function stopRunningCall(call: HeadlessCall) {
    if (stoppingCallId.value) return
    stoppingCallId.value = call.id
    stopCallError.value = ''
    try {
      await stopHeadlessCall(call.id)
      runningCalls.value = runningCalls.value.filter((item) => item.id !== call.id)
    } catch {
      stopCallError.value = t('actionCenter.runningCallStopFailed')
    } finally {
      stoppingCallId.value = ''
    }
  }

  function runningCallLabel(call: HeadlessCall): string {
    return call.kind === 'worker'
      ? t('actionCenter.flow.liveWorker', { machine: machineName(call.machineId) })
      : t('actionCenter.flow.liveLead')
  }

  function runningCallMeta(call: HeadlessCall): string {
    const started = Date.parse(call.startedAt)
    if (!Number.isFinite(started)) return ''
    const elapsed = durationText((nowTick.value - started) / 1000)
    const budgetMs = Date.parse(call.deadline) - started
    const parts = [
      Number.isFinite(budgetMs) && budgetMs > 0
        ? t('actionCenter.flow.liveBudget', {
            elapsed,
            budget: durationText(budgetMs / 1000),
          })
        : t('actionCenter.flow.liveElapsed', { duration: elapsed }),
    ]
    if ((call.attempt ?? 0) > 1) {
      parts.push(t('actionCenter.flow.liveAttempt', { n: String(call.attempt) }))
    }
    const reason = leadRetryReasonText(call)
    if (reason) parts.push(reason)
    return parts.join(' · ')
  }

  function elapsedText(startedAt: string): string {
    const started = Date.parse(startedAt)
    if (!Number.isFinite(started)) return ''
    return t('actionCenter.flow.liveElapsed', {
      duration: durationText((nowTick.value - started) / 1000),
    })
  }

  /** 页面打开期间每 5 秒走一拍：时钟前进；页面可见、没在停某个调用时顺手刷新在跑的调用。 */
  function startCallClock() {
    const timer = window.setInterval(() => {
      // 页面所在的环境已经拆掉（组件没卸载就被丢掉的场合）：不再走拍，也不去读已经不存在的 document。
      if (typeof document === 'undefined') {
        clearInterval(timer)
        return
      }
      nowTick.value = Date.now()
      if (document.visibilityState !== 'hidden' && !stoppingCallId.value && pollWanted.value) {
        void refreshRunningCalls()
      }
    }, 5_000)
    clockTimer = timer
  }
  function stopCallClock() {
    if (clockTimer !== undefined) window.clearInterval(clockTimer)
  }

  return { stoppingCallId, stopCallError, nowTick, projectRunningCalls, leadEvaluating, refreshRunningCalls, stopRunningCall, runningCallLabel, runningCallMeta, elapsedText, startCallClock, stopCallClock }
}
