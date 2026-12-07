import { computed, onBeforeUnmount, ref, type Ref } from 'vue'
import { useRouter } from 'vue-router'
import { useFleetStore } from '../stores/fleet'
import { useSessionStore } from '../stores/session'
import { sessionPath } from '../util/sessionRoute'
import { startAgentSession } from './startAgentSession'
import { SESSION_PURPOSE_MEMORY_GOVERN } from '../wire/events'
import { useNowTick } from '../util/clock'
import { formatElapsed } from '../util/format'
import { memoryLastRunText } from '../util/memoryLastRun'
import { t } from '../i18n'
import { stopMemoryDigest, type MemoryContext } from '../api/memory'
import { memoryGovernHook } from '@lumenlanai/kite-web/hooks'

/**
 * 记忆的三个动作：让智能体整理一下、现在整理一次、这一轮先停下。
 *
 * 🔴 抽出来是因为它们现在有**两个入口**：记忆页与归档页。
 * 起 PTY 会话那段（起会话 / 等它真进权威快照 / 超时兜底）再下沉到 startAgentSession，邮件页也用它。
 *
 * 🔴 记忆有**两条原料线**，这里只管触发，不管口径：
 * 归档正文出称呼与习惯（过模型），行动工单出搭配（relay 确定性统计）。
 * 界面上怎么讲这件事由各自的文案负责，别在这里替它们措辞。
 */

export interface UseMemoryGovernOptions {
  /** 当前这一页手里的记忆上下文（各页自己加载，这里只读）。 */
  context: Ref<MemoryContext | null>
  /** 动作跑完后重拉一次：状态行要立刻跟上，不能等下次进页面。 */
  reload: () => Promise<void> | void
}

export function useMemoryGovern(options: UseMemoryGovernOptions) {
  const { context, reload } = options
  const router = useRouter()
  const fleet = useFleetStore()
  const sessionStore = useSessionStore()
  const nowTick = useNowTick()

  const governing = ref(false)
  const governError = ref('')
  const stoppingDigest = ref(false)

  let stopGovernWatch: (() => void) | null = null
  onBeforeUnmount(() => stopGovernWatch?.())

  const settings = computed(() => context.value?.settings ?? null)
  /** 上下文层关着时这几个动作都没有意义：没有「整理」这件事可做。 */
  const contextEnabled = computed(() => context.value?.settings.contextEnabled === true)

  // 插件把整理固定在某台机器、某个智能体上（团队版：本人工作空间里的 DeepSeek）。
  const fixed = memoryGovernHook()
  const teamEd = !!fixed
  /** 固定整理时被挡住的原因码（relay 按本人工作空间、团队模型与默认档算出）。 */
  const teamBlockCode = computed(() => (teamEd ? context.value?.digestBlockedCode ?? '' : ''))
  const teamStarting = ref(false)
  /** 卡在模型上、而且本人管得了：给一个直达「模型与派活」的入口。 */
  const governGoModels = computed(
    () => ['team_models_missing', 'tier_option_unavailable'].includes(teamBlockCode.value) && Boolean(fixed?.canManageModels()),
  )
  const governMachine = computed(() =>
    fixed
      ? fixed.machine(fleet.machines)
      : (fleet.machines.find((m) => m.id === settings.value?.agentMachineId) ?? null),
  )
  /** 在那台机上开会话要有个落脚的目录：它自己报的默认目录，否则取第一个被允许的。 */
  const governWorkspace = computed(
    () => governMachine.value?.workspace || governMachine.value?.workspaces?.[0] || '',
  )
  const governReady = computed(() =>
    teamEd
      ? !teamBlockCode.value && Boolean(governMachine.value)
      : Boolean(settings.value?.agent) &&
      governMachine.value?.online === true &&
      Boolean(governWorkspace.value),
  )

  /** 🔴 machineId 不上界面（红线 6）。没有显示名时说「一台没有名字的机器」，不漏裸 id。 */
  function machineLabel(name: string | undefined): string {
    return name?.trim() || t('memory.unnamedMachine')
  }

  /** 开不起来时那一句：差什么就说什么，只说一件——先补上的那件。 */
  const governBlockedReason = computed(() => {
    if (teamEd) {
      if (teamStarting.value) return t('team.mem.gov.wsStarting')
      if (!teamBlockCode.value) return ''
      const key = `team.mem.block.${teamBlockCode.value}`
      const text = t(key as never)
      return text === key ? t('team.error.fallback') : text
    }
    if (governReady.value) return ''
    if (!settings.value?.agent || !governMachine.value) return t('memory.govern.needsAgent')
    const machine = machineLabel(governMachine.value.displayName || governMachine.value.hostname)
    if (!governMachine.value.online) return t('memory.govern.machineOffline', { machine })
    return t('memory.govern.needsWorkspace', { machine })
  })

  /** 正在整理。relay 已经把陈旧的锁抹掉了，这里只认「有没有值」。 */
  const digestStartedAt = computed(() => settings.value?.digestStartedAt ?? '')
  const digesting = computed(() => Boolean(digestStartedAt.value))

  /** 与记忆设置页同一处口径（util/memoryLastRun），不在两边各写一遍。 */
  const lastRunLine = computed(() => {
    if (!settings.value?.lastRunAt) return ''
    return t('memory.lastRunLine', { detail: memoryLastRunText(settings.value) })
  })

  /** 这一轮整理已经跑了多久。读不出时间戳就什么都不说，不编一个 0s 出来。 */
  function relativeDuration(iso: string): string {
    const started = Date.parse(iso)
    if (!Number.isFinite(started)) return ''
    return formatElapsed(nowTick.value - started)
  }

  /** 停掉正在跑的那一轮：起得来就要停得掉，而且要在用户看得见的那个地方停。 */
  async function stopDigest(): Promise<void> {
    if (stoppingDigest.value) return
    stoppingDigest.value = true
    try {
      await stopMemoryDigest()
      await reload()
    } catch {
      governError.value = t('memory.digest.stopFailed')
    } finally {
      stoppingDigest.value = false
    }
  }

  /**
   * 「让智能体整理一下」：**直接开一个已经带着话头的会话**。
   *
   * 🔴 这个会话是 PTY（人就在屏幕前跟它说话），与提炼那条 headless 短任务不是一回事。
   * 判据仍是那一条：这一轮结束之后，还有没有人会回来看一眼。
   */
  /**
   * 已经开着的那个记忆整理会话。
   *
   * 🔴 `purpose` 是 **relay 权威**判定的（web 自报的一律先清空），所以这里认它是可靠的。
   * 只认还活着的：已结束的会话切回去也说不上话。
   */
  const liveGovernSession = computed(
    () =>
      fleet.sessions.find(
        (item) => item.purpose === SESSION_PURPOSE_MEMORY_GOVERN && !item.endedAt,
      ) ?? null,
  )

  async function governWithAgent(firstWord?: string): Promise<void> {
    if (!governReady.value || governing.value) return
    // 已有记忆会话时切回该会话，避免重复创建。
    // 每点一次开一个，一排标签里就会躺着好几个一模一样的会话，而它们改的是同一份记忆。
    // 话头填进输入框、不替他按发送——他可能想先改两句再说。
    const live = liveGovernSession.value
    if (live) {
      const word = firstWord || t('memory.govern.firstWord')
      sessionStore.queueDraft(live.id, word)
      fleet.selectSession(live.id)
      await router.push(sessionPath(live.id))
      return
    }
    const machine = governMachine.value
    const agent = fixed ? fixed.agent : settings.value?.agent
    if (!agent || !machine) return
    governing.value = true
    governError.value = ''
    try {
      // 固定整理的那台（团队版工作空间）停着不算挡住，先开机，上线后照常开整理会话。
      if (teamEd && !machine.online) await bootTeamWorkspace(machine.id)
      if (!governWorkspace.value && !teamEd) return
      const sessionId = await startGovernSession(machine.id, agent, firstWord)
      // 🔴 会话到齐之后才选中、才跳：早一步跳过去，落地的是「还没有进行中的会话」空态页。
      fleet.selectSession(sessionId)
      await router.push(sessionPath(sessionId))
    } catch (error) {
      governError.value =
        error instanceof Error && error.message ? error.message : t('memory.govern.failed')
    } finally {
      governing.value = false
      stopGovernWatch?.()
      stopGovernWatch = null
    }
  }

  /** 把固定整理的那台开起来并等它上线（最多两分钟）。 */
  async function bootTeamWorkspace(machineId: string): Promise<void> {
    teamStarting.value = true
    try {
      await fixed?.startMachine(machineId)
      const until = Date.now() + 120_000
      while (Date.now() < until) {
        if (fleet.machines.find((m) => m.id === machineId)?.online) return
        await new Promise((r) => setTimeout(r, 2000))
      }
      throw new Error(t('team.mem.gov.wsFailed'))
    } finally {
      teamStarting.value = false
    }
  }

  /** 起那个会话并等它真进权威快照（实现与邮件页共用，见 startAgentSession）。 */
  function startGovernSession(machineId: string, agent: string, firstWord?: string): Promise<string> {
    const { done, cancel } = startAgentSession({
      requestPrefix: 'memory', machineId, agent, workspace: governWorkspace.value,
      firstWord: firstWord || t('memory.govern.firstWord'), purpose: SESSION_PURPOSE_MEMORY_GOVERN,
      failedText: t('memory.govern.failed'), timeoutText: t('memory.govern.timeout'),
      // 先报了失败、之后又开起来了：照常带用户过去。
      onLate: (sessionId) => {
        fleet.selectSession(sessionId)
        void router.push(sessionPath(sessionId))
      },
    })
    stopGovernWatch = cancel
    return done
  }

  return {
    contextEnabled,
    governing,
    governError,
    governReady,
    governBlockedReason,
    teamStarting,
    governGoModels,
    stoppingDigest,
    digesting,
    digestStartedAt,
    lastRunLine,
    relativeDuration,
    machineLabel,
    stopDigest,
    governWithAgent,
  }
}
