// 对话页里「换模型 / 思考深度」的前端控制。
// 状态只有一份：relay 的切换槽，经 fleet 快照里这个会话的 switchModel / pendingSwitch / lastSwitch 回到这里；
// 这里不在本地推演状态，只做三件事：把用户的选择变成请求、把槽里的状态翻成界面上的一行话、管小卡与提醒框的开合。
//   · 点另一个模型 → 先弹提醒（可能影响回答质量），点「仍要切换」才请求；只拖深度 → 不弹，直接请求。
//   · 请求在服务端按「忙时排队、不忙立刻生效、排队中再请求合并」处理；这一轮结束后才真正去换。
//   · 被拒的原因按码查人话（i18n/chatSwitch），查不到有兜底，码本身不出现在界面上。
import { computed, ref, shallowReactive, watch, type ComputedRef } from 'vue'
import { agentCapsOf, dshBlockOf, effortChoicesForModel, modelLacksAutoPermission, modelOptionFor, effortChoicesFor, type DshBlock } from '../api/modelOptions'
import { cancelSwitch, requestSwitch } from '../api/sessionSwitch'
import { interpolate, locale } from '../i18n'
import { chatSwitchMessages, switchReasonText } from '../i18n/chatSwitch'
import { useRunOptionsStore, runOptionsKey } from '../stores/runOptions'
import { runOptionsState, runOptionsFailText } from '../util/runOptionsState'
import { useFleetStore } from '../stores/fleet'
import { useAgentReadinessStore } from '../stores/agentReadiness'
import { useAgentFactsStore } from '../stores/agentFacts'
import { catalogToModelOption } from '../util/agentReadiness'
import { choiceLabels, choicesToModelOption } from '../util/sessionChoices'
import { noTerminalSession } from '../util/conversationMount'
import { agentModelLabel, fitEffort, modelDisplayName } from '../util/modelLabel'
import type { ModelGroup } from '../api/workflows'
import type { Session, SwitchRequest, SwitchValues } from '../wire/view'

/** 结果条只在最近一段时间里出现：切换槽里留着的是「最近一次」，隔很久再打开页面不该冒出一条旧结果。 */
const RESULT_MAX_AGE_MS = 10 * 60_000
/** 一次顺利换成、没有附带说明的结果，只在刚换完那一会儿提一句。 */
const OK_RESULT_MS = 30_000

const DISMISSED_LIMIT = 20
const dismissedBySession = shallowReactive(new Map<string, string[]>())
const dismissedStorageKey = (sessionId: string) => `kite:switch:dismissed:${sessionId}`

function readDismissed(sessionId: string): string[] {
  const remembered = dismissedBySession.get(sessionId)
  if (remembered) return remembered
  try {
    const stored: unknown = JSON.parse(localStorage.getItem(dismissedStorageKey(sessionId)) ?? '[]')
    if (Array.isArray(stored)) return stored.filter((key): key is string => typeof key === 'string').slice(-DISMISSED_LIMIT)
  } catch {
    // 浏览器可能禁止访问存储，仍可在当前页面生命周期内记住。
  }
  return []
}

function rememberDismissed(sessionId: string, key: string) {
  const keys = readDismissed(sessionId)
  if (keys.includes(key)) return
  const recent = [...keys, key].slice(-DISMISSED_LIMIT)
  dismissedBySession.set(sessionId, recent)
  try {
    localStorage.setItem(dismissedStorageKey(sessionId), JSON.stringify(recent))
  } catch {
    // 写入被拒时仍保留本次打开期间的记录。
  }
}

export type SwitchEntry = 'hidden' | 'ready' | 'offline' | 'ended'
export type SwitchResultKind = 'ok' | 'partial' | 'fail' | 'unconfirmed'
export interface SwitchResultLine {
  key: string
  kind: SwitchResultKind
  text: string
  notes: string[]
  /** 有「再试一次」：失败 / 没能确认；电脑离线或对话结束时没有（再试也是白试）。 */
  retry: boolean
}

export function useSessionSwitch(
  session: ComputedRef<Session>,
  opts: {
    agentName: ComputedRef<string>
    /** 智能体正在跑一轮：提醒框里说「这一轮结束后再换」。 */
    busy: ComputedRef<boolean>
    ended: ComputedRef<boolean>
    offline: ComputedRef<boolean>
    hasQueuedMessages?: ComputedRef<boolean>
    /** 当前时刻（毫秒），由页面的时钟给，结果条随它到期。 */
    now: ComputedRef<number> | { value: number }
  },
) {
  const fleet = useFleetStore()
  const words = computed(() => chatSwitchMessages[locale.value])

  // ── 能不能换 ──
  const entry = computed<SwitchEntry>(() => {
    const m = session.value.switchModel
    // 真 TUI 会话与没有终端的结构化对话（不带 tui）都能换；relay 的 switchModel.available 是最终判据。
    if (!m?.available || !(session.value.tui || noTerminalSession(session.value, fleet.machines.find((x) => x.id === session.value.machineId)))) return 'hidden'
    if (opts.ended.value || m.blocked === 'session_ended') return 'ended'
    if (opts.offline.value || m.blocked === 'machine_offline') return 'offline'
    return 'ready'
  })
  const entryTitle = computed(() => (entry.value === 'ended' ? words.value.entryEnded : entry.value === 'offline' ? words.value.entryOffline : words.value.entry))

  // ── 当前值与排队值 ──
  const current = computed<SwitchValues>(() => ({
    model: session.value.runtimeOptions?.model ?? '',
    effort: session.value.runtimeOptions?.effort ?? '',
  }))
  // 本页刚提请成功、快照还没带回来的那一份：让条不空一拍。槽里出现同一个请求的结果后就不再用它。
  const local = ref<SwitchRequest | null>(null)
  const pending = computed<SwitchRequest | null>(() => {
    if (session.value.pendingSwitch) return session.value.pendingSwitch
    const l = local.value
    return l && session.value.lastSwitch?.requestId !== l.requestId ? l : null
  })
  watch(() => session.value.id, () => { local.value = null; rejected.value = null; popOpen.value = false; confirm.value = null })
  const applying = computed(() => pending.value?.state === 'applying')

  // ── 选项（模型清单与深度档位，向服务端取，打开小卡时刷新）──
  const optionsStore = useRunOptionsStore()
  const runOptions = computed(() => ({ models: optionsStore.models, efforts: optionsStore.efforts }))
  // ACP 会话（agy、grok、DeepSeek 的结构化对话）的模型与深度只认这个会话自己回显的 choices；
  // 没带 choices 的会话（旧版接入程序、PTY）：DeepSeek 认就绪检查给的清单（该入口检查过才有），别的家照旧用服务端的清单。
  const choices = computed(() => session.value.runtimeOptions?.choices)
  const readinessStore = useAgentReadinessStore()
  const agentFacts = useAgentFactsStore()
  const readinessCatalog = computed(() => readinessStore.of(session.value.machineId, session.value.agent)?.catalog ?? null)
  const modelLabels = computed<Record<string, string>>(() => ({ ...Object.fromEntries((readinessCatalog.value?.models ?? []).map((m) => [m.id, m.label])), ...choiceLabels(choices.value) }))
  const nameOf = (m: string | undefined) => modelDisplayName(m, modelLabels.value)
  const row = computed(() => (choices.value ? choicesToModelOption(session.value.machineId, session.value.agent, choices.value, current.value.model ?? '') : readinessCatalog.value ? catalogToModelOption(session.value.machineId, session.value.agent, readinessCatalog.value, modelOptionFor(runOptions.value.models, session.value.machineId, session.value.agent)?.modelGroups) : modelOptionFor(runOptions.value.models, session.value.machineId, session.value.agent)))
  const shownModel = computed(() => pending.value?.target.model ?? current.value.model ?? '')
  const shownEffort = computed(() => pending.value?.target.effort ?? current.value.effort ?? '')
  const baseEfforts = computed(() => (choices.value ? (choices.value.efforts ?? []).map((e) => e.value) : effortChoicesFor(runOptions.value.efforts, session.value.machineId, session.value.agent, agentCapsOf(fleet.machines, session.value.machineId, session.value.agent))))
  // 带 choices 的会话换模型时只带模型：别的模型的档位换过去才知道，所以模型在换的时候深度区置灰，换好再调。
  const effortPendingModel = computed(() => !!choices.value && !!pending.value?.target.model && pending.value.target.model !== current.value.model)
  const efforts = computed(() => (effortPendingModel.value ? [] : effortChoicesForModel(row.value, baseEfforts.value, shownModel.value)))
  const effortFixed = computed(() => !effortPendingModel.value && baseEfforts.value.length > 0 && efforts.value.length === 0)
  // 这一家此刻换不了模型的原因（DeepSeek）：小卡换成一句原因，不画空清单和滑块。
  const blocked = computed<'' | DshBlock>(() => dshBlockOf(row.value) ?? '')
  const models = computed(() => {
    const list = row.value?.models ?? []
    const cur = current.value.model
    return cur && !list.includes(cur) ? [cur, ...list] : list
  })

  const optionsKey = computed(() => runOptionsKey(session.value.machineId, session.value.agent))
  const optionsState = computed(() => choices.value ? 'ready' as const : runOptionsState(optionsStore.state, row.value, optionsStore.refreshing.has(optionsKey.value), optionsStore.readErrors.get(optionsKey.value)))
  const failText = computed(() => runOptionsFailText(optionsStore.readErrors.get(optionsKey.value) ?? row.value?.reason, opts.agentName.value))
  const reread = () => optionsStore.reread(session.value.machineId, session.value.agent)

  // OpenCode 按厂商分好的清单（完整取值）；缺 = 平铺。当前模型不在里面时由清单组件归到它自己的厂商，这里不动。
  const groups = computed<ModelGroup[] | undefined>(() => row.value?.modelGroups)

  // ── 小卡与提醒框 ──
  const popOpen = ref(false)
  const anchor = ref<HTMLElement | null>(null)
  const confirm = ref<{ model: string } | null>(null)

  function open(el: HTMLElement) {
    if (entry.value !== 'ready') return
    anchor.value = el
    popOpen.value = !popOpen.value
    if (popOpen.value) {
      rejected.value = null
      if (!choices.value) {
        if (agentFacts.bySession(session.value).info?.readiness === true) void readinessStore.ensure(session.value.machineId, session.value.agent)
        void optionsStore.ensure()
      }
    }
  }
  function chooseModel(m: string) {
    popOpen.value = false
    confirm.value = { model: m }
  }
  function chooseEffort(e: string) {
    popOpen.value = false
    void submit({ effort: e })
  }
  // 「自动」那一行：只在能确定时才写——当前权限档是「自动」（取这台电脑上这个智能体的默认档），且目标模型核实过不支持「自动」。
  const machineAuto = computed(() => fleet.machines.find((m) => m.id === session.value.machineId)?.agentPermissions?.[session.value.agent] === 'auto')
  const confirmTitle = computed(() => (confirm.value ? interpolate(words.value.confirmTitle, { model: nameOf(confirm.value.model) }) : ''))
  const confirmLines = computed(() => {
    const c = confirm.value
    if (!c) return []
    const lines: string[] = [words.value.confirmScope]
    if (machineAuto.value && modelLacksAutoPermission(row.value, c.model)) lines.push(interpolate(words.value.confirmAuto, { model: nameOf(c.model) }))
    if (opts.busy.value) lines.push(interpolate(words.value.confirmBusy, { agent: opts.agentName.value }))
    return lines
  })
  function onConfirm() {
    const c = confirm.value
    confirm.value = null
    if (!c) return
    // 会话带 choices（ACP 对话自报可选值）时只带模型：新模型的档位换过去才知道，换完按新模型给出的档位再调。
    if (choices.value) return void submit({ model: c.model })
    // 原档位不在新模型的清单里：落到新模型有的、不高于原档的最高一档（与新建会话同一条规则）；新模型不能调深度就不带深度。
    const next = effortChoicesForModel(row.value, baseEfforts.value, c.model)
    const fit = fitEffort(shownEffort.value, next)
    void submit({ model: c.model, ...(fit && fit !== shownEffort.value ? { effort: fit } : {}) })
  }
  function cancelConfirm() {
    confirm.value = null
  }

  // ── 提请 / 撤销 ──
  const rejected = ref<string | null>(null)
  const sending = ref(false)
  async function submit(change: { model?: string; effort?: string }) {
    if (applying.value || sending.value) return
    rejected.value = null
    sending.value = true
    const sid = session.value.id
    try {
      const r = await requestSwitch(sid, { ...change, ...(change.model ? { acknowledgeQualityImpact: true } : {}) })
      if (session.value.id !== sid) return
      if (r.ok) local.value = r.request
      else rejected.value = r.reason
    } finally {
      sending.value = false
    }
  }
  async function undo() {
    const p = pending.value
    if (!p || p.state !== 'queued') return
    const r = await cancelSwitch(session.value.id, p.requestId)
    if (!r.ok && r.reason !== 'not_cancelable') rejected.value = r.reason
    if (r.ok) local.value = null
  }

  // ── 条：排队 / 生效中 ──
  const targetText = (p: SwitchRequest) => {
    const model = p.target.model ?? p.before?.model ?? current.value.model
    const effort = p.target.effort ?? (p.target.model && effortFixed.value ? '' : (p.before?.effort ?? current.value.effort))
    return agentModelLabel(model, effort, modelLabels.value)
  }
  const strip = computed(() => {
    const p = pending.value
    if (!p) return null
    const text = interpolate(p.state === 'queued' ? words.value.pendingAfter : words.value.applying, { target: targetText(p) })
    return { state: p.state as 'queued' | 'applying', text, canUndo: p.state === 'queued' }
  })

  // ── 条：结果 ──
  const resultKey = (r: SwitchRequest) => `${r.requestId}:${r.state}`
  const resultLine = computed<SwitchResultLine | null>(() => {
    const w = words.value
    const agent = opts.agentName.value
    if (rejected.value) {
      return { key: `rejected:${rejected.value}`, kind: 'fail', text: failedText(current.value, rejected.value), notes: [], retry: false }
    }
    const r = session.value.lastSwitch
    if (!r || r.state === 'canceled' || readDismissed(session.value.id).includes(resultKey(r))) return null
    const age = opts.now.value - Date.parse(r.at)
    if (!(age <= RESULT_MAX_AGE_MS)) return null
    const model = r.target.model ?? r.before?.model ?? current.value.model
    const effort = r.target.effort ?? (r.target.model ? undefined : r.before?.effort)
    const notes: string[] = []
    if (r.notes?.approvalDowngraded) notes.push(interpolate(w.approvalNotice, { target: nameOf(model) }))
    if (r.notes?.persistedReverted) notes.push(interpolate(w.persistedReverted, { agent }))
    const canRetry = entry.value === 'ready'
    switch (r.state) {
      case 'applied': {
        if (!notes.length && age > OK_RESULT_MS) return null
        // 只换模型时，深度由 daemon 随快照带回（runtimeOptions）：标签读它，目标里没写深度也能带上。
        const landed = effort ?? (current.value.model === model ? current.value.effort : undefined)
        return { key: resultKey(r), kind: 'ok', text: interpolate(w.applied, { target: agentModelLabel(model, landed, modelLabels.value) }), notes, retry: false }
      }
      case 'partial':
        return { key: resultKey(r), kind: 'partial', text: interpolate(w.effortNotApplied, { target: nameOf(model) }), notes, retry: false }
      case 'unconfirmed':
        return { key: resultKey(r), kind: 'unconfirmed', text: w.unconfirmed, notes, retry: canRetry }
      case 'failed':
        return { key: resultKey(r), kind: 'fail', text: failedText(r.before ?? current.value, r.reason), notes, retry: canRetry }
    }
    return null
  })
  const result = computed(() => (pending.value || opts.hasQueuedMessages?.value ? null : resultLine.value))
  watch([() => opts.hasQueuedMessages?.value, resultLine], ([queued, line]) => {
    if (queued && line) dismiss()
  }, { immediate: true })

  function failedText(before: SwitchValues, code: string | undefined): string {
    const w = words.value
    const reason = switchReasonText(w, code, { agent: opts.agentName.value })
    return interpolate(w.failed, { current: agentModelLabel(before.model, before.effort, modelLabels.value), reason }).trim()
  }

  function retry() {
    const r = session.value.lastSwitch
    const line = result.value
    if (!line) return
    dismiss()
    if (r && r.state === 'unconfirmed') {
      void submit({ ...(r.target.model ? { model: r.target.model } : {}), ...(r.target.effort ? { effort: r.target.effort } : {}) })
    } else if (r && (r.reason === 'model_not_listed' || r.reason === 'effort_not_listed') && anchor.value) {
      void open(anchor.value)
    } else if (r) {
      void submit({ ...(r.target.model ? { model: r.target.model } : {}), ...(r.target.effort ? { effort: r.target.effort } : {}) })
    }
  }
  function dismiss() {
    rejected.value = null
    const r = session.value.lastSwitch
    if (r) rememberDismissed(session.value.id, resultKey(r))
  }

  return {
    words, entry, entryTitle, applying,
    popOpen, anchor, confirm, confirmTitle, confirmLines,
    shownModel, shownEffort, models, groups, modelLabels, efforts, effortFixed, effortPendingModel, blocked, optionsState, failText, reread,
    strip, result,
    open, chooseModel, chooseEffort, onConfirm, cancelConfirm, undo, retry, dismiss,
  }
}
