<script setup lang="ts">
// 「启动 / 继续 / 换主持」同一个弹框（牵线 J4）：选电脑、目录、智能体、模型、深度（按启动设定预填），
// 看清接手后会看到什么，然后「开始主持」。标题随情形变：先存下的叫「启动」、没人主持或已结束的叫「继续」、进行中的叫「换主持」。
// 预览由服务端给（它知道主持此刻是谁、有多少成员在跑）；确认时把预览里的情形与当时的主持带回去，别处先动过就如实报冲突。
// 点「开始」时预览还在重算：按钮先写「正在核对…」，预览回来后自动接着提交，不让这一下白点；预览回来发现不能启动就停下说明原因。
// 模型 / 思考深度这两项：换智能体就清回默认；这台电脑上不能选（预览或开始时被拒、或不在清单里）就丢回默认、照常预览，
// 并在字段下一行说「已改用默认」——只有用户自己解决不了的事（电脑离线、目录不存在…）才挡住按钮。
import { machineDispatchable } from '../../util/machinePurpose'
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { creationModelDefault, rejectedRunOption, type RejectedRunOption } from '../../util/runOptions'
import MachineSelect from '../MachineSelect.vue'
import AgentSelect from '../AgentSelect.vue'
import DirPicker from '../DirPicker.vue'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import EffortSlider from '../EffortSlider.vue'
import { useFleetStore } from '../../stores/fleet'
import { useRunOptionsStore } from '../../stores/runOptions'
import { effortBlockFor, effortByModel, effortChoicesForModel, modelOptionFor, type ModelOption } from '../../api/modelOptions'
import { parseModelEfforts } from '../../api/workflows'
import { planStart, startAction, type ActionHead, type StartMode, type StartPlan } from '../../api/actionDossier'
import { TaskApiError } from '../../api/tasks'
import { defaultsNotAppliedOf, defaultsNotAppliedText } from '../../api/actionDefaultsNotice'
import { toast } from '../../composables/useToast'
import { useQueuedSubmit } from '../../composables/useQueuedSubmit'
import { agoText } from '../../util/agoText'
import { actionErrorCode, actionErrorText } from '../../util/actionCodenameError'
import { startFailureText } from '../../util/actionStartFailure'
import { effortLevelName, fitEffort, modelDisplayName } from '../../util/modelLabel'
import { useModelLabels } from '../../composables/useModelLabels'
import { t, type MessageKey } from '../../i18n'

// avoidMachineId：上一次在这台电脑上没能启动，预填时先避开它（还有别的在线电脑的话）。
const props = defineProps<{ action: ActionHead; mode: StartMode; avoidMachineId?: string }>()
const emit = defineEmits<{ close: []; started: [sessionId: string, asked: boolean] }>()

const fleet = useFleetStore()
const dialog = ref<HTMLDialogElement>()
const machineId = ref('')
const workspace = ref('')
const agent = ref('')
const model = ref('')
const effort = ref('')
const keepPrevious = ref(false)
const askPrevious = ref(false)
const plan = ref<StartPlan | null>(null)
const planning = ref(false)
// 预览还没到手：防抖等待中或请求在途（打开弹框时、任何一项改动后都会进入）。
const checking = ref(false)
const busy = ref(false)
const errorText = ref('')
// 因为这台电脑上不能选、被丢回默认的原值：字段下方说一句，用户自己再选或换电脑 / 智能体就收掉。
const dropped = ref<Record<RejectedRunOption, string>>({ model: '', effort: '' })
const pickerOpen = ref(false)
// 每次打开弹框一把钥匙：重复点只起一个主持。预览变了 / 出过错之后重新确认就是新的一次，换一把（评审 M6）。
const key = ref(crypto.randomUUID())

const machine = computed(() => fleet.activeMachines.find((m) => m.id === machineId.value) ?? null)
// 这台电脑上报的这个智能体的能力：深度是不是按模型取，看 caps.perModelEfforts。
const agentCaps = computed(() => machine.value?.agents.find((a) => a.name === agent.value)?.caps)
const onlineMachines = computed(() => fleet.activeMachines.filter((m) => m.online && machineDispatchable(m) && m.agents.some((a) => a.installed !== false)))

const titleKey = computed(() => `actionCodename.startDialog.${props.mode}` as MessageKey)
const title = computed(() => t(titleKey.value, { name: props.action.codename }))

// 预填：启动设定里的那台电脑在线就用它，否则第一台在线的；智能体同理。
function prefill() {
  const l = props.action.launch ?? {}
  const online = onlineMachines.value
  const usable = online.filter((x) => x.id !== props.avoidMachineId)
  const m = usable.find((x) => x.id === l.machineId) ?? usable[0] ?? online.find((x) => x.id === l.machineId) ?? online[0]
  if (!m) return
  machineId.value = m.id
  workspace.value = (m.id === l.machineId && l.workspace) || m.workspace || ''
  const agents = m.agents.filter((a) => a.installed !== false)
  agent.value = (m.id === l.machineId && agents.find((a) => a.name === l.agent)?.name) || m.defaultAgent || agents[0]?.name || ''
  if (m.id === l.machineId && l.agent === agent.value) {
    model.value = l.model ?? ''
    effort.value = l.effort ?? ''
  }
}

// 预填在挂监听之前做完：预填改字段不会再排一次预览，打开弹框只发一次（挂载时由 onMounted 直接发）。
prefill()
checking.value = !!(machineId.value && workspace.value.trim() && agent.value)
let planTimer = 0
let planSeq = 0
// 预览回来后把不在新清单里的模型 / 深度归位：这是在整理预览结果，不是用户又改了一项，不该再触发一次预览。
// 计数而不是布尔：连着丢两项（先深度、后模型）时，第一次的收尾不能把第二次的屏蔽提前解开，否则会多发一次预览。
let normalizing = 0
async function refreshPlan() {
  if (!machineId.value || !workspace.value.trim() || !agent.value) {
    plan.value = null
    checking.value = false
    queue.cancel()
    return
  }
  const seq = ++planSeq
  planning.value = true
  try {
    // 预填 / 沿用下来的深度先按这台电脑、这个模型合法的档位归一化，再去预览：服务端对不合法的组合直接拒绝、不返回档位表。
    await normalizeEffortBeforePreview()
    if (seq !== planSeq) return
    const p = await planStart(props.action.id, {
      machineId: machineId.value, workspace: workspace.value.trim(), agent: agent.value,
      model: model.value || undefined, effort: effort.value || undefined, keepPrevious: keepPrevious.value,
    })
    if (seq !== planSeq) return
    plan.value = p
    errorText.value = ''
    // 清单里没有的模型与深度回到默认，并如实说一句。
    if (model.value && !modelList.value.includes(model.value)) dropOption('model')
    if (effort.value && !effortChoicesIn(p).includes(effort.value)) dropOption('effort')
  } catch (e) {
    if (seq !== planSeq) return
    // 服务端说这一项在这台电脑上不能选：丢回默认，用默认重新预览，别把按钮锁死在一条红字上。
    const field = rejectedRunOption(actionErrorCode(e))
    if (field === 'effort' && (await refitEffortFromServer(seq))) {
      if (seq !== planSeq) return
      errorText.value = ''
      await refreshPlan()
      return
    }
    if (field && dropOption(field)) {
      errorText.value = ''
      await refreshPlan()
      return
    }
    plan.value = null
    errorText.value = errorMessage(e)
  } finally {
    if (seq === planSeq) {
      planning.value = false
      checking.value = false
      queue.settle()
    }
  }
}
// 把某一项丢回「智能体默认」。这是在整理结果，不是用户又改了一项：不为它再排一次预览（需要重算的调用方自己直接重算）。
function dropOption(field: RejectedRunOption): boolean {
  const ref_ = field === 'model' ? model : effort
  if (!ref_.value) return false
  dropped.value[field] = ref_.value
  normalizing++
  ref_.value = ''
  void nextTick(() => { normalizing-- })
  return true
}
// OpenCode 的深度档位按模型取：预览之前拿这台电脑的各模型档位表（与新建浮卡同一来源）核对当前这一档，
// 落到新模型有的、不高于原档的最高一档，一档都落不下才丢回默认并说一句。表读不到（旧版本 / 读取失败）就原样去预览，由被拒后的重新落档兜底。
async function normalizeEffortBeforePreview() {
  if (!effortByModel(agentCaps.value) || !effort.value) return
  await loadRunModels()
  const row = modelOptionFor(runModels.value, machineId.value, agent.value)
  if (!row?.modelEfforts) return
  const legal = effortBlockFor(row, agentCaps.value) ? [] : effortChoicesForModel(row, [], model.value)
  if (legal.includes(effort.value)) return
  const fit = fitEffort(effort.value, legal)
  if (fit) setEffortQuietly(fit)
  else dropOption('effort')
}
// 预览因深度被拒（档位表在打开弹框之后变了，或事先没读到表）：不带深度要一份预览拿到这个模型的档位表，再按它落档。
// 返回 true = 深度已调整（落档或丢回默认），调用方照新组合重新预览；false = 没能调整，交回给通用的「丢回默认」。
async function refitEffortFromServer(seq: number): Promise<boolean> {
  if (!effortByModel(agentCaps.value) || !effort.value || !model.value) return false
  try {
    const probe = await planStart(props.action.id, {
      machineId: machineId.value, workspace: workspace.value.trim(), agent: agent.value, model: model.value, keepPrevious: keepPrevious.value,
    })
    if (seq !== planSeq) return false
    // 服务端刚给的表比本地缓存的新：写回缓存，之后（含下面这一次重新预览）的归一化都以它为准，不能再被打开弹框时读到的旧表降档。
    adoptServerEfforts(probe)
    const fit = fitEffort(effort.value, effortChoicesIn(probe))
    // 表里明明有这一档却仍被拒：落回原档只会再被拒一次，交给通用的丢回默认。
    if (!fit || fit === effort.value) return false
    setEffortQuietly(fit)
    return true
  } catch {
    return false
  }
}
// 用预览带回的各模型档位覆盖缓存里这台电脑 × 这一家那一行的表（缓存里没有这一行就没有可覆盖的旧表）。
function adoptServerEfforts(p: StartPlan) {
  const table = parseModelEfforts(p.modelEfforts)
  if (!table) return
  runModels.value = runModels.value.map((r) => (r.machineId === machineId.value && r.agent === agent.value ? { ...r, modelEfforts: { ...r.modelEfforts, ...table } } : r))
}
function setEffortQuietly(value: string) {
  if (effort.value === value) return
  normalizing++
  effort.value = value
  void nextTick(() => { normalizing-- })
}
// 这份预览下、当前所选模型能选的深度档位。OpenCode 没有整张清单（base 空），只认所选模型自己的表。
function effortChoicesIn(p: StartPlan | null | undefined): string[] {
  const base = effortByModel(agentCaps.value) ? [] : (p?.effortOptions ?? [])
  return effortChoicesForModel({ modelEfforts: parseModelEfforts(p?.modelEfforts) }, base, model.value)
}
function schedulePlan() {
  checking.value = true
  queue.cancel() // 点「开始」之后又改了东西：那一下点的是改之前的内容，别替用户提交
  window.clearTimeout(planTimer)
  planTimer = window.setTimeout(() => void refreshPlan(), 250)
}
watch([machineId, workspace, agent, model, effort, keepPrevious], () => {
  if (!normalizing) schedulePlan()
})
// 用户自己动了某一项：那一项上「已改用默认」的话就不再成立。
watch(model, () => { if (!normalizing) dropped.value.model = '' })
watch(effort, () => { if (!normalizing) dropped.value.effort = '' })
// 弹框打开时电脑清单还没到：到了再预填一次。
watch(onlineMachines, (list) => {
  if (!machineId.value && list.length) prefill()
})
// 换电脑：目录与智能体跟着该电脑重新给一个合理的默认。
watch(machineId, (id, old) => {
  if (!old) return
  const m = fleet.activeMachines.find((x) => x.id === id)
  if (!m) return
  workspace.value = m.workspace || ''
  const agents = m.agents.filter((a) => a.installed !== false)
  if (!agents.some((a) => a.name === agent.value)) agent.value = m.defaultAgent || agents[0]?.name || ''
  model.value = ''
  effort.value = ''
  dropped.value = { model: '', effort: '' }
})
// 换智能体：旧的模型 / 思考深度是按上一家的清单选的，到了这一家多半不能用，回到默认；预览照常按新的组合重算。
watch(agent, (_, old) => {
  if (!old) return
  model.value = ''
  effort.value = ''
  dropped.value = { model: '', effort: '' }
})

const modelList = computed<string[]>(() => (Array.isArray(plan.value?.modelOptions) ? (plan.value!.modelOptions as string[]) : []))
// OpenCode 的深度因模型而异：要不要更新云鸢取自可选项清单（预览里没有这一项），只在选了 OpenCode 时读一次。
const optionsStore = useRunOptionsStore()
const runModels = computed({ get: () => optionsStore.models, set: (rows: ModelOption[]) => { optionsStore.models = rows } })
function loadRunModels(): Promise<void> { return optionsStore.ensure() }
watch([agent, agentCaps], () => {
  if (effortByModel(agentCaps.value)) void loadRunModels()
}, { immediate: true })
const effortBlock = computed(() => effortBlockFor(modelOptionFor(runModels.value, machineId.value, agent.value), agentCaps.value))
const effortList = computed(() => (effortBlock.value ? [] : effortChoicesIn(plan.value)))
// 预览还没回来时照实画出预填的那一档（禁用），不画成空轨道；回来后只认这台电脑上报的清单。
const effortStops = computed(() => (plan.value ? effortList.value : effort.value ? [effort.value] : []))
// 按模型取档位的家：预览回来后没有档位 = 不提供深度选择，不画滑块。
const effortHidden = computed(() => !!plan.value && effortByModel(agentCaps.value) && (!!effortBlock.value || effortList.value.length === 0))
// 换了模型、原选的档位这个模型没有：落到新模型有的、不高于原档的最高一档，一档都落不下才丢回默认（预览随后照新组合重算）。
watch(model, () => {
  if (!effortByModel(agentCaps.value) || !plan.value || !effort.value || effortList.value.includes(effort.value)) return
  const fit = fitEffort(effort.value, effortList.value)
  if (fit) setEffortQuietly(fit)
  else dropOption('effort')
})
const { labelsFor } = useModelLabels()
const runModelLabels = computed(() => labelsFor(machineId.value, agent.value))
// 模型下拉：第一项是「智能体默认」；当前值还没出现在清单里（预览没回来 / 不在清单里）时照实多给一项，不让下拉框空着。
const modelSelectOptions = computed<KOption[]>(() => [
  { value: '', label: creationModelDefault(plan.value?.defaultModel, runModelLabels.value) },
  ...(model.value && !modelList.value.includes(model.value) ? [{ value: model.value, label: modelDisplayName(model.value, runModelLabels.value) }] : []),
  ...modelList.value.map((m) => ({ value: m, label: modelDisplayName(m, runModelLabels.value) })),
])

function errorMessage(e: unknown): string {
  // 起了会话却没起来：说清是哪台电脑、为什么（relay 只回码与机器名，话在这里按码查）。
  if (e instanceof TaskApiError && e.code === 'start_session_exited' && typeof e.extra.reason === 'string') {
    return startFailureText({ machine: typeof e.extra.machine === 'string' ? e.extra.machine : undefined, code: e.extra.reason })
  }
  return actionErrorText(e)
}
function warnText(w: string): string {
  const key = `actionCodename.startDialog.warn.${w}` as MessageKey
  const text = t(key)
  return text === key ? t('actionCodename.startDialog.warn.generic') : text
}

const blocked = computed(() => (plan.value?.warnings ?? []).some((w) => w.startsWith('start_blocked:')))
const canSubmit = computed(() => !!plan.value && !checking.value && !busy.value && !blocked.value)
// 按钮在核对中也能点（点了排队）；只有「没有预览又不在核对」（读不到 / 缺项）与正在提交时点不了。
// 预览重算期间点了「开始」：预览回来自动接着提交；回来发现不能启动就停下，把不能的原因摆出来。
const queue = useQueuedSubmit({
  checking: () => checking.value,
  ready: () => canSubmit.value,
  submit: () => submit(),
  blocked: () => {
    const stop = (plan.value?.warnings ?? []).filter((w) => w.startsWith('start_blocked:')).map(warnText)
    if (stop.length) errorText.value = stop.join(' ')
  },
})
const submitQueued = queue.queued
const submitDisabled = computed(() => busy.value || submitQueued.value || (!checking.value && !canSubmit.value))
const submitLabel = computed(() => {
  if (busy.value) return t('actionCodename.startDialog.submitting')
  if (checking.value || submitQueued.value) return t('actionCodename.startDialog.checking')
  return t('actionCodename.startDialog.submit')
})
function onSubmitClick() {
  if (busy.value) return
  queue.click()
}

const previousWhere = computed(() => {
  const p = plan.value?.previous
  return p ? [p.machine, p.agent].filter(Boolean).join(' · ') : ''
})
// 目标摘要只给人看一行：去掉 Markdown 标记，别把「## 」「- 」原样露出来。
const goalLine = computed(() => {
  const raw = plan.value?.pack.goal ?? ''
  const text = raw.replace(/(^|\s)#{1,6}\s+/g, ' ').replace(/(^|\s)[-*+]\s+/g, ' ').replace(/[`*_>]/g, '').replace(/\s+/g, ' ').trim()
  return text
})
const lastWhen = computed(() => (plan.value?.pack.lastLogAt ? agoText(plan.value.pack.lastLogAt) : ''))

async function submit() {
  if (!canSubmit.value || !plan.value) return
  busy.value = true
  errorText.value = ''
  try {
    const res = await startAction(props.action.id, {
      machineId: machineId.value, workspace: workspace.value.trim(), agent: agent.value,
      model: model.value || undefined, effort: effort.value || undefined,
      keepPrevious: keepPrevious.value, expectedMode: plan.value.mode, expectedMain: plan.value.previous?.sessionId,
      key: key.value, askPrevious: plan.value.mode === 'handover' && askPrevious.value && !!plan.value.previous?.running,
    })
    // 第一次启动时账号的新行动默认没套上：行动照常起来了，如实说现在按什么在跑、去哪里改。
    const notApplied = defaultsNotAppliedOf(res)
    if (notApplied) toast(defaultsNotAppliedText(notApplied), 15000)
    emit('started', res.sessionId ?? '', res.status === 'asked')
  } catch (e) {
    // 出过错再点就是新的一次确认：换钥匙，别拿同一把去重发（它推出的会话号可能已经被占了）。
    key.value = crypto.randomUUID()
    // 开始时才被告知这一项不能选：同样丢回默认、重新预览，用户再点一下开始就行。
    const field = rejectedRunOption(actionErrorCode(e))
    if (field && dropOption(field)) {
      errorText.value = ''
      busy.value = false
      await refreshPlan()
      return
    }
    errorText.value = errorMessage(e)
    // 别处先动过：预览已经不对了，重新读一遍。
    if (e instanceof TaskApiError && (e.code === 'handoff_conflict' || e.code === 'action_state_invalid')) {
      busy.value = false
      await refreshPlan()
      errorText.value = errorMessage(e)
      return
    }
  } finally {
    busy.value = false
  }
}

function onKeydown(ev: KeyboardEvent) {
  if (ev.key === 'Escape' && !busy.value && !pickerOpen.value) emit('close')
}
onMounted(() => {
  dialog.value?.showModal()
  dialog.value?.focus({ preventScroll: true })
  window.addEventListener('keydown', onKeydown)
  if (checking.value) void refreshPlan()
})
onBeforeUnmount(() => {
  window.removeEventListener('keydown', onKeydown)
  window.clearTimeout(planTimer)
})
</script>

<template>
  <Teleport to="body">
    <dialog ref="dialog" class="asd" tabindex="-1" aria-labelledby="asd-title" data-testid="action-start-dialog" :data-mode="mode" @cancel.prevent>
      <header class="asd-head">
        <h2 id="asd-title">{{ title }}</h2>
      </header>
      <div class="asd-body">
        <p v-if="!onlineMachines.length" class="asd-warn" data-testid="asd-no-machine">{{ t('actionCodename.startDialog.noMachine') }}</p>
        <div class="asd-grid">
          <label class="asd-f">
            <span>{{ t('actionCodename.startDialog.machine') }}</span>
            <MachineSelect v-model="machineId" data-testid="asd-machine" />
          </label>
          <label class="asd-f">
            <span>{{ t('actionCodename.startDialog.agent') }}</span>
            <AgentSelect v-model="agent" :machine-id="machineId" data-testid="asd-agent" />
          </label>
          <div class="asd-f asd-wide">
            <span>{{ t('actionCodename.startDialog.workspace') }}</span>
            <div class="asd-dir">
              <input v-model="workspace" type="text" spellcheck="false" :placeholder="t('actionCodename.startDialog.workspaceHint')" data-testid="asd-workspace" />
              <button type="button" class="asd-btn" :disabled="!machineId" @click="pickerOpen = true">…</button>
            </div>
          </div>
          <label class="asd-f">
            <span>{{ t('actionCodename.startDialog.model') }}</span>
            <KSelect v-model="model" :options="modelSelectOptions" :disabled="!modelList.length" testid="asd-model" />
            <small v-if="dropped.model" class="asd-fallback" data-testid="asd-model-fallback">{{ t('runOptions.fallback.model', { value: modelDisplayName(dropped.model, runModelLabels) }) }}</small>
          </label>
          <div class="asd-f">
            <p v-if="effortHidden && effortBlock === 'upgrade'" class="asd-faint" data-testid="asd-effort-upgrade">{{ t('newSession.effort.upgrade') }}</p>
            <EffortSlider v-else-if="!effortHidden" v-model="effort" :options="effortStops" :default-value="plan?.defaultEffort" :pending="!plan" :disabled="!plan" />
            <small v-if="dropped.effort" class="asd-fallback" data-testid="asd-effort-fallback">{{ t('runOptions.fallback.effort', { value: effortLevelName(dropped.effort) }) }}</small>
          </div>
        </div>
        <p v-if="plan && !modelList.length && agent" class="asd-faint" data-testid="asd-no-models">{{ t('actionCodename.startDialog.noModels') }}</p>

        <section v-if="plan" class="asd-see" data-testid="asd-see">
          <h3>{{ t('actionCodename.startDialog.willSee') }}</h3>
          <ul>
            <li v-if="goalLine" class="asd-goal">{{ goalLine }}</li>
            <li v-if="plan.pack.members">{{ t('actionCodename.startDialog.seeMembers', { n: plan.pack.members, running: plan.pack.running, waiting: plan.pack.waiting }) }}</li>
            <li v-else>{{ t('actionCodename.startDialog.seeMembersNone') }}</li>
            <li v-if="plan.pack.openTodos">{{ t('actionCodename.startDialog.seeTodos', { n: plan.pack.openTodos, user: plan.pack.userTodos }) }}</li>
            <li v-else>{{ t('actionCodename.startDialog.seeTodosNone') }}</li>
            <li v-if="plan.pack.heldNotices">{{ t('actionCodename.startDialog.seeNotices', { n: plan.pack.heldNotices }) }}</li>
            <li v-if="lastWhen">{{ t('actionCodename.startDialog.seeLast', { when: lastWhen }) }}</li>
          </ul>
        </section>

        <section v-if="plan?.previous && plan.mode === 'handover'" class="asd-prev" data-testid="asd-previous">
          <p>{{ t(keepPrevious ? 'actionCodename.startDialog.previousKeep' : 'actionCodename.startDialog.previous', { where: previousWhere || '—' }) }}</p>
          <label class="asd-check"><input v-model="keepPrevious" type="checkbox" />{{ t('actionCodename.startDialog.keepPrevious') }}</label>
          <label v-if="plan.previous.running" class="asd-check"><input v-model="askPrevious" type="checkbox" />{{ t('actionCodename.startDialog.askPrevious') }}</label>
        </section>

        <ul v-if="plan?.warnings?.length" class="asd-warns" role="status">
          <li v-for="w in plan.warnings" :key="w" :class="{ bad: w.startsWith('start_blocked:') }">{{ warnText(w) }}</li>
        </ul>
        <p v-if="plan" class="asd-faint">{{ t('actionCodename.startDialog.slots', { n: plan.concurrentSlotsRequired }) }}</p>
        <p v-if="errorText" class="asd-err" role="alert" data-testid="asd-error">{{ errorText }}</p>
      </div>
      <footer class="asd-foot">
        <button type="button" class="asd-btn" :disabled="busy" @click="emit('close')">{{ t('actionCodename.cancel') }}</button>
        <button type="button" class="asd-btn primary" :disabled="submitDisabled" :aria-busy="checking || submitQueued" data-testid="asd-submit" @click="onSubmitClick">
          {{ submitLabel }}
        </button>
      </footer>
      <DirPicker v-if="pickerOpen" :machine-id="machineId || null" :prefixes="machine?.workspaces" modal @select="(p: string) => { workspace = p; pickerOpen = false }" @close="pickerOpen = false" />
    </dialog>
  </Teleport>
</template>

<style scoped>
.asd {
  margin: auto; box-sizing: border-box; width: min(560px, calc(100vw - 24px)); max-height: calc(100dvh - 48px);
  padding: 0; border: 1px solid var(--line); border-radius: 14px; background: var(--paper); color: var(--ink);
  display: flex; flex-direction: column; overflow: hidden;
  /* 只在起点补帧（backwards）：用 both 会让弹框结束后仍挂着动画的 transform，它一旦成了「包含块」，
     里面 position: fixed 的目录选择器就不再相对视口，而是被裁进弹框这一小块里（选中按钮被切掉）。 */
  animation: asd-pop .26s cubic-bezier(.22, 1, .36, 1) backwards;
}
.asd:not([open]) { display: none; }
.asd:focus { outline: none; }
.asd-f :deep(select:focus-visible), .asd-f input:focus-visible { outline: 2px solid var(--azure-soft); outline-offset: 1px; }
.asd::backdrop { background: rgba(8, 12, 20, .5); animation: asd-fade .2s ease both; }
.asd-head { flex: none; padding: 18px 22px 12px; border-bottom: 1px solid var(--line-2); }
.asd-head h2 { margin: 0; font-size: 17px; font-weight: 600; }
.asd-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 16px 22px; }
.asd-grid { display: grid; grid-template-columns: 1fr 1fr; gap: 12px 14px; }
.asd-f { display: flex; flex-direction: column; gap: 5px; min-width: 0; font-size: 12px; color: var(--ink-2); }
.asd-wide { grid-column: 1 / -1; }
.asd-f input[type='text'], .asd-f :deep(select) {
  box-sizing: border-box; width: 100%; padding: 8px 9px; border: 1px solid var(--line); border-radius: 7px;
  background: var(--paper-2); color: var(--ink); font: inherit; font-size: 13px;
}
.asd-dir { display: flex; gap: 6px; }
.asd-dir input { flex: 1 1 auto; min-width: 0; }
.asd-see { margin-top: 16px; padding: 12px 14px; border: 1px solid var(--line-2); border-radius: 10px; background: var(--paper-2); }
.asd-see h3 { margin: 0 0 6px; font-size: 12px; font-weight: 600; color: var(--ink-2); }
.asd-see ul { margin: 0; padding: 0 0 0 16px; font-size: 13px; line-height: 1.75; color: var(--ink); }
.asd-goal { color: var(--ink-2); text-wrap: pretty; line-break: strict; list-style: none; margin-left: -16px; margin-bottom: 4px; }
.asd-prev { margin-top: 12px; padding: 10px 14px; border-radius: 10px; background: var(--azure-wash); font-size: 13px; }
.asd-prev p { margin: 0 0 6px; text-wrap: pretty; line-break: strict; }
.asd-check { display: flex; align-items: center; gap: 7px; margin-top: 4px; font-size: 13px; }
.asd-warns { margin: 12px 0 0; padding: 0; list-style: none; display: grid; gap: 6px; }
.asd-warns li { padding: 8px 12px; border-radius: 8px; background: var(--gold-wash); color: var(--gold-ink); font-size: 12.5px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.asd-warns li.bad { background: var(--verm-wash); color: var(--verm-ink); }
.asd-warn { margin: 0 0 12px; padding: 8px 12px; border-radius: 8px; background: var(--gold-wash); color: var(--gold-ink); font-size: 12.5px; }
.asd-fallback { color: var(--ink-faint); font-size: 12px; line-height: 1.5; text-wrap: pretty; line-break: strict; }
.asd-faint { margin: 10px 0 0; color: var(--ink-faint); font-size: 12px; text-wrap: pretty; line-break: strict; }
.asd-err { margin: 10px 0 0; color: var(--verm-ink); font-size: 12.5px; }
.asd-foot { flex: none; display: flex; justify-content: flex-end; gap: 8px; padding: 12px 22px 16px; border-top: 1px solid var(--line-2); }
.asd-btn { font: inherit; font-size: 13px; padding: 8px 14px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2); color: var(--ink); cursor: pointer; transition: border-color .18s, transform .18s; }
.asd-btn:hover:not(:disabled) { border-color: var(--azure); color: var(--azure); }
.asd-btn:active:not(:disabled) { transform: scale(.97); }
.asd-btn:disabled { opacity: .55; cursor: default; }
.asd-btn.primary { background: var(--azure); border-color: var(--azure); color: var(--on-accent); font-weight: 600; }
.asd-btn.primary:hover:not(:disabled) { background: var(--azure-strong); color: var(--on-accent); }
@keyframes asd-pop { from { opacity: 0; transform: translateY(8px) scale(.98); } to { opacity: 1; transform: none; } }
@keyframes asd-fade { from { opacity: 0; } to { opacity: 1; } }
@media (prefers-reduced-motion: reduce) { .asd, .asd::backdrop { animation: none; } }
</style>
