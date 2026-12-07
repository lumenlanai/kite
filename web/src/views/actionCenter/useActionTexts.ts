import { accountOptions } from '@lumenlanai/kite-web/hooks'
import { computed } from 'vue'
import { planNodeStateLabel, projectStateLabel, projectWaitingOnHuman, translatedValue } from './labels'
import { dateTime } from './timeText'
import { quotaResumeText } from './waitText'
import { type ActionProject, type WorkOrder } from '../../api/actionCenter'
import { locale, t, type MessageKey } from '../../i18n'
import { useFleetStore } from '../../stores/fleet'
import { parseJsonObject } from '../../util/jsonObject'
import type { ActionCenterState } from './useActionCenterState'

/** 行动页里依赖当前行动状态的文案：来源、等待原因、额度暂停、机器名等。 */
export interface TextsDeps {
  arrangingIds: ActionCenterState['arrangingIds']
  dataAsOf: ActionCenterState['dataAsOf']
  fleet: ReturnType<typeof useFleetStore>
  resources: ActionCenterState['resources']
  selectedProject: ActionCenterState['selectedProject']
}

export function useActionTexts(deps: TextsDeps) {
  const { arrangingIds, dataAsOf, fleet, resources, selectedProject } = deps

  // 委托来源徽标：只显示已按当前语言解析好的友好名。
  // appId 是给程序用的，不上界面。
  const fromOtherProduct = computed(() => {
    const mode = selectedProject.value?.delegateMode
    return mode === 'direct' || mode === 'route'
  })

  const delegateSourceName = computed(
    () => selectedProject.value?.delegateSource?.displayName?.trim() ?? '',
  )

  const dataAsOfLabel = computed(() => {
    if (!dataAsOf.value) return ''
    const at = new Date(dataAsOf.value)
    if (Number.isNaN(at.getTime())) return ''
    return t('actionCenter.dataAsOf', {
      time: at.toLocaleTimeString(locale.value, { hour: '2-digit', minute: '2-digit' }),
    })
  })

  function machineName(id: string): string {
    return fleet.machineLabel(id) || id
  }

  // 「正在安排」不是第九种状态，是同一条事实的读法：这场行动还没走到终态，而领队的第一版安排
  // 也还没落下来（[判据 C3]）。判据由服务端算，界面只负责把它说成人话。
  function projectArranging(project: ActionProject): boolean {
    return arrangingIds.value.includes(project.id)
  }

  function projectStateText(project: ActionProject): string {
    if (projectArranging(project)) return t('actionCenter.state.arranging')
    return projectStateLabel(project)
  }

  function nodeBlockedOnHuman(state: string): boolean {
    if (state !== 'dispatching') return false
    const project = selectedProject.value
    return project ? projectWaitingOnHuman(project) : false
  }

  function liveNodeStateText(node: { state: string; workOrderId?: string }, order?: WorkOrder): string {
    if (order?.state === 'queued' && (node.state === 'running' || node.state === 'dispatching')) {
      return t('actionCenter.nodeState.queued')
    }
    // 已交回还写「进行中」，用户会以为它还在跑（2026-09-05 实拍第 ⑦ 步）；此刻它在等验收。
    if (order?.state === 'reported' && node.state === 'running') {
      return t('actionCenter.nodeState.reported')
    }
    return nodeStateText(node)
  }

  function nodeStateText(node: { state: string; workOrderId?: string }): string {
    if (nodeBlockedOnHuman(node.state)) return t('actionCenter.nodeState.waitingHuman')
    return planNodeStateLabel(node.state, Boolean(node.workOrderId))
  }

  function leadPurposeLabel(purpose: string): string {
    return translatedValue(
      purpose,
      {
        plan: 'actionCenter.leadPurpose.plan',
        evaluate: 'actionCenter.leadPurpose.evaluate',
        route: 'actionCenter.leadPurpose.route',
      },
      'actionCenter.leadPurpose.unknown',
    )
  }

  const otherRunningTotal = computed(() => Math.max(0, resources.value?.otherRunning ?? 0))

  // waitNote 是主句下面那行小字：只放**数字明细**，不重复主句已经说过的那句话。
  //
  // 主句改成按码说真因之后，这里再把同一句话说一遍就是啰嗦。
  // 认不出的码仍然回落到服务端给的原文——存量数据里 detail 装的还是整句中文，
  // 那种情况原样显示比空着强（它只是兜底，不是主路）。
  function waitNote(reason?: string, detail?: string): string {
    return waitDetailLabel((reason ?? '').trim(), detail) || plainWaitDetail(detail)
  }

  // waitBlockerSummary 把 relay 已经算好的阻塞明细摊开给用户看。
  //
  // 🔴 这些数字（卡在哪一层、限额多少、已用几个）relay 每次判定都算，
  // API 也一直在传（ActionResourceTarget.blocker / capacities），而界面此前**一处都没渲染**。
  // 结果是用户面对一句「没有空闲的执行名额」无从下手——信息就在浏览器里，只是没显示。
  // 这条修起来最便宜：零后端改动。
  function waitBlockerSummary(): string[] {
    const snapshot = resources.value
    if (!snapshot) return []
    const scopeKeys: Record<string, MessageKey> = {
      owner: 'actionCenter.waitBlocker.scope.owner',
      project: 'actionCenter.waitBlocker.scope.project',
      machine: 'actionCenter.waitBlocker.scope.machine',
      agent: 'actionCenter.waitBlocker.scope.agent',
      account: 'actionCenter.waitBlocker.scope.account',
    }
    const lines: string[] = []
    for (const target of snapshot.targets ?? []) {
      const blocker = target.blocker
      if (!blocker) continue
      const scopeKey = scopeKeys[blocker.scope] ?? accountOptions().blockerScopes?.[blocker.scope]
      const machine = machineName(target.machineId)
      lines.push(
        t('actionCenter.waitBlocker.item', {
          target: `${machine} · ${target.agent}`,
          scope: scopeKey ? t(scopeKey) : blocker.scope,
          used: String(blocker.used + blocker.reserved),
          limit: blocker.limit > 0 ? String(blocker.limit) : '∞',
        }),
      )
    }
    return lines
  }

  // waitDetailLabel 把服务端给的**数字**组成一句话。
  //
  // 服务端从此只回码和数字，不回句子——它没有"账号语言"这个概念，
  // 以前直接拼中文，英文界面的人会收到中文，而且拼出来还带双句号。
  function waitDetailLabel(reason: string, detail?: string): string {
    const params = parseWaitDetail(detail)
    if (!params) return ''
    // 占着工作目录的是这场行动自己的哪一步——说得出名字就说出来。
    // 「正被别人占着」不准：占着它的从来不是别人。
    if (params.step) {
      return t('actionCenter.waitDetail.workspaceStep', { step: params.step })
    }
    // 额度挡住时说清**是哪一档、几时能好**：只说「用量到了阈值」，
    // 用户没法判断该等五分钟还是等到明天（生产实撞 #46）。
    if (params.agent && params.machineId) {
      const target = `${machineName(params.machineId)} · ${params.agent}`
      if (params.resumeAt) {
        return t('actionCenter.waitDetail.quotaUntil', {
          target,
          when: quotaResumeText(params.resumeAt),
        })
      }
      return t('actionCenter.waitDetail.quotaTarget', { target })
    }
    if (reason === 'concurrency_limit' && params.limit && params.running) {
      return t('actionCenter.waitDetail.owner', { limit: params.limit, running: params.running })
    }
    if (params.limit && !params.running) {
      return t('actionCenter.waitDetail.project', { limit: params.limit })
    }
    if (params.limit && params.running) {
      return t('actionCenter.waitDetail.owner', { limit: params.limit, running: params.running })
    }
    return ''
  }

  // 新格式的等待说明是 JSON 对象；存量的（旧版落库）是中文句子。直接解析，解析不出就是句子。
  function parseWaitDetail(detail?: string): Record<string, string> | null {
    return parseJsonObject((detail ?? '').trim()) as Record<string, string> | null
  }

  // 存量 detail 原样显示；新格式的 JSON 不显示给人看。
  function plainWaitDetail(detail?: string): string {
    const raw = (detail ?? '').trim()
    return parseJsonObject(raw) ? '' : raw
  }

  // 「等额度恢复」提示：只在**这次暂停确实是额度导致的**（两个时间都在）时才出。
  // 别的原因停下的项目不会自动恢复，承诺一个恢复时刻就是骗人。
  const quotaPauseNotice = computed(() => {
    const project = selectedProject.value
    if (!project || project.state !== 'paused') return ''
    if (!project.quotaPausedAt || !project.quotaResumeAt) return ''
    return t('actionCenter.quotaPaused', { time: dateTime(project.quotaResumeAt) })
  })

  return { fromOtherProduct, delegateSourceName, dataAsOfLabel, machineName, projectStateText, nodeBlockedOnHuman, liveNodeStateText, nodeStateText, leadPurposeLabel, otherRunningTotal, waitNote, waitBlockerSummary, quotaPauseNotice }
}
