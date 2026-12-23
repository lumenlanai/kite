<script setup lang="ts">
// 唯一的「新建」：新建会话与新建行动合成这一个界面。
// 主体是「要做什么」输入框；项目、电脑、目录、智能体、模型 · 思考深度、审批方式都是它周边的小标签，
// 显示当前值，点开是同一种带搜索的小菜单（不出现下拉框和滑块），默认沿用上次。
//   · 不起代号 → 在选定的电脑和目录开一个会话（有人在看的终端会话）；选「终端」→ 开一个没有智能体的终端。
//   · 起代号 → 开一条有代号的行动，输入框里写的就是它的目标，主对话开工后收到的第一句。
// 起好之后由上层落到新会话 / 新行动；「重开领队」把原来的目标放进输入框（prefill）。
import { useTerminalDockStore } from '../stores/terminalDock'
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import ColdStartHint from './session/ColdStartHint.vue'
import { SURFACE, settingsTabVisible, surfaceComponent, surfaceCopy } from '@lumenlanai/kite-web/surface'
import { t, type MessageKey } from '../i18n'
import { containerApprovalHook, type ContainerConfirmation } from '@lumenlanai/kite-web/hooks'
import { containerErrorText } from '../api/containers'
import { useContainersStore } from '../stores/containers'
import { useAgentFactsStore } from '../stores/agentFacts'
import { useAgentKeyWords } from '../composables/useAgentKeyWords'
import { useModelLabels } from '../composables/useModelLabels'
import { useWebCapsStore } from '../stores/webCaps'
import { orderMachineAgents, useFleetStore } from '../stores/fleet'
import { startFailureHook, useUsageGate } from '@lumenlanai/kite-web/hooks'
import { machineDispatchable } from '../util/machinePurpose'
import { machinePermissionModes, isAgentPermissionMode } from '../util/agentPermissions'
import { sessionErrorText } from '../api/errors'
import { agentModelLabel, effortLevelName, fitEffort, groupedModelLabel, isLayeredGroups, modelDisplayName } from '../util/modelLabel'
import { keepPhrases } from '../util/keepPhrases'
import { rejectedRunOption, type RejectedRunOption } from '../util/runOptions'
import { sharedStartText } from '../util/startFailureShared'
import { installSectionLocation } from '../util/agentInstall'
import { openCodeNeedsManaged } from '../util/conversationMount'
import { useUiModeStore } from '../stores/uiMode'
import { useAgentCatalog } from '../composables/useAgentCatalog'
import { useRouter } from 'vue-router'
import { normalizeOS } from '../util/osCommands'
import { isPortableAbsoluteWorkspace, workspaceWithinPrefixes } from '../util/workspacePaths'
import { companionStartErrorText } from '../util/companionStartError'
import { actionErrorText } from '../util/actionCodenameError'
import { recentWorkspaces, rememberWorkspace } from '../stores/dir'
import { dshBlockOf, effortBlockFor, effortByModel, effortChoicesFor, effortChoicesForModel, modelOptionFor, type ModelOption } from '../api/modelOptions'
import { isOneShotAgent } from '../util/agentCapabilities'
import AgentKeyNote from './agentKey/AgentKeyNote.vue'
import ReadinessPanel from './agentReadiness/ReadinessPanel.vue'
import { useAgentReadinessStore } from '../stores/agentReadiness'
import { catalogDefaultEffort, catalogLabel, catalogToModelOption, readinessView } from '../util/agentReadiness'
import { DEEPSEEK_TOPUP_URL } from '../util/dsrLinks'
import { requestAgentInstall } from '../api/machine'
import type { DsrAction } from '../util/dsrFailure'
import AgentKeyStopNote from './agentKey/AgentKeyStopNote.vue'
import { lineKeyShown } from './agentKey/agentKeyRows'
import { useAgentKeyView } from '../composables/useAgentKeyView'
import { useAgentKeyStore } from '../stores/agentKey'
import type { MachineKeyActionName } from '../wire/events'
import { actionCapabilities, CAPABILITY } from '../api/workflows'
import { fetchMemoryFacts, type MemoryFactProject } from '../api/memory'
import { useDeliveriesStore } from '../stores/deliveries'
import { checkCodename, saveActionDraft, type CodenameCheck } from '../api/actionDossier'
import { getActionDefaults } from '../api/actionDefaults'
import { defaultsNotAppliedText } from '../api/actionDefaultsNotice'
import { effectiveCompanionEffort, effectiveCompanionModel, startCompanionAction, TaskApiError } from '../api/tasks'
import { useAttachments } from '../composables/useAttachments'
import { useMentionInput } from '../composables/useMentionInput'
import { useMentionMachines } from '../composables/useMentionMachines'
import { mentionOptionId, MENTION_LIST_ID, toWireText, type MentionRef } from './chat/mention/mentionText'
import { useDefaultTier } from '../composables/useDefaultTier'
import { useQueuedSubmit } from '../composables/useQueuedSubmit'
import { useSessionStarter, type StartSpec } from '../composables/useSessionStarter'
import { toast, toastSuccess } from '../composables/useToast'
import type { SessionError, ShellProfile } from '../wire/events'
import type { Machine } from '../wire/view'
import AnchoredPopover from './AnchoredPopover.vue'
import { useRunOptionsStore, runOptionsKey } from '../stores/runOptions'
import { runOptionsState, runOptionsFailText } from '../util/runOptionsState'
import ModelEffortPopover from './ModelEffortPopover.vue'
import AttachmentTray from './attachments/AttachmentTray.vue'
import MentionPopover from './chat/mention/MentionPopover.vue'
import DirPicker from './DirPicker.vue'

// prefill：「重开领队」把原来那场行动的目标带过来（并打开「起代号」），用户改一改就能再发。
// preferMachine：从设备页按某台电脑进来时，新建默认选这台电脑（盖过上次记住的）。
// initialMachineId / initialAgent：机器树里点某个智能体一键新建。
const props = defineProps<{ prefill?: string; preferMachine?: string; initialMachineId?: string | null; initialAgent?: string | null }>()
// started：开了一个会话；actionStarted：开了一条行动（sessionId 为空 = 行动先存下了、会话没起来）；draftSaved：只存下了草稿。
const emit = defineEmits<{
  started: [sessionId: string]
  actionStarted: [taskKey: string, sessionId: string]
  draftSaved: [taskKey: string]
  // 等了很久没有回音：请上层把对话列表带到眼前（并刷新一次），好看它是不是已经开出来了。
  showList: []
  // 点了小标签上的「需更新」：上层带去设备页的更新确认。
  updateMachine: [machineId: string]
  // 智能体菜单底部「群聊」：请上层打开建群弹框（群聊和终端放在一起，都不是开一个智能体会话）。
  createGroup: []
}>()

const fleet = useFleetStore()
const ent = useUsageGate()
const deliveries = useDeliveriesStore()
const { machines } = storeToRefs(fleet)
let unmounted = false

// ── 电脑 ─────────────────────────────────────────────────────────────────────
// 点开的未装智能体的安装引导（装法随它的厂商）。
const guideVendor = ref<string | null>(null)
const termKind = ref<'agent' | 'shell'>('agent')
const isShell = computed(() => termKind.value === 'shell')
// 开智能体会话只列能派活的（没有用途设了「不派活」的），终端不受用途限制；离线的照列、标出来、不能选。
const machineList = computed<Machine[]>(() =>
  machines.value
    .filter((m) => isShell.value || machineDispatchable(m))
    .sort((a, b) => Number(b.online) - Number(a.online)),
)
const hasOnline = computed(() => machineList.value.some((m) => m.online))

// ── 云电脑（relay 说有开关机能力时）：关着、正在开的云电脑也列在下拉里，点开始时自动开机 ──
const ctrCaps = useWebCapsStore()
const ctrStore = useContainersStore()
const ctrOf = (m: Machine | null | undefined) => (ctrCaps.containerPower && m?.containerId ? ctrStore.get(m.containerId) : undefined)
const cloudWake = (m: Machine | null | undefined) => ['stopped', 'start_failed', 'starting'].includes(ctrOf(m)?.state ?? '')
// 在这类云电脑里开会话用哪一家：按云电脑自己的智能体在能力表里找那一行，取它的 sessionAgent；表里没有就是没有（不开会话）。
const ctrSessionAgentOf = (ctrAgent: string | undefined): string => (ctrAgent ? ctrCaps.containerAgents.find((cap) => cap.agent === ctrAgent)?.sessionAgent ?? '' : '')
const cloudSub = (m: Machine): string => (ctrOf(m)?.state === 'starting' ? t('nwc.ctrStarting') : t('nwc.ctrOff'))
const machineName = (m: Machine) => m.displayName || m.hostname || m.id

const LAST_KEY = 'kite.newwork.last'
function readLast(): { machineId?: string; agent?: string } {
  try {
    return JSON.parse(localStorage.getItem(LAST_KEY) || '{}') as { machineId?: string; agent?: string }
  } catch {
    return {}
  }
}
function writeLast() {
  try {
    localStorage.setItem(LAST_KEY, JSON.stringify({ machineId: machineId.value, agent: agent.value }))
  } catch {
    // 无痕窗口 / 存储被禁：下次再选一遍即可。
  }
}

const machineId = ref('')
const agent = ref('')
const dir = ref('')
const userEditedDir = ref(false)
const shellProfile = ref<ShellProfile>('cmd')
const currentMachine = computed(() => machines.value.find((m) => m.id === machineId.value) ?? null)
const curCtr = computed(() => ctrOf(currentMachine.value))
// 当前选的是一台关着（或正在开机）的云电脑：能点开始，开始时由云鸢先把它开起来。
const curCloudOff = computed(() => !isShell.value && cloudWake(currentMachine.value))
// 这类云电脑没有可用的会话智能体（能力表里找不到）：不开会话，弹一句浮层，不占位。
const ctrAgentMissing = computed(() => curCloudOff.value && !!curCtr.value?.agent && !ctrSessionAgentOf(curCtr.value.agent))
watch(ctrAgentMissing, (missing) => {
  if (missing) toast(t('nwc.ctrAgentUnavailable'), 6000, 'info')
}, { immediate: true })
const isWindowsMachine = computed(() => normalizeOS(currentMachine.value?.os) === 'windows')
const allowedPrefixes = computed(() => currentMachine.value?.workspaces ?? [])
const sharedDirectorySelection = computed(() => currentMachine.value?.owned === false && allowedPrefixes.value.length > 0)

// 云鸢替用户安装的进度在「支持全集」那一份里（按名字对上）。
const supportedByName = (name: string) => currentMachine.value?.supportedAgents?.find((x) => x.name === name)
function agentInstalling(name: string): boolean {
  const x = supportedByName(name)
  return x?.install === 'installing' || x?.install === 'requested' || x?.installState === 'preparing' || x?.installState === 'repairing'
}
function agentInstallFailed(name: string): boolean {
  const x = supportedByName(name)
  return x?.install === 'failed' || x?.installState === 'failed'
}

// 列全部上报的智能体；未装的可点开安装引导，不能选。installed 缺省按 true（老 daemon 不报该字段时不误置灰）。
const agentItems = computed(() => {
  const listed = currentMachine.value ? orderMachineAgents(currentMachine.value) : []
  // 关着的云电脑没有上报的智能体：按这台云电脑自己的那一个列。
  const ctrAgentName = ctrSessionAgentOf(curCtr.value?.agent)
  const rows = !listed.length && curCloudOff.value && ctrAgentName ? [{ name: ctrAgentName, vendor: curCtr.value!.agent, installed: true }] : listed
  return rows.map((a) => ({
    name: a.name,
    // 自己添加的智能体显示用户起的名字，不显示内部编号。
    display: (a as { custom?: { display: string } }).custom?.display || a.name,
    vendor: a.vendor,
    installed: a.installed !== false,
    // 云鸢正在替用户装这一家：列表里如实说「正在安装」，装好后同一行随快照变成可选。
    installing: a.installed === false && agentInstalling(a.name),
    installFailed: a.installed === false && agentInstallFailed(a.name),
    isDefault: !!currentMachine.value?.defaultAgent && a.name === currentMachine.value.defaultAgent,
  }))
})
const selectedInstalled = computed(() => agentItems.value.find((a) => a.name === agent.value)?.installed ?? false)
// 有的智能体一次只做一件事：任务文本是启动参数，必须随启动一起送进去，做完给出结果就结束。
// 是不是这种形态只由 relay 判（supportedAgents[].oneShot），这里不留任何自己的名单；relay 没说就按普通对话。
const selectedOneShot = computed(() => {
  if (isShell.value) return false
  return isOneShotAgent(currentMachine.value, agent.value)
})

function resetForMachine(m: Machine | null, keepAgent = '') {
  shellProfile.value = 'cmd'
  const ordered = m ? orderMachineAgents(m) : []
  const ctrAgent = ctrOf(m)?.agent
  const installed = ordered.filter((a) => a.installed !== false)
  const wanted = keepAgent && installed.some((a) => a.name === keepAgent) ? keepAgent : ''
  const def = m?.defaultAgent && installed.some((a) => a.name === m.defaultAgent) ? m.defaultAgent : ''
  // 关着的云电脑没有上报的智能体：就用这台云电脑自己的那一个。
  const own = !ordered.length && cloudWake(m) ? ctrSessionAgentOf(ctrAgent) : ''
  agent.value = wanted || def || installed[0]?.name || ordered[0]?.name || own
  guideVendor.value = null
  // 目录：优先该机上一次成功创建所用目录（浏览器本地、按机隔离），再回落机器上报默认 / 允许范围的第一个前缀。
  // 用户手改过的目录不被覆盖（共享机例外：不在范围内就换掉）。
  if (!userEditedDir.value || (m?.owned === false && !workspaceWithinPrefixes(dir.value, m.workspaces ?? []))) {
    const choices = [...(m ? recentWorkspaces(m.id) : []), m?.workspace, ...(m?.workspaces ?? [])]
    dir.value = choices.find((p) => !!p && isPortableAbsoluteWorkspace(p) && workspaceWithinPrefixes(p, m?.workspaces ?? [])) || ''
  }
}
function pickMachine(id: string) {
  const m = machines.value.find((x) => x.id === id) ?? null
  machineId.value = id
  resetForMachine(m)
}

// ── 项目：账号记住的「这个项目在哪台电脑哪个目录」，选了就把电脑与目录一起带上 ─────────────────────
const facts = ref<MemoryFactProject[]>([])
const factsFailed = ref(false)
const projectId = ref('')
const project = computed(() => facts.value.find((p) => p.id === projectId.value) ?? null)
const projectPlaces = (p: MemoryFactProject) => p.workspaces.filter((w) => !w.stale)
// 项目菜单里一个都列不出来时说一句原因：读取失败，或者账号里还没有项目（没有可用目录的项目不列）。搜索没命中不算空。
const projectsEmptyText = computed(() => {
  if (facts.value.some((p) => projectPlaces(p).length)) return ''
  return factsFailed.value ? t('nwc.projectsLoadFailed') : t('nwc.noProjectYet')
})
function pickProject(id: string) {
  projectId.value = id
  const p = facts.value.find((x) => x.id === id)
  const place = p ? projectPlaces(p).find((w) => machines.value.some((m) => m.id === w.machineId && m.online && (isShell.value || machineDispatchable(m)))) : undefined
  if (!place) return
  userEditedDir.value = false
  pickMachine(place.machineId)
  dir.value = place.path
  userEditedDir.value = true
}

// ── 初始值 ────────────────────────────────────────────────────────────────────
function initialMachine(): Machine | null {
  const listed = (id?: string | null) => (id ? machineList.value.find((m) => m.id === id) : undefined)
  // 点名的、上次用过的、当前选中的电脑：小标签就写它，哪怕它此刻离线（升级中、刚掉线）——
  // 离线由 taskHint 如实说，不悄悄换成别的电脑；都没有可选时才落到第一台在线的。
  return (
    listed(props.initialMachineId) ??
    listed(props.preferMachine) ??
    listed(readLast().machineId) ??
    listed(fleet.selectedMachine) ??
    machineList.value.find((m) => m.online) ??
    null
  )
}
function applyInitial() {
  const m = initialMachine()
  if (!m) return false
  machineId.value = m.id
  resetForMachine(m, props.initialAgent || readLast().agent || '')
  return true
}
if (!applyInitial()) {
  // 机群快照还没到：到了再选一次（只选一次，之后用户说了算）。
  const stop = watch(machineList, () => {
    if (!machineId.value && applyInitial()) stop()
  })
}
// 当前这台电脑掉线 / 被收走：不替用户悄悄换，只是不让点「开始」（formOk 里看 online）。
// 组件开着时上层又点名了另一台（设备筛选换了、机器树里点了别的电脑的智能体）：小标签与随后开出的会话都跟着换。
function adoptRequested(id: string | null | undefined, keepAgent = '') {
  const m = id ? machineList.value.find((x) => x.id === id) : undefined
  if (!m || m.id === machineId.value) return
  machineId.value = m.id
  resetForMachine(m, keepAgent)
}
watch(() => [props.initialMachineId, props.initialAgent] as const, ([id, agentName]) => adoptRequested(id, agentName || ''))
watch(() => props.preferMachine, (id) => adoptRequested(id))

watch(machineId, () => {
  // 换了电脑，上一台上的模型 / 深度就不作数了。
  model.value = ''
  effort.value = ''
})
// 终端里选了「不派活」的电脑再切回智能体会话：小标签仍是那台，不悄悄换；它不能开智能体会话，
// 由 taskHint 说清并不让点「开始」，用户自己换。
const machineNoAgent = computed(() => !isShell.value && !!currentMachine.value && !machineDispatchable(currentMachine.value))

// ── 要做什么 + 附件 ─────────────────────────────────────────────────────────────
const text = ref(props.prefill ?? '')
const attachments = useAttachments()
const fileInput = ref<HTMLInputElement | null>(null)
const canAttach = computed(() => !isShell.value && !selectedOneShot.value)

// ── 模型 · 思考深度（选项只来自服务端按「电脑 × 智能体」给的清单）──────────────────────────
const optionsStore = useRunOptionsStore()
const modelOptions = computed(() => optionsStore.models)
const effortOptions = computed(() => optionsStore.efforts)
const capabilities = ref<string[]>([])
const optionsReady = ref(false)
const model = ref('')
const effort = ref('')
// DeepSeek 的模型与深度只认就绪检查给的清单（整份替换，不和别处读到的合并），显示名也用它给的 label。
const readinessStore = useAgentReadinessStore()
const agentFacts = useAgentFactsStore()
const curAgent = computed(() => agentFacts.of(machineId.value, agent.value))
// 这一家在这台电脑上有就绪检查（后台上报 readiness）：只认能力，不认名字。
const readinessCapable = computed(() => !isShell.value && curAgent.value.info?.readiness === true)
// 关着的云电脑没有在线的电脑端可查就绪：开机时 relay 会把关，这里不查也不拦。
const readiness = computed(() => (readinessCapable.value && !curCloudOff.value ? readinessStore.of(machineId.value, agent.value) : null))
const readinessChecking = computed(() => readinessCapable.value && !curCloudOff.value && readinessStore.isChecking(machineId.value, agent.value))
const readinessGate = computed(() => readinessView(readiness.value))
const catalog = computed(() => readiness.value?.catalog ?? null)
// 就绪面板已经在说缺什么（有失败项）时，原来的密钥提示行不再重复说；其余情况（含结果说就绪而密钥状态说开不了）原来的行与门照旧，取更严的那个。
const panelSpeaks = computed(() => readinessGate.value.gaps.some((g) => g.state === 'failed'))
const modelRows = computed<ModelOption[]>(() => {
  const c = catalog.value
  if (!readinessCapable.value || !c) return modelOptions.value
  return [...modelOptions.value.filter((o) => !(o.machineId === machineId.value && o.agent === agent.value)), catalogToModelOption(machineId.value, agent.value, c, modelOptionFor(modelOptions.value, machineId.value, agent.value)?.modelGroups)]
})
const modelLabelsStore = useModelLabels()
const modelLabels = computed<Record<string, string>>(() => ({
  ...modelLabelsStore.labelsFor(machineId.value, agent.value),
  ...Object.fromEntries((catalog.value?.models ?? []).map((m) => [m.id, m.label])),
}))
const modelRow = computed(() => {
  const row = isShell.value ? null : modelOptionFor(modelRows.value, machineId.value, agent.value)
  return row && row.supported ? row : null
})
const modelChoices = computed(() => modelRow.value?.models ?? [])
// 按厂商分好的清单（OpenCode / DeepSeek）：两个以上厂商时浮卡分两层，芯片写「厂商 · 模型」；只有一个厂商或没有就平铺。
const modelGroups = computed(() => modelRow.value?.modelGroups)
// 深度选择为什么不能用（只有按模型取档位的家会有）：云鸢要更新 / 这台电脑上它本来就不开放。
// 这台电脑上报的这个智能体的能力：深度是不是按模型取、默认审批是不是免逐条，都看它。
const agentCaps = computed(() => (isShell.value ? undefined : currentMachine.value?.agents?.find((a) => a.name === agent.value)?.caps))
const effortBlock = computed(() => (isShell.value ? null : effortBlockFor(modelOptionFor(modelRows.value, machineId.value, agent.value), agentCaps.value)))
// 这一家整张清单；选了有自己档位表的模型就用它自己的。OpenCode 没有整张清单：没选模型或这个模型没有档位就是空。
const agentEffortChoices = computed(() => (isShell.value ? [] : effortChoicesFor(effortOptions.value, machineId.value, agent.value, agentCaps.value)))
const effortChoices = computed(() => (isShell.value || effortBlock.value ? [] : effortChoicesForModel(modelRow.value, agentEffortChoices.value, model.value)))
// 按模型取档位的家，清单读回来之后档位为空 = 不提供深度选择：不画滑块，更新提示以外也不说多余的话。
const effortHidden = computed(() => optionsReady.value && !isShell.value && effortByModel(agentCaps.value) && (!!effortBlock.value || effortChoices.value.length === 0))
const effortHiddenNote = computed(() => (effortBlock.value === 'upgrade' ? t('newSession.effort.upgrade') : ''))
const optionsKey = computed(() => runOptionsKey(machineId.value, agent.value))
const optionsState = computed(() => runOptionsState(optionsStore.state, modelRow.value, optionsStore.refreshing.has(optionsKey.value), optionsStore.readErrors.get(optionsKey.value)))
const optionsFailText = computed(() => runOptionsFailText(optionsStore.readErrors.get(optionsKey.value) ?? modelRow.value?.reason, agent.value))
const effortNote = computed(() => (optionsState.value !== 'ready' || effortChoices.value.length ? '' : agentEffortChoices.value.length ? t('newSession.effort.modelFixed') : t('newSession.effort.none')))
const effortRow = computed(() => effortOptions.value.find((o) => o.machineId === machineId.value && o.agent === agent.value))
const companionEffortSupported = computed(() => capabilities.value.includes(CAPABILITY.taskEffort))
const companionModelSupported = computed(() => capabilities.value.includes(CAPABILITY.taskModel))

// 因为这台电脑上不能选、被丢回默认的原值：说一句「已改用默认」；用户自己再选就收掉，换电脑 / 智能体后不再显示。
const droppedRaw = ref<Record<RejectedRunOption, string>>({ model: '', effort: '' })
const droppedAt = ref('')
const droppedAgent = ref('')
const dropped = computed(() => (droppedAt.value === `${machineId.value}/${agent.value}` ? droppedRaw.value : { model: '', effort: '' }))
let dropping = 0 // 计数：连着丢两项时，第一次的收尾不能把第二次的屏蔽提前解开
function dropOption(field: RejectedRunOption): boolean {
  const target = field === 'model' ? model : effort
  if (!target.value) return false
  droppedRaw.value[field] = target.value
  droppedAt.value = `${machineId.value}/${agent.value}`
  droppedAgent.value = agent.value
  dropping++
  target.value = ''
  void nextTick(() => { dropping-- })
  return true
}
watch(() => modelChoices.value.join('\n'), () => {
  if (model.value && !modelChoices.value.includes(model.value)) dropOption('model')
})
watch(() => effortChoices.value.join('\n'), () => {
  if (!optionsReady.value || !effort.value || effortChoices.value.includes(effort.value)) return
  // 同一家换了模型、档位表变了：落到新模型有的、不高于原档的最高一档；没有可落的才丢回默认。
  const fit = fitEffort(effort.value, effortChoices.value)
  if (fit) effort.value = fit
  else dropOption('effort')
})
watch(model, () => { if (!dropping) droppedRaw.value.model = '' })
watch(effort, () => { if (!dropping) droppedRaw.value.effort = '' })
// DeepSeek：目录读回来后预选它给的默认深度（DSH 真机为 high），不让滑块停在「默认」。
// 只在深度还空着时补；用户之后自己拖回「默认」不会被改回（目录、模型与档位清单没变就不会再触发）。
watch([catalog, model, readinessCapable, () => effortChoices.value.join('\n')], () => {
  if (!readinessCapable.value || effort.value || dropping) return
  const preset = catalogDefaultEffort(catalog.value, model.value)
  if (preset && effortChoices.value.includes(preset)) effort.value = preset
}, { immediate: true })
// 换智能体：深度回到这个智能体自己的默认（没有就空），审批方式回到「默认」。
watch(agent, () => {
  model.value = ''
  effort.value = ''
  approval.value = 'default'
})
const dropNote = computed(() => {
  if (dropped.value.model) return t('runOptions.fallback.model', { value: modelDisplayName(dropped.value.model, modelLabels.value) })
  if (dropped.value.effort) return t('newSession.effort.reset', { agent: droppedAgent.value, value: effortLevelName(dropped.value.effort) })
  return ''
})
// DeepSeek 此刻用不了模型选择（没配密钥 / 这台电脑上的云鸢要更新）：说一句原因，口径同机器设置里那一行。
const dshBlock = computed(() => (isShell.value || !readinessCapable.value || panelSpeaks.value ? null : dshBlockOf(modelOptionFor(modelOptions.value, machineId.value, agent.value))))
const dshBlockNote = computed(() => (dshBlock.value === 'dsh_key_missing' ? t('fleet.scope.status.keyMissing') : dshBlock.value === 'dsh_update_required' ? t('fleet.scope.status.updateRequired') : ''))
// DeepSeek 的密钥状态（relay 下发的 agentKey）：这台电脑现在开不了 DeepSeek 时，在发送区上方说原因并给对应入口，同时拦住「开始」；
// 开得了就什么都不说。relay 没给这一行（旧快照）就既不说也不拦，起不起得来由 relay 在启动时把关。
const agentKeyStore = useAgentKeyStore()
const keyRow = computed(() => {
  if (isShell.value || curCloudOff.value) return null
  const row = curAgent.value.row
  return row?.keySupport ? row : null
})
const keyWords = useAgentKeyWords(() => agent.value)
const keyView = useAgentKeyView(() => keyRow.value, () => machineId.value)
const keyLineShown = computed(() => !!keyView.view.value && lineKeyShown(keyView.view.value))
const keyGateOk = computed(() => (!keyView.view.value || keyView.view.value.canStart) && !cloudKeyMissing.value)
// 关着的自带密钥云电脑：电脑离线说不出密钥状态，直接看账号里有没有可用的 DeepSeek 密钥；没有就先填，开始禁用。
const cloudKeyRow = computed(() => (curCloudOff.value && curCtr.value?.channel === 'byok' && curAgent.value.row?.keySupport ? curAgent.value.row : null))
const cloudKeyMissing = computed(() => ['A0', 'A2'].includes(cloudKeyRow.value?.keySupport?.agentKey?.account.state ?? ''))
const onCloudKey = () => agentKeyStore.handle('setup', { agent: agent.value, machineId: machineId.value, support: cloudKeyRow.value?.keySupport })

// 首次用这种开法要先确认费用：报价卡内嵌在发起处，确认后才能开始。
const containerApproval = containerApprovalHook()
const ctrQuote = ref<ContainerConfirmation | null>(null)
const ctrQuoteBusy = ref(false)
const ctrQuoteErr = ref('')
let ctrQuoteSeq = 0
watch(() => (curCloudOff.value ? curCtr.value?.channel : ''), async (channel) => {
  const mine = ++ctrQuoteSeq
  ctrQuote.value = null
  ctrQuoteErr.value = ''
  if (channel !== 'platform' && channel !== 'byok') return
  try {
    const q = await containerApproval?.preview(channel)
    if (mine === ctrQuoteSeq) ctrQuote.value = q ?? null
  } catch {
    // 查不到就不拦：开机时 relay 仍会把关，需要确认时会回报价。
  }
}, { immediate: true })
async function confirmCtrQuote() {
  const pending = ctrQuote.value
  if (!pending || ctrQuoteBusy.value) return
  ctrQuoteBusy.value = true
  ctrQuoteErr.value = ''
  try {
    await pending.confirm()
    ctrQuote.value = null
  } catch (e) {
    ctrQuoteErr.value = containerErrorText(e)
  } finally {
    ctrQuoteBusy.value = false
  }
}
const ctrPriceLine = computed(() => (curCloudOff.value && !ctrQuote.value && containerApproval ? containerApproval.hint() : ''))
const sendLabel = computed(() => (starter.busy.value || inlineTerminal.value?.phase === 'connecting' ? t('newTerm.opening') : curCloudOff.value ? t('nwc.ctrStart') : isShell.value && !textTrim.value ? t('nwc.start') : t('nwc.send')))
function onKeyAction(kind: MachineKeyActionName) {
  if (kind === 'update') {
    emit('updateMachine', machineId.value)
    return
  }
  agentKeyStore.handle(kind, { agent: agent.value, machineId: machineId.value, support: keyRow.value?.keySupport })
}
// 选中 DeepSeek（或换了电脑）时读一次就绪检查；结果没过期就不再问，不轮询。
watch([machineId, agent, readinessCapable], ([mid, name, capable]) => {
  if (capable && mid && name && !curCloudOff.value) void readinessStore.ensure(mid, name)
}, { immediate: true })
// 一份结果都没有时先等检查；超过 5 秒就不再挡着发送，检查照常继续。换了电脑或智能体重新计时。
const READINESS_WAIT_MS = 5000
const readinessWaiting = computed(() => readinessChecking.value && !readiness.value)
const readinessSlow = ref(false)
let readinessTimer: ReturnType<typeof setTimeout> | undefined
watch([machineId, agent, readinessWaiting], ([, , waiting]) => {
  clearTimeout(readinessTimer)
  readinessSlow.value = false
  if (waiting) readinessTimer = setTimeout(() => { readinessSlow.value = true }, READINESS_WAIT_MS)
}, { immediate: true })
onBeforeUnmount(() => clearTimeout(readinessTimer))
const readinessHolds = computed(() => readinessWaiting.value && !readinessSlow.value)
const recheckReadiness = () => (machineId.value && agent.value ? readinessStore.check(machineId.value, agent.value) : Promise.resolve(null))
async function onReadinessAction(a: DsrAction) {
  const mid = machineId.value
  if (a === 'topup') window.open(DEEPSEEK_TOPUP_URL, '_blank', 'noopener,noreferrer')
  else if (a === 'update_machine') emit('updateMachine', mid)
  else if (a === 'fill_key' || a === 'replace_key') {
    // 填写 / 更换完成后重查，面板才会翻成就绪；中途取消也只是多查一次。
    await Promise.resolve(agentKeyStore.handle(a === 'fill_key' ? 'setup' : 'replace', { agent: agent.value, machineId: mid, support: keyRow.value?.keySupport })).catch(() => undefined)
    await recheckReadiness()
  } else if (a === 'manage_keytail') {
    await Promise.resolve(agentKeyStore.handle('manage_keytail', { agent: agent.value, machineId: mid, support: keyRow.value?.keySupport })).catch(() => undefined)
  } else if (a === 'install_runtime') {
    await requestAgentInstall(mid, agent.value).catch(() => undefined)
    await recheckReadiness()
  } else if (a === 'assign_key') await Promise.resolve(surfaceCopy(SURFACE.dsrCopy, 'key_not_assigned')?.target?.()).then((to) => (to ? router.push(to) : undefined)).catch(() => undefined)
  else if (a === 'recheck') await recheckReadiness()
}
const hasImages = computed(() => attachments.items.value.some((x) => x.mime.startsWith('image/')))
// 打开新建时请 relay 现问一次密钥保管应用，门口的判断才不会拿着旧答案。
onMounted(() => void agentKeyStore.refreshSupport())
// 团队版：就绪结果的默认选择带「为什么是它」（reason）；没选模型时「默认」行与芯片都写出实际用的模型。
const teamDefault = computed(() => {
  const d = catalog.value?.default as { model: string; effort: string; reason?: string } | undefined
  return d?.reason && d.model ? d : null
})
// 团队工作空间的就绪结果里「余额」一项是不适用（团队密钥由管理员管）：只有它会这样。
const teamWorkspace = computed(() => !!readiness.value?.items.some((i) => (i.state as string) === 'not_applicable'))
const teamDefaultName = computed(() => (teamDefault.value ? catalogLabel(catalog.value, teamDefault.value.model) : ''))
const defaultRowText = computed(() => (teamDefault.value ? t('team.pick.default', { model: teamDefaultName.value }) : ''))
const defaultRowNote = computed(() => (teamDefault.value && teamDefault.value.reason !== 'default' ? t('team.pick.defaultFallback') : ''))
const modelText = computed(() => {
  if (model.value && teamWorkspace.value && catalog.value) return [catalogLabel(catalog.value, model.value), effortLevelName(effort.value)].filter(Boolean).join(' · ')
  if (model.value) return isLayeredGroups(modelGroups.value) ? [groupedModelLabel(model.value, modelLabels.value), effortLevelName(effort.value)].filter(Boolean).join(' · ') : catalog.value ? [catalogLabel(catalog.value, model.value), effortLevelName(effort.value)].filter(Boolean).join(' · ') : agentModelLabel(model.value, effort.value)
  if (teamDefault.value) return [t('team.pick.chipDefault'), teamDefaultName.value, effortLevelName(effort.value || teamDefault.value.effort)].filter(Boolean).join(' · ')
  if (teamWorkspace.value && !catalog.value?.models.length) return t('team.pick.none')
  return [t('nwc.modelDefault'), effortLevelName(effort.value)].filter(Boolean).join(' · ')
})

async function loadOptions() {
  const [, caps] = await Promise.all([
    optionsStore.ensure(),
    actionCapabilities().catch(() => [] as string[]),
  ])
  if (unmounted) return
  capabilities.value = caps
  await nextTick() // 让上面的清单监听先把不在清单里的值归位，再放行排着队的那一下
  if (unmounted) return
  if (model.value && modelRow.value && !modelChoices.value.includes(model.value)) dropOption('model')
  if (effort.value && !effortChoices.value.includes(effort.value)) dropOption('effort')
  optionsReady.value = true
  settleQueue()
}

// 账号的默认档（设置 · 派活分档）：打开时把默认档里的智能体、模型、思考深度悄悄填好，之后照样可以改。
// 团队版没有这项设置，不读也不套。
if (settingsTabVisible('dispatchPolicy')) useDefaultTier(
  () => machineId.value,
  (values) => {
    if (!agentItems.value.some((a) => a.name === values.agent && a.installed)) return
    agent.value = values.agent
    guideVendor.value = null
    void nextTick(() => {
      model.value = values.model
      effort.value = values.effort
      void nextTick(() => {
        if (!optionsReady.value) return
        if (modelRow.value && model.value && !modelChoices.value.includes(model.value)) dropOption('model')
        if (effortChoices.value.length && effort.value && !effortChoices.value.includes(effort.value)) dropOption('effort')
      })
    })
  },
)

// ── 审批方式（智能体遇到要批准的操作时怎么办）；起代号时由行动自己的审批方式管 ──────────────────────
const approval = ref('default')
const approvals = computed(() => (agent.value && !isShell.value ? machinePermissionModes(currentMachine.value?.agents, agent.value) ?? [] : []))
// 菜单里的选项文字：这台电脑上报了「能接收存好的密钥的档」时，不在其中的选项后面加「· 不能接收存好的密钥」（只加后缀，不加行、不加提示条）。
// 「默认」按它实际落到的档判断：这台电脑给该智能体设了默认档就看那一档，没设就看 default。
const approvalItems = computed(() => {
  const caps = currentMachine.value?.agents?.find((a) => a.name === agent.value)?.caps
  const receivable = caps?.secretDelivery && Array.isArray(caps.secretModes) ? caps.secretModes : null
  if (!receivable) return approvals.value
  const configured = currentMachine.value?.agentPermissions?.[agent.value]
  return approvals.value.map((m) => {
    const effective = m.value === 'default' && configured ? configured : m.value
    return receivable.includes(effective) ? m : { ...m, label: `${m.label} ${t('nwc.noKeys')}` }
  })
})
const approvalText = computed(() => {
  const mode = approvals.value.find((x) => x.value === approval.value)
  return mode ? mode.label : t('nwc.approval')
})
// 没有可选审批档的智能体：只能逐条确认 / 本身不逐条问。给一个不可点的同款小标签说清楚，不是什么都不显示。
const staticApproval = computed(() => {
  if (!agent.value || isShell.value || approvals.value.length) return null
  const auto = agentCaps.value?.autoApproval
  if (auto === 'ask') return { label: t('nwc.approval.askOnly'), hint: t('nwc.approval.askOnlyHint') }
  if (auto === 'native') return { label: t('nwc.approval.native'), hint: t('nwc.approval.nativeHint') }
  return null
})
// 「默认」= 沿用这台电脑设置的该智能体默认档；选了别的就用选的。
function permissionModeToSend(): string | undefined {
  const picked = agent.value
  if (approval.value !== 'default') return isAgentPermissionMode(approval.value, approvals.value) ? approval.value : undefined
  const configured = currentMachine.value?.agentPermissions?.[picked]
  return configured && isAgentPermissionMode(configured, approvals.value) ? configured : undefined
}

// ── 起代号（长期推进的行动）──────────────────────────────────────────────────────
const codenameOn = ref(!!props.prefill)
const codename = ref('')
const brief = ref('')
const grantOn = ref(false)
const codenameCheck = ref<CodenameCheck | null>(null)
const codenamePending = ref(false)
const launchAllowed = computed(() => !isShell.value && !selectedOneShot.value)
const launching = computed(() => codenameOn.value && launchAllowed.value)

// ── 输入框里 @ 提到电脑：与对话页同一套弹层、规则与文案（useMentionInput），首条消息送出时把每处提到写成占位交给服务端。
// 只有「开一个会话再发第一句」这一种形态走消息投递（占位由投递展开）；终端、一次性任务、起代号的目标不走，那几种里 @ 只是普通文字。
const mentions = ref<MentionRef[]>([])
const mentionOn = computed(() => !isShell.value && !launching.value && !selectedOneShot.value)
const mentionMachines = useMentionMachines()
const textInput = ref<HTMLTextAreaElement | null>(null)
const boxEl = ref<HTMLElement | null>(null)
const mention = useMentionInput({
  input: textInput,
  text: () => text.value,
  mentions: () => (mentionOn.value ? mentions.value : []),
  machines: () => mentionMachines.value,
  off: () => !mentionOn.value,
  setText: (v) => { text.value = v },
  setMentions: (v) => { mentions.value = v },
})
// 清空输入框（发出去、存草稿、重开）时，记着的提到跟着清掉。
watch(text, (v) => { if (!v) mentions.value = [] })
const { composing, mirror, model: textModel, segments: mentionParts, mirrored, groups: mentionGroups, flat: mentionFlat, active: mentionActive, popOpen: mentionPopOpen, popEmpty: mentionPopEmpty, trig: mentionTrig } = mention
let checkTimer = 0
let checkSeq = 0
watch([codename, launching], () => {
  window.clearTimeout(checkTimer)
  codenameCheck.value = null
  const name = codename.value.trim()
  if (!launching.value || !name) {
    checkSeq++
    codenamePending.value = false
    return
  }
  const mine = ++checkSeq
  codenamePending.value = true
  checkTimer = window.setTimeout(async () => {
    try {
      const res = await checkCodename(name)
      if (mine === checkSeq) codenameCheck.value = res
    } catch {
      // 查不到不拦着：真正创建时服务端还会查一遍。
    } finally {
      if (mine === checkSeq) {
        codenamePending.value = false
        settleQueue()
      }
    }
  }, 300)
})
const codenameBlocked = computed(() => launching.value && !!codename.value.trim() && codenameCheck.value?.valid === false)
const codenameNote = computed(() => {
  const c = codenameCheck.value
  if (!launching.value || !c || !codename.value.trim()) return ''
  if (c.valid) return t('actionCodename.compose.available')
  if (c.error === 'codename_taken') return t('actionCodename.compose.taken', { name: c.codename || codename.value.trim() })
  return t('actionCodename.compose.invalid')
})
let grantTouched = false
function onGrantChange() {
  grantTouched = true
}
watch(codenameOn, async (on) => {
  if (!on) return
  try {
    const d = await getActionDefaults()
    if (!unmounted && !grantTouched) grantOn.value = d.approvalMode === 'auto'
  } catch {
    /* 读不到就保持不勾 */
  }
}, { immediate: true })

// ── 能不能开始 ────────────────────────────────────────────────────────────────
const wsTrim = computed(() => dir.value.trim())
const wsIsAbsolute = computed(() => isPortableAbsoluteWorkspace(wsTrim.value))
const wsWithinScope = computed(() => workspaceWithinPrefixes(wsTrim.value, allowedPrefixes.value))
const shellGateState = computed<'on' | 'off' | 'unknown'>(() => {
  const v = currentMachine.value?.shellEnabled
  return v === true ? 'on' : v === false ? 'off' : 'unknown'
})
const shellOffText = (m?: { shellOffReason?: string } | null) => t(m?.shellOffReason === 'update_required' ? 'nwc.shellUpdate' : 'nwc.shellOff')
const shellGateText = computed(() =>
  shellGateState.value === 'on' ? t('nwc.shellGate.on') : shellGateState.value === 'off' ? shellOffText(currentMachine.value) : t('nwc.shellGate.unknown'),
)
const fsAuthTodo = computed<string[]>(() => currentMachine.value?.fsAuthPending ?? [])
// 到期锁控：只锁自有机（分享机由 owner 承担计费）。
const lockedForMachine = computed(() => ent.isLocked && !!currentMachine.value && currentMachine.value.owned !== false)
const textTrim = computed(() => text.value.trim())
const taskMissing = computed(() => !isShell.value && (launching.value || selectedOneShot.value) && !textTrim.value)
const formOk = computed(
  () =>
    (!!currentMachine.value?.online || curCloudOff.value) &&
    !ctrQuote.value &&
    !machineNoAgent.value &&
    !lockedForMachine.value &&
    wsIsAbsolute.value &&
    wsWithinScope.value &&
    (isShell.value ? shellGateState.value !== 'off' : !!agent.value && selectedInstalled.value) &&
    !taskMissing.value &&
    keyGateOk.value &&
    (readiness.value ? readinessGate.value.canStart : true) &&
    !attachments.uploading.value &&
    (!launching.value || !!codename.value.trim()),
)
const checking = computed(() => !optionsReady.value || readinessHolds.value || (launching.value && codenamePending.value))
const canStart = computed(() => formOk.value && !codenameBlocked.value && !checking.value)

// ── 起会话 / 起行动 ────────────────────────────────────────────────────────────
const note = ref('') // 输入框下面那一行：起不来的原因、没生效的说明
const actionBusy = ref(false)
const delivering = ref(false)

const startFailure = startFailureHook()
function startFailureText(outcome: SessionError, spec: StartSpec): string {
  // 版本自己的码（团队版）：成员一句话；管理员同一条浮层上多一个去处按钮。
  const teamText = startFailure?.text(outcome.code) ?? ''
  if (startFailure && teamText) {
    const go = startFailure.action(outcome.code)
    if (go) toast(teamText, 10000, 'error', { label: go.label, run: () => void router.push(go.to) })
    return teamText
  }
  // 两版都会收到的码（公网版没有插件挂点时也走这里）：核心按码说同一句话。
  const sharedText = sharedStartText(outcome.code)
  if (sharedText) return sharedText
  // 被拒的那一项已经丢回默认：说清这次没开成、现在已改用默认，再点一次开始就行。
  const field = rejectedRunOption(outcome.code)
  if (field && dropOption(field)) return t(field === 'model' ? 'newTerm.err.modelReset' : 'newTerm.err.effortReset', { agent: spec.agent ?? '' })
  if (outcome.code === 'invalid_model' || outcome.code === 'model_unsupported') return t('newTerm.err.modelInvalid', { agent: spec.agent ?? '' })
  if (outcome.code === 'effort_unsupported') return t('newTerm.err.effortInvalid', { agent: spec.agent ?? '' })
  if (outcome.code === 'effort_requires_model') return t('newTerm.err.effortRequiresModel')
  if (outcome.code === 'model_upgrade_required') return t('newTerm.err.modelUpgrade')
  if (outcome.code === 'session_start_rate_limited') return t('newTerm.err.startRateLimited')
  // 一键使用的云电脑这次没拿到模型凭据：开会话失败，稍后再试一次就行（没有密钥可填）。
  if (outcome.code === 'container_channel_unavailable') return t('newTerm.err.hostedUnavailable')
  // 所选的审批方式这个智能体 / 这台电脑用不了而被拒：按码说一句人话，不露服务端原句。
  if (outcome.code?.startsWith('permission_mode_')) return sessionErrorText({ code: outcome.code })
  return outcome.message || t('newTerm.startFailed')
}

const pendingText = ref('')
// 一次「提交」一个键（= requestId = 首条消息的送达编号）：没等到回音时重试沿用原键，内容改了、已经明确失败或已落地才换新键。
let submitKey: string | null = null
const terminalDock = useTerminalDockStore()
let composerMounted = true
onBeforeUnmount(() => { composerMounted = false })
const terminalLaunch = ref<string>()
const inlineTerminal = computed(() => terminalDock.tabs.find((tab) => tab.id === terminalLaunch.value))
watch(() => inlineTerminal.value?.error, (error) => {
  if (error) note.value = error
})
const starter = useSessionStarter({
  onStarted: (sessionId, spec, requestId) => finishSession(sessionId, spec, requestId),
  failureText: startFailureText,
  onTierFallback: (fb) => {
    if (!startFailure) return
    const name = catalogLabel(catalog.value, JSON.stringify([fb.used.route, fb.used.model]))
    const { text, action: go } = startFailure.tierFallback(name === JSON.stringify([fb.used.route, fb.used.model]) ? fb.used.model : name)
    toast(text, 6000, 'info', go ? { label: go.label, run: () => void router.push(go.to) } : undefined)
  },
})

const attachLine = (path: string) => t('nwc.attachLine', { path })
// 起行动之后补发的一条消息（附件的位置）：只发一次、不重试，送达的结果由对话里这条消息自己的状态说话——
// 没送到就标在这条消息上并可重试（投递是否可靠归服务端，网页只按它返回的送达状态显示）。
async function deliver(sessionId: string, body: string): Promise<void> {
  await deliveries.send(sessionId, body, crypto.randomUUID())
}
// 附件传到新会话的目录里，消息里写下它们的位置（与对话页同一种写法）。
async function uploadLines(sessionId: string): Promise<string[] | null> {
  if (!attachments.items.value.length) return []
  const uploaded = await attachments.uploadAll(sessionId)
  return uploaded ? uploaded.map((u) => attachLine(u.path)) : null
}

// 首条消息随起会话一起提交（initialPrompt + initialDeliveryId = requestId），服务端按这个键只登记一次；这里不再在会话落地后另发一条。
function finishSession(sessionId: string, spec: StartSpec, requestId: string) {
  writeLast()
  // 首条随启动带了附件：原文件留给「没送到 → 重试」用（下面 clear 之后本机就没有它们了）。
  if (spec.attachments?.length) deliveries.holdFirstFiles(sessionId, requestId, attachments.items.value.flatMap((x) => (x.file ? [x.file] : [])))
  submitKey = null
  text.value = ''
  attachments.clear()
  emit('started', sessionId)
}

async function startAction() {
  actionBusy.value = true
  note.value = ''
  const picked = agent.value
  const chosenEffort = companionEffortSupported.value && effortChoices.value.includes(effort.value) ? effort.value : ''
  const chosenModel = companionModelSupported.value && modelChoices.value.includes(model.value) ? model.value : ''
  const goal = textTrim.value
  try {
    // 分两段：只有「创建行动」这一步失败才算没开起来；它成功之后行动和主持都已起好，
    // 后面的附件、补发、提示出任何问题都只说该步自己的事，照常跳转（不再误报「主持的对话没开起来」）。
    let res: Awaited<ReturnType<typeof startCompanionAction>>
    try {
      res = await startCompanionAction({
        goal,
        machineId: machineId.value,
        workspace: wsTrim.value,
        agent: picked,
        codename: codename.value.trim(),
        brief: brief.value.trim(),
        ...(chosenEffort ? { effort: chosenEffort } : {}),
        ...(chosenModel ? { model: chosenModel } : {}),
        ...(grantOn.value ? { memberGrant: {} } : {}),
      })
    } catch (error) {
      if (error instanceof TaskApiError && typeof error.extra.draftTaskId === 'string') {
        // 带代号的行动已经先存下了，只是这次没启动成功：说清楚，并带去它的页面。
        toast(t('actionCodename.compose.draftKept', { name: codename.value.trim(), reason: actionErrorText(error) }), 9000)
        emit('actionStarted', `task:${error.extra.draftTaskId}`, '')
        return
      }
      // 这台电脑上不能选所选的模型 / 思考深度：丢回默认，说一句，再点开始就能起（服务端的校验不动）。
      const rejected = error instanceof TaskApiError ? rejectedRunOption(error.code) : null
      if (rejected && dropOption(rejected)) {
        note.value = t(rejected === 'model' ? 'newTerm.err.modelReset' : 'newTerm.err.effortReset', { agent: picked })
        return
      }
      note.value = companionStartErrorText(error, { agent: picked, codename: codename.value })
      return
    }
    await afterActionCreated(res, { chosenEffort, chosenModel })
    text.value = ''
    codename.value = ''
    brief.value = ''
    attachments.clear()
    emit('actionStarted', res.taskKey, res.sessionId)
  } finally {
    actionBusy.value = false
  }
}

// 行动已经创建成功之后的几步：每一步自己出问题只提示该步，绝不影响跳转。
async function afterActionCreated(res: Awaited<ReturnType<typeof startCompanionAction>>, chosen: { chosenEffort: string; chosenModel: string }) {
  try {
    rememberWorkspace(machineId.value, wsTrim.value)
    writeLast()
    // 实际生效的以服务端回显为准：和选的不一样就如实说（例如还不认这个选项的服务端会按智能体默认开）。
    const actual = effectiveCompanionEffort(res)
    if (actual !== chosen.chosenEffort) {
      toast(actual ? t('workflow.composer.effortMismatch', { actual, chosen: chosen.chosenEffort || t('runOptions.inherit') }) : t('workflow.composer.effortUnknown'), 12000)
    }
    const actualModel = effectiveCompanionModel(res)
    if (actualModel !== chosen.chosenModel) {
      toast(actualModel ? t('workflow.composer.modelMismatch', { actual: modelDisplayName(actualModel, modelLabels.value), chosen: chosen.chosenModel ? modelDisplayName(chosen.chosenModel, modelLabels.value) : t('runOptions.inherit') }) : t('workflow.composer.modelUnknown'), 12000)
    }
    // 账号的新行动默认没套上：行动照常起来了，但要如实说现在按什么在跑、去哪里改。
    if (res.defaultsNotApplied) toast(defaultsNotAppliedText(res.defaultsNotApplied), 15000)
  } catch {
    // 只是几句提示，说不出来不影响行动。
  }
  // 附件：目标已经是主对话的第一句，附件跟在后面补一条。
  if (res.sessionId && attachments.items.value.length) {
    try {
      const lines = await uploadLines(res.sessionId)
      if (lines === null) toast(t('nwc.attachLost'), 9000)
      else await deliver(res.sessionId, lines.join('\n'))
    } catch {
      toast(t('nwc.attachLost'), 9000)
    }
  }
}

const draftSaving = ref(false)
const canSaveDraft = computed(
  () => launching.value && !!codename.value.trim() && !!textTrim.value && !codenameBlocked.value && !actionBusy.value && !draftSaving.value,
)
async function saveDraft() {
  if (!canSaveDraft.value) return
  draftSaving.value = true
  note.value = ''
  try {
    const res = await saveActionDraft({
      codename: codename.value,
      goal: textTrim.value,
      brief: brief.value,
      machineId: machineId.value,
      workspace: dir.value,
      agent: agent.value,
      model: model.value,
      effort: effort.value,
    })
    toastSuccess(t('actionCodename.compose.savedDraft', { name: res.codename }))
    text.value = ''
    codename.value = ''
    brief.value = ''
    emit('draftSaved', `task:${res.taskId}`)
  } catch (error) {
    const code = error instanceof TaskApiError ? error.code : ''
    note.value =
      code === 'codename_taken' ? t('actionCodename.compose.taken', { name: codename.value.trim() })
      : code === 'codename_invalid' ? t('actionCodename.compose.invalid')
      : actionErrorText(error)
  } finally {
    draftSaving.value = false
  }
}

async function start() {
  if (!canStart.value || busy.value) return
  note.value = ''
  if (launching.value) {
    await startAction()
    return
  }
  if (isShell.value) {
    if (inlineTerminal.value && !inlineTerminal.value.sid) terminalDock.removeTab(inlineTerminal.value)
    terminalLaunch.value = terminalDock.startNew({
      kind: 'device', machineId: machineId.value, workspace: wsTrim.value,
      // The implicit Windows default also works on daemons that predate explicit profiles.
      shellProfile: isWindowsMachine.value && shellProfile.value === 'powershell' ? 'powershell' : undefined,
    }, {
      show: 'inline',
      onStarted: (sid) => {
        if (!composerMounted) return
        writeLast()
        emit('started', sid)
      },
    })
    return
  }
  // 首条消息：每处提到换成占位交给服务端展开（与对话页同一种写法）。
  pendingText.value = mentionOn.value ? toWireText(text.value, mentions.value).trim() : textTrim.value
  let staged: string[] = []
  if (!isShell.value && attachments.items.value.length) {
    delivering.value = true
    try {
      const uploaded = await attachments.stageAll()
      if (!uploaded) { toast(t('nwc.attachLost'), 9000); return }
      staged = uploaded
    } catch {
      toast(t('nwc.attachLost'), 9000)
      return
    } finally {
      delivering.value = false
    }
  }
  const spec: StartSpec = {
    machineId: machineId.value,
    workspace: wsTrim.value,
    agent: agent.value,
    permissionMode: permissionModeToSend(),
    model: modelChoices.value.includes(model.value) ? model.value : undefined,
    effort: effortChoices.value.includes(effort.value) ? effort.value : undefined,
    initialPrompt: selectedOneShot.value ? textTrim.value : pendingText.value,
    attachments: staged,
  }
  // 只有「没等到回音」（unconfirmed）时沿用原键；已有明确失败回执、或第一次提交，都生成新键。
  const reuse = starter.phase.value === 'unconfirmed' ? submitKey : null
  await starter.start(spec, reuse ? { requestId: reuse } : undefined)
  submitKey = starter.requestId()
}

// 核对期间（清单还没读回、代号还在查重）点开始：先排队，核对一回来自动接着提交，不让这一下白点。
const queue = useQueuedSubmit({
  checking: () => checking.value,
  ready: () => canStart.value,
  submit: () => start(),
  blocked: () => {
    note.value = codenameBlocked.value ? codenameNote.value : t('newSession.notReady')
  },
})
// 清单、代号、就绪检查各自回来的先后不定：都回来了才兑现排着队的那一下，先回来的不能把它清掉。
function settleQueue() {
  if (!checking.value) queue.settle()
}
// 等就绪检查时点的那一下：检查回来或等够了就接着提交；换了电脑或智能体的不算（那一下已经作废）。
watch([machineId, agent, readinessHolds], ([mid, name, holds], [oldMid, oldName]) => {
  if (mid === oldMid && name === oldName && !holds) settleQueue()
})
const busy = computed(() => starter.busy.value || inlineTerminal.value?.phase === 'connecting' || actionBusy.value || delivering.value)
const sendDisabled = computed(() => busy.value || queue.queued.value || !(formOk.value && !codenameBlocked.value))
function onSend() {
  if (busy.value) return
  queue.click()
}
// 点了开始之后又改了东西：那一下点的是改之前的内容，别替用户提交。
watch([machineId, agent, dir, model, effort, termKind, shellProfile, text, codenameOn, codename, brief, grantOn, approval], () => {
  submitKey = null
  if (dropping) return
  queue.cancel()
  // 改了东西，上一次没开成的原因就不再作数。
  if (starter.phase.value === 'failed') starter.reset()
  note.value = ''
})
function onKeydown(e: KeyboardEvent) {
  if (mention.onKey(e)) return
  if (e.key !== 'Enter' || e.shiftKey || mention.imeBusy(e)) return
  e.preventDefault()
  // 回车只在写了东西（或终端）时发送；空输入框里敲回车不会凭空开一个会话。
  if (textTrim.value || isShell.value || attachments.items.value.length) onSend()
}

// 发送中只用发送按钮自己的状态表示；这里只留起不来的原因、没生效的说明，以及迟迟没有回音的如实说法。
// 30 秒没回音只是「还在打开」（灰字，不算失败）；150 秒才说没等到回音（红字，并给「去对话列表」）。
const unconfirmedText = computed(() => (starter.phase.value === 'unconfirmed' ? t('newTerm.stateUnconfirmed') : ''))
const slowText = computed(() => (starter.phase.value === 'slow' ? t('newTerm.stateSlow') : ''))
const hostedRetryShown = computed(() => starter.error.value === t('newTerm.err.hostedUnavailable'))
// 起会话失败的原因用浮层告诉用户（9 秒、可关闭），不插进输入框下方的文档流：弹出与消失前后输入框、标签行、发送按钮的位置与高度都不变。
// 同一次提交只弹一次；托管不可用时浮层带「重试」，浮层消失后再点发送同样是重试。
let failToastKey = ''
watch([() => starter.phase.value, () => starter.error.value], ([phase, err]) => {
  if (phase !== 'failed') { failToastKey = ''; return }
  if (!err) return
  const key = `${starter.requestId() ?? ''}\n${err}`
  if (key === failToastKey) return
  failToastKey = key
  toast(err, 9000, 'error', hostedRetryShown.value ? { label: t('newTerm.err.hostedRetry'), run: onSend } : undefined)
})
const statusText = computed(() => note.value || unconfirmedText.value || slowText.value || taskHint.value)
const statusBad = computed(() => !!(note.value || unconfirmedText.value))
// 按钮灰着时说一句缺什么：写过东西或离开过输入框之后才说，刚打开时不先报。
const touched = ref(false)
const taskHint = computed(() => {
  if (currentMachine.value && !currentMachine.value.online && !curCloudOff.value) return t('nwc.machineOffline', { name: machineName(currentMachine.value) })
  if (machineNoAgent.value && currentMachine.value) return t('nwc.machineNoAgent', { name: machineName(currentMachine.value) })
  if (launching.value && textTrim.value && !codename.value.trim()) return t('nwc.needCodename')
  if (taskMissing.value && touched.value) return launching.value ? t('nwc.needGoal') : t('nwc.needText')
  return ''
})

// ── 同一种小菜单 ──────────────────────────────────────────────────────────────
type Key = 'project' | 'machine' | 'dir' | 'agent' | 'approval' | 'profile'
interface Item { id: string; label: string; sub?: string; on?: boolean; off?: boolean; icon?: string; act: () => void; mono?: boolean }
interface Section { head?: string; items: Item[] }
interface Menu { search?: string; sections: Section[]; foot?: Item; foot2?: Item }

const open = ref<'' | Key>('')
const modelOpen = ref(false)
const query = ref('')
const anchors: Partial<Record<Key | 'model', HTMLElement>> = {}
function setAnchor(k: Key | 'model', el: unknown) {
  if (el instanceof HTMLElement) anchors[k] = el
}
function toggle(k: Key) {
  modelOpen.value = false
  open.value = open.value === k ? '' : k
  query.value = ''
}
function close() { open.value = '' }
function toggleModel() {
  open.value = ''
  modelOpen.value = !modelOpen.value
}

const browsing = ref(false)
// 未装的这一家在安装表里（且这台电脑的系统能装）：指向设备页这台电脑的「编码工具」区；不在表里的只说一句话。
const router = useRouter()
const { installableHere } = useAgentCatalog()
const guideAgent = computed(() => (guideVendor.value ? currentMachine.value?.supportedAgents?.find((x) => x.vendor === guideVendor.value) : undefined))
const guideInstallable = computed(() => !!guideVendor.value && installableHere(guideVendor.value, currentMachine.value?.os))
const guideName = computed(() => guideAgent.value?.display ?? guideVendor.value ?? '')
// OpenCode 1.x：这台电脑上的 OpenCode 用不了对话模式，对话模式的账号开出来的会话只能在极客模式里用。
// 能在设备页「编码工具」改用云鸢维护的版本时才提示（给去设备页的链接，不挡发送）；极客模式本来就用终端、安装表里没有这台电脑的系统时都不提。
// 电脑离线时 openCodeNeedsManaged 为否，只剩现有的离线提示。
const uiMode = useUiModeStore()
const managedHint = computed(() => {
  const m = currentMachine.value
  if (isShell.value || !m || !agent.value || uiMode.mode !== 'easy') return false
  const vendor = m.supportedAgents?.find((x) => x.name === agent.value)?.vendor ?? agent.value
  return openCodeNeedsManaged(m, agent.value, installableHere(vendor, m.os))
})
function openTools(id: string) {
  void router.push(installSectionLocation(id))
}
function pickDir(path: string) {
  if (!workspaceWithinPrefixes(path, allowedPrefixes.value)) return
  dir.value = path
  userEditedDir.value = true
  close()
}
const typedPath = computed(() => {
  const q = query.value.trim()
  return q && isPortableAbsoluteWorkspace(q) && workspaceWithinPrefixes(q, allowedPrefixes.value) ? q : ''
})

const menus = computed<Record<Key, Menu>>(() => ({
  project: {
    search: t('nwc.searchProject'),
    sections: [{
      items: [...facts.value]
        .filter((p) => projectPlaces(p).length)
        .sort((a, b) => Number(b.id === projectId.value) - Number(a.id === projectId.value))
        .map((p) => ({ id: p.id, label: p.displayName, sub: t('nwc.projectWhere', { n: projectPlaces(p).length }), icon: 'project', on: p.id === projectId.value, act: () => { pickProject(p.id); close() } })),
    }],
    foot: { id: 'none', label: t('nwc.noProject'), icon: 'close', on: !projectId.value, act: () => { projectId.value = ''; close() } },
  },
  machine: {
    search: t('nwc.searchMachine'),
    sections: [{
      items: machineList.value.map((m) => ({
        id: m.id,
        label: ctrOf(m) ? `${machineName(m)} · ${t('nwc.cloudComputer')}` : machineName(m),
        icon: 'monitor',
        on: m.id === machineId.value,
        off: !m.online && !cloudWake(m),
        sub: cloudWake(m) ? cloudSub(m) : !m.online ? t('nwc.offline') : isShell.value && m.shellEnabled === false ? shellOffText(m) : !isShell.value && m.deliveryNeedsUpdate ? t('nwc.needUpdate') : m.updateState === 'scheduled' ? t('dev.update.newSession') : project.value && projectPlaces(project.value).some((w) => w.machineId === m.id) ? t('nwc.hasProject') : '',
        act: () => { pickMachine(m.id); close() },
      })),
    }],
  },
  dir: {
    search: t('nwc.searchDir'),
    sections: [
      {
        head: project.value ? t('nwc.projectDirs', { name: project.value.displayName }) : '',
        items: (project.value ? projectPlaces(project.value) : [])
          .filter((w) => w.machineId === machineId.value && workspaceWithinPrefixes(w.path, allowedPrefixes.value))
          .map((w) => ({ id: `p:${w.path}`, label: w.path, mono: true, icon: 'folder', on: dir.value === w.path, act: () => pickDir(w.path) })),
      },
      {
        head: t('nwc.recent'),
        items: [...new Set([...(machineId.value ? recentWorkspaces(machineId.value) : []), currentMachine.value?.workspace, ...allowedPrefixes.value].filter((x): x is string => !!x))]
          .filter((d) => workspaceWithinPrefixes(d, allowedPrefixes.value))
          .map((d) => ({ id: `r:${d}`, label: d, mono: true, icon: 'folder', on: dir.value === d, act: () => pickDir(d) })),
      },
      ...(typedPath.value ? [{ items: [{ id: 'typed', label: t('nwc.dirUse', { path: typedPath.value }), mono: true, icon: 'folder-open', act: () => pickDir(typedPath.value) }] }] : []),
    ],
    foot: { id: 'browse', label: t('nwc.dirBrowse'), icon: 'folder-open', act: () => { close(); browsing.value = true } },
  },
  agent: {
    sections: [{
      items: agentItems.value.map((a) => ({
        id: a.name,
        label: a.display,
        icon: 'agent',
        on: !isShell.value && a.name === agent.value && a.installed,
        sub: a.installed
          ? a.isDefault
            ? t('newTerm.agentDefault')
            : ''
          : a.installing
            ? t('newTerm.agentInstalling')
            : a.installFailed
              ? t('newTerm.agentInstallFailed')
              : t('newTerm.agentNotInstalled'),
        act: () => {
          if (a.installing) {
            // 正在装：不能选，也没有要用户照做的安装命令。
            close()
            return
          }
          if (a.installed) {
            termKind.value = 'agent'
            agent.value = a.name
            guideVendor.value = null
          } else {
            // 未装的不能选：点开装法，再点收起。
            guideVendor.value = guideVendor.value === a.vendor ? null : a.vendor
          }
          close()
        },
      })),
    }],
    foot: { id: 'shell', label: t('nwc.terminal'), icon: 'monitor', on: isShell.value, act: () => { termKind.value = 'shell'; guideVendor.value = null; close() } },
    // 群聊和终端放在一起：都不是开一个智能体会话。这个部署没有群聊就不出现。
    ...(ctrCaps.groups ? { foot2: { id: 'group', label: t('groups.newEntry'), icon: 'group', act: () => { close(); emit('createGroup') } } } : {}),
  },
  approval: {
    sections: [{
      head: t('nwc.approvalHint', { agent: agent.value }),
      items: approvalItems.value.map((m) => ({ id: m.value, label: m.label, on: m.value === approval.value, act: () => { approval.value = m.value; close() } })),
    }],
  },
  profile: {
    sections: [{
      items: [
        { id: 'cmd', label: t('newTerm.shellProfileCmd'), on: shellProfile.value === 'cmd', act: () => { shellProfile.value = 'cmd'; close() } },
        { id: 'powershell', label: t('newTerm.shellProfilePowerShell'), on: shellProfile.value === 'powershell', act: () => { shellProfile.value = 'powershell'; close() } },
      ],
    }],
  },
}))
const cur = computed(() => (open.value ? menus.value[open.value] : null))
const q = computed(() => query.value.trim().toLowerCase())
const match = (i: Item) => !q.value || i.label.toLowerCase().includes(q.value)

const tail = (p: string) => p.replace(/[\\/]+$/, '').split(/[\\/]/).pop() || p
const placeholder = computed(() =>
  isShell.value ? t('nwc.placeholderShell') : launching.value ? t('nwc.placeholderAction') : selectedOneShot.value ? t('nwc.placeholderOneShot') : t('nwc.placeholder'),
)
const wsPlaceholder = computed(() => currentMachine.value?.workspace || t('newTerm.workspaceExample'))

// 目录不对的提醒只在用户自己填过 / 选过之后才出现：打开时的默认目录不会先报红。
const dirWarn = computed(() => {
  if (!userEditedDir.value || !wsTrim.value) return ''
  if (wsTrim.value.startsWith('~')) return t('newTerm.workspaceTilde')
  if (!wsIsAbsolute.value) return t('newTerm.workspaceNotAbs')
  if (!wsWithinScope.value) return t('newTerm.workspaceOutsideScope', { prefixes: allowedPrefixes.value.join('、') })
  return ''
})

onMounted(() => {
  void loadOptions()
  void fetchMemoryFacts().then((rows) => { if (!unmounted) facts.value = rows }).catch(() => { if (!unmounted) { facts.value = []; factsFailed.value = true } })
})
onBeforeUnmount(() => {
  unmounted = true
  window.clearTimeout(checkTimer)
})
// 「重开领队」再次带着新的目标进来：放进输入框并打开「起代号」。
watch(() => props.prefill, (v) => {
  if (!v) return
  text.value = v
  codenameOn.value = true
})
</script>

<template>
  <section class="nwc" data-testid="new-work">
    <h1 class="nwc-title">{{ t('nwc.title') }}</h1>
    <ReadinessPanel v-if="readinessCapable" :key="`${machineId}/${agent}`" :readiness="readiness" :checking="readinessChecking" :slow="readinessSlow" :model="model" :has-images="hasImages" @action="onReadinessAction" />

    <div ref="boxEl" class="nwc-box" :class="{ drag: attachments.dragging.value }" @dragenter="canAttach && attachments.onDragEnter($event)" @dragover.prevent @dragleave="attachments.onDragLeave" @drop="canAttach ? attachments.onDrop($event) : $event.preventDefault()">
      <div v-if="attachments.dragging.value" class="nwc-drop" aria-hidden="true">{{ t('att.dropHint') }}</div>
      <AttachmentTray :items="attachments.items.value" class="nwc-tray" @remove="attachments.remove" @retry="attachments.retry" />
      <!-- 有提到时输入框的字交给底下那层高亮来画（与对话页同一种画法）；组字期间高亮层藏起、输入框自己出字。 -->
      <div class="nwc-field" :class="{ mirrored: mirrored && mentionOn }">
        <div v-if="mirrored && mentionOn" ref="mirror" class="nwc-mirror nwc-input" aria-hidden="true" data-testid="nwc-mirror">
          <template v-for="(sg, i) in mentionParts" :key="i"><span v-if="sg.m" class="nwc-mention" data-testid="nwc-mention">{{ sg.t }}</span><template v-else>{{ sg.t }}</template></template><template v-if="text.endsWith('\n')">&#8203;</template>
        </div>
        <textarea
          ref="textInput"
          v-model="textModel"
          class="nwc-input"
          rows="3"
          :placeholder="placeholder"
          :aria-label="t('nwc.title')"
          :role="mentionOn ? 'combobox' : undefined"
          :aria-autocomplete="mentionOn ? 'list' : undefined"
          :aria-expanded="mentionOn ? mentionPopOpen : undefined"
          :aria-controls="mentionOn ? MENTION_LIST_ID : undefined"
          :aria-activedescendant="mentionPopOpen && mentionFlat.length ? mentionOptionId(mentionActive) : undefined"
          data-testid="nwc-input"
          @input="mention.onInput"
          @keydown="onKeydown"
          @keyup="mention.onKeyup"
          @click="mention.refresh"
          @scroll="mention.syncScroll"
          @compositionstart="composing = true"
          @compositionend="mention.onCompositionEnd"
          @paste="canAttach && attachments.onPaste($event)"
          @blur="touched = true"
        ></textarea>
      </div>
      <MentionPopover
        :open="mentionPopOpen"
        :anchor="boxEl"
        :groups="mentionGroups"
        :query="mentionTrig?.query ?? ''"
        :active="mentionActive"
        :empty="mentionPopEmpty"
        @pick="mention.pick"
        @hover="mention.onHover"
        @close="mention.onPopClose"
      />
      <p v-if="attachments.note.value" class="nwc-note bad" role="alert" data-testid="nwc-attach-note">{{ attachments.note.value }}</p>
      <div class="nwc-row">
        <template v-if="canAttach">
          <button type="button" class="nwc-plus" :title="t('att.add')" :aria-label="t('att.add')" data-testid="nwc-attach" @click="fileInput?.click()">+</button>
          <input ref="fileInput" type="file" multiple class="nwc-file-input" tabindex="-1" aria-hidden="true" data-testid="nwc-file-input" @change="attachments.onPick" />
        </template>
        <span v-if="approvals.length && !launching" class="nwc-anchor">
          <button :ref="(el) => setAnchor('approval', el)" type="button" class="nwc-chip" :disabled="busy" :aria-expanded="open === 'approval'" data-testid="nwc-chip-approval" @click="toggle('approval')">
            <i class="wb-ico" style="--src: url(/icons/wb/shield.svg)" aria-hidden="true"></i><span class="nwc-t">{{ approvalText }}</span>
          </button>
          <AnchoredPopover :open="open === 'approval'" :anchor="anchors.approval ?? null" placement="top-start" :width="280" :label="t('nwc.approval')" testid="nwc-pop-approval" @close="close">
            <template v-for="(s, si) in cur?.sections ?? []" :key="si">
              <p v-if="s.head" class="nwc-pop-h">{{ s.head }}</p>
              <button v-for="i in s.items" :key="i.id" type="button" class="nwc-opt" :class="{ on: i.on }" @click="i.act()"><span class="nwc-opt-l">{{ i.label }}</span><i v-if="i.on" class="wb-ico nwc-check" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></i></button>
            </template>
          </AnchoredPopover>
        </span>
        <span v-else-if="staticApproval && !launching" class="nwc-anchor">
          <span class="nwc-chip nwc-chip-static" :title="staticApproval.hint" data-testid="nwc-chip-approval-static">
            <i class="wb-ico" style="--src: url(/icons/wb/shield.svg)" aria-hidden="true"></i><span class="nwc-t">{{ staticApproval.label }}</span>
          </span>
        </span>
        <span class="nwc-gap"></span>
        <span v-if="agent && !isShell" class="nwc-anchor">
          <button :ref="(el) => setAnchor('model', el)" type="button" class="nwc-chip" :disabled="busy" :aria-expanded="modelOpen" data-testid="nwc-chip-model" @click="toggleModel">
            <span class="nwc-t">{{ modelText }}</span><i class="wb-ico nwc-caret" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></i>
          </button>
          <ModelEffortPopover
            :open="modelOpen"
            :anchor="anchors.model ?? null"
            :model="model"
            :models="modelChoices"
            :groups="modelGroups"
            :labels="modelLabels"
            :default-text="defaultRowText"
            :default-note="defaultRowNote"
            :plain-names="teamWorkspace"
            :effort="effort"
            :efforts="effortChoices"
            :default-effort="catalog ? catalogDefaultEffort(catalog, model) : effortRow?.defaultEffort"
            :pending="optionsState === 'loading'"
            :options-state="optionsState"
            :fail-text="optionsFailText"
            @reread="optionsStore.reread(machineId, agent)"
            :effort-note="effortNote"
            :effort-hidden="effortHidden"
            :hidden-note="effortHiddenNote"
            testid="nwc-pop-model"
            @close="modelOpen = false"
            @update:model="model = $event"
            @update:effort="effort = $event"
          />
        </span>
        <button type="button" class="nwc-send" :class="{ busy: busy || queue.queued.value, wide: curCloudOff }" :disabled="sendDisabled" :aria-busy="busy || checking || queue.queued.value" :aria-label="sendLabel" :title="sendLabel" data-testid="nwc-send" @click="onSend">
          <i class="wb-ico" style="--src: url(/icons/wb/arrow-up.svg)" aria-hidden="true"></i>
          <span v-if="curCloudOff" class="nwc-send-t" data-testid="nwc-send-label">{{ t('nwc.ctrStart') }}</span>
        </button>
      </div>
    </div>

    <div class="nwc-bar" data-testid="nwc-bar">
      <span v-for="k in (['project', 'machine', 'dir', 'agent'] as const)" :key="k" class="nwc-anchor">
        <button :ref="(el) => setAnchor(k, el)" type="button" class="nwc-chip" :class="{ dim: k === 'project' && !project }" :disabled="busy" :title="k === 'dir' ? dir || wsPlaceholder : undefined" :aria-expanded="open === k" :data-testid="`nwc-chip-${k}`" @click="toggle(k)">
          <i class="wb-ico" :style="{ '--src': `url(/icons/wb/${k === 'project' ? 'project' : k === 'machine' ? 'monitor' : k === 'dir' ? 'folder' : 'agent'}.svg)` }" aria-hidden="true"></i>
          <span class="nwc-t">{{ k === 'project' ? (project?.displayName || t('nwc.project')) : k === 'machine' ? (currentMachine ? machineName(currentMachine) : t('nwc.machine')) : k === 'dir' ? (dir ? tail(dir) : t('nwc.dir')) : (isShell ? t('nwc.terminalChip') : agent || t('nwc.agent')) }}</span>
        </button>
        <button v-if="k === 'machine' && !isShell && currentMachine?.deliveryNeedsUpdate" type="button" class="nwc-upd" :title="t('nwc.needUpdateTip')" data-testid="nwc-machine-update" @click="emit('updateMachine', currentMachine.id)">{{ t('nwc.needUpdate') }}</button>
        <AnchoredPopover :open="open === k" :anchor="anchors[k] ?? null" :width="300" initial-focus="input" :label="t(`nwc.${k}` as MessageKey)" :testid="`nwc-pop-${k}`" @close="close">
          <template v-if="cur && open === k">
            <label v-if="cur.search" class="nwc-search">
              <i class="wb-ico" style="--src: url(/icons/wb/search.svg)" aria-hidden="true"></i>
              <input v-model="query" type="text" :placeholder="cur.search" :aria-label="cur.search" :readonly="k === 'dir' && sharedDirectorySelection" />
            </label>
            <div class="nwc-pop-list">
              <template v-for="(s, si) in cur.sections" :key="si">
                <template v-if="s.items.some(match) || (s.items.length && s.items[0]!.id === 'typed')">
                  <p v-if="s.head" class="nwc-pop-h">{{ s.head }}</p>
                  <button v-for="i in s.items.filter((x) => x.id === 'typed' || match(x))" :key="i.id" type="button" class="nwc-opt" :class="{ on: i.on, off: i.off, mono: i.mono }" :disabled="i.off" @click="i.act()">
                    <i v-if="i.icon" class="wb-ico" :style="{ '--src': `url(/icons/wb/${i.icon}.svg)` }" aria-hidden="true"></i>
                    <span class="nwc-opt-l">{{ i.label }}</span>
                    <small v-if="i.sub" class="nwc-opt-s">{{ i.sub }}</small>
                    <i v-if="i.on" class="wb-ico nwc-check" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></i>
                  </button>
                </template>
              </template>
              <p v-if="k === 'machine' && !machineList.length" class="nwc-pop-h">{{ t('nwc.noMachine') }}</p>
              <p v-if="k === 'project' && projectsEmptyText" class="nwc-pop-h" :data-empty="factsFailed ? 'error' : 'none'" data-testid="nwc-project-empty">{{ projectsEmptyText }}</p>
            </div>
            <template v-if="cur.foot">
              <hr class="nwc-hr" />
              <button type="button" class="nwc-opt" :class="{ on: cur.foot.on }" :data-testid="`nwc-foot-${cur.foot.id}`" @click="cur.foot.act()">
                <i v-if="cur.foot.icon" class="wb-ico" :style="{ '--src': `url(/icons/wb/${cur.foot.icon}.svg)` }" aria-hidden="true"></i><span class="nwc-opt-l">{{ cur.foot.label }}</span>
                <i v-if="cur.foot.on" class="wb-ico nwc-check" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></i>
              </button>
            </template>
            <button v-if="cur.foot2" type="button" class="nwc-opt" :data-testid="`nwc-foot-${cur.foot2.id}`" @click="cur.foot2.act()">
              <i v-if="cur.foot2.icon" class="wb-ico" :style="{ '--src': `url(/icons/wb/${cur.foot2.icon}.svg)` }" aria-hidden="true"></i><span class="nwc-opt-l">{{ cur.foot2.label }}</span>
            </button>
          </template>
        </AnchoredPopover>
      </span>
      <span v-if="isShell && isWindowsMachine" class="nwc-anchor" data-testid="newterm-shell-profile">
        <button :ref="(el) => setAnchor('profile', el)" type="button" class="nwc-chip" :disabled="busy" :aria-expanded="open === 'profile'" data-testid="nwc-chip-profile" @click="toggle('profile')">
          <span class="nwc-t">{{ shellProfile === 'powershell' ? t('newTerm.shellProfilePowerShell') : t('newTerm.shellProfileCmd') }}</span><i class="wb-ico nwc-caret" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></i>
        </button>
        <AnchoredPopover :open="open === 'profile'" :anchor="anchors.profile ?? null" :width="200" :label="t('nwc.shellProfile')" testid="nwc-pop-profile" @close="close">
          <template v-for="(s, si) in cur?.sections ?? []" :key="si">
            <button v-for="i in s.items" :key="i.id" type="button" class="nwc-opt" :class="{ on: i.on }" :data-testid="`nwc-profile-${i.id}`" @click="i.act()"><span class="nwc-opt-l">{{ i.label }}</span><i v-if="i.on" class="wb-ico nwc-check" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></i></button>
          </template>
        </AnchoredPopover>
      </span>
      <span class="nwc-gap"></span>
      <!-- 群聊入口：和「代号」并排，一点就进两步开群；智能体菜单底部也有同一个入口。这个部署没有群聊就不出现。 -->
      <button v-if="ctrCaps.groups" type="button" class="nwc-chip" :disabled="busy" data-testid="nwc-chip-group" @click="emit('createGroup')">
        <i class="wb-ico" style="--src: url(/icons/wb/group.svg)" aria-hidden="true"></i><span class="nwc-t">{{ t('groups.newEntry' as MessageKey) }}</span>
      </button>
      <button v-if="launchAllowed" type="button" class="nwc-chip" :class="{ on: codenameOn }" :disabled="busy" :aria-expanded="codenameOn" data-testid="nwc-chip-codename" @click="codenameOn = !codenameOn">
        <i class="wb-ico" style="--src: url(/icons/wb/tag.svg)" aria-hidden="true"></i><span class="nwc-t">{{ codenameOn && codename.trim() ? t('nwc.codenameOn', { name: codename.trim() }) : t('nwc.codename') }}</span>
      </button>
    </div>

    <div v-if="launching" class="nwc-cn" data-testid="nwc-codename">
      <p class="nwc-cn-hint">{{ t('nwc.codenameHint') }}</p>
      <div class="nwc-cn-row">
        <input v-model="codename" type="text" maxlength="24" autocomplete="off" :placeholder="t('nwc.codenamePh')" :aria-label="t('nwc.codename')" :aria-invalid="codenameBlocked || undefined" data-testid="nwc-codename-input" />
        <input v-model="brief" type="text" maxlength="120" autocomplete="off" :placeholder="t('nwc.briefPh')" :aria-label="t('nwc.brief')" data-testid="nwc-brief" />
      </div>
      <p v-if="codenameNote" class="nwc-note" :class="{ bad: codenameBlocked }" data-testid="nwc-codename-note">{{ codenameNote }}</p>
      <label class="nwc-cn-grant"><input v-model="grantOn" type="checkbox" data-testid="nwc-grant" @change="onGrantChange" />{{ t('nwc.grant') }}</label>
      <button type="button" class="nwc-draft" :disabled="!canSaveDraft" data-testid="nwc-save-draft" @click="saveDraft">{{ t('nwc.saveDraft') }}</button>
    </div>

    <!-- 终端：提醒它是整台电脑的命令行；这台电脑的终端不可用时，在状态行说原因。 -->
    <div v-if="isShell" class="nwc-shell" data-testid="nwc-shell">
      <p class="nwc-note warn">{{ t('nwc.shellWarn') }}</p>
      <p class="nwc-gate" :class="`gate-${shellGateState}`" data-testid="newterm-shell-gate"><span class="gd"></span>{{ shellGateText }}</p>
    </div>

    <!-- 未装智能体的安装引导。 -->
    <div v-if="!isShell && guideVendor" class="nwc-guide" data-testid="nwc-install-guide">
      <template v-if="guideInstallable && currentMachine">
        <p class="nwc-guide-t">{{ t('newTerm.installGuide.title', { name: guideName }) }}</p>
        <button type="button" class="nwc-link" data-testid="nwc-open-tools" @click="openTools(currentMachine.id)">{{ t('newTerm.installGuide.go') }} ↗</button>
      </template>
      <p v-else class="nwc-note">{{ t('newTerm.installGuide.unknown') }}</p>
    </div>

    <div v-if="managedHint && currentMachine" class="nwc-guide" data-testid="nwc-managed-hint">
      <p class="nwc-guide-t"><template v-for="(s, i) in keepPhrases(t('nwc.managedVersion', { agent: curAgent.display }))" :key="i"><span v-if="s.keep" class="nwc-keep">{{ s.text }}</span><template v-else>{{ s.text }}</template></template></p>
      <button type="button" class="nwc-link" data-testid="nwc-managed-go" @click="openTools(currentMachine.id)">{{ t('nwc.managedVersionGo') }}</button>
    </div>

    <component :is="surfaceComponent(SURFACE.noMachine, ColdStartHint)" v-if="!hasOnline" data-testid="nwc-no-machine" />
    <p v-if="fsAuthTodo.length" class="nwc-note warn" data-testid="newterm-fsauth">{{ t('dir.fsAuthPending', { n: fsAuthTodo.length, dirs: fsAuthTodo.join('、') }) }} {{ t('dir.timeoutHint') }}</p>
    <p v-if="lockedForMachine" class="nwc-note locked" data-testid="newterm-locked-hint">
      {{ ent.lockHint?.('start') }}
      <button type="button" class="nwc-link" @click="ent.resolveBlock?.()">{{ ent.nextStep?.() }}</button>
    </p>
    <p v-if="dirWarn" class="nwc-note warn" data-testid="nwc-dir-warn">{{ dirWarn }}</p>
    <component :is="containerApproval.card" v-if="containerApproval && ctrQuote" class="nwc-ctr-quote" v-bind="ctrQuote.props" :busy="ctrQuoteBusy" @confirm="confirmCtrQuote" />
    <p v-if="ctrQuoteErr" class="nwc-note bad" role="alert" data-testid="nwc-ctr-quote-err">{{ ctrQuoteErr }}</p>
    <p v-if="ctrPriceLine" class="nwc-note" data-testid="nwc-ctr-price">{{ ctrPriceLine }}</p>
    <div v-if="cloudKeyMissing" class="nwc-note nwc-keyline" data-testid="nwc-ctr-key">{{ t('nwc.ctrNeedKey') }}<button type="button" class="nwc-link" data-testid="nwc-ctr-key-go" @click="onCloudKey">{{ keyWords.act.setup }}</button></div>
    <div v-if="keyView.view.value && keyLineShown && !panelSpeaks" class="nwc-note nwc-keyline" data-testid="nwc-agent-key">
      <AgentKeyStopNote v-if="keyView.stopped.value" :agent="agent" :failed="keyView.stopped.value === 'failed'" />
      <AgentKeyNote :agent="agent" :view="keyView.view.value" variant="line" @action="onKeyAction" />
    </div>
    <p v-else-if="!keyView.view.value && dshBlockNote && !panelSpeaks" class="nwc-note" data-testid="nwc-dsh-blocked" :data-code="dshBlock">{{ dshBlockNote }}</p>
    <p v-if="dropNote" class="nwc-note" data-testid="nwc-drop-note">{{ dropNote }}</p>
    <p v-if="statusText" class="nwc-note" :class="{ bad: statusBad }" role="status" aria-live="polite" data-testid="nwc-status">{{ statusText }}<button v-if="unconfirmedText && statusText === unconfirmedText" type="button" class="nwc-link" data-testid="nwc-show-list" @click="emit('showList')">{{ t('newTerm.toConversations') }}</button></p>

    <!-- 目录浏览器：浏览目标电脑真实目录树选目录。 -->
    <DirPicker v-if="browsing && machineId" :machine-id="machineId" :prefixes="allowedPrefixes" modal @select="(p: string) => { pickDir(p); browsing = false }" @close="browsing = false" />
  </section>
</template>

<style scoped>
.nwc { box-sizing: border-box; width: min(720px, 100%); margin: 0 auto; padding: 16vh 16px 24px; }
.nwc-title { margin: 0 0 18px; text-align: center; font-size: 24px; font-weight: 600; color: var(--ink); }
.nwc-box {
  position: relative; z-index: 3; padding: 12px 12px 8px; background: var(--paper);
  border: 1px solid var(--line); border-radius: 18px; box-shadow: 0 10px 30px -14px rgba(var(--shadow-rgb), 0.35);
}
.nwc-box:focus-within { border-color: var(--azure); }
.nwc-box.drag { border-color: var(--azure); }
.nwc-tray { margin-bottom: 8px; }
.nwc-drop {
  position: absolute; inset: 0; z-index: 2; display: grid; place-items: center; border-radius: 18px; pointer-events: none;
  font-size: 13px; font-weight: 600; color: var(--azure-ink); background: color-mix(in srgb, var(--azure-wash) 88%, transparent);
}
.nwc-file-input { position: absolute; width: 1px; height: 1px; opacity: 0; pointer-events: none; }
.nwc-input {
  display: block; width: 100%; box-sizing: border-box; min-height: 64px; padding: 4px 6px; resize: none;
  font: inherit; font-size: 15px; line-height: 1.6; color: var(--ink); background: transparent; border: 0; outline: 0;
}
.nwc-input::placeholder { color: var(--ink-faint); }
/* 输入框与底下那层高亮叠在一起：字由高亮层画，输入框只出光标与选区（与对话页输入框同一种做法）。 */
.nwc-field { position: relative; display: grid; }
.nwc-field > * { grid-area: 1 / 1; }
.nwc-mirror { overflow-x: hidden; overflow-y: auto; white-space: pre-wrap; overflow-wrap: anywhere; pointer-events: none; height: auto; }
.nwc-field .nwc-input { overflow-wrap: anywhere; }
.nwc-field.mirrored textarea.nwc-input { color: transparent; caret-color: var(--ink); }
.nwc-field.mirrored textarea.nwc-input::selection { color: transparent; background: var(--azure-wash); }
.nwc-mention { color: var(--azure-ink); background: var(--azure-wash); border-radius: 4px; box-shadow: 0 0 0 1px var(--azure-wash); }
.nwc-row { display: flex; align-items: center; gap: 6px; min-width: 0; }
.nwc-gap { flex: 1; }
.nwc-plus {
  flex: none; width: 30px; height: 30px; padding: 0; font: inherit; font-size: 18px; line-height: 1; color: var(--ink-2);
  background: transparent; border: 0; border-radius: 50%; cursor: pointer;
}
.nwc-plus:hover { background: var(--paper-3); color: var(--ink); }
.nwc-anchor { position: relative; display: inline-flex; min-width: 0; }
.nwc-chip {
  display: inline-flex; align-items: center; gap: 6px; max-width: 220px; min-width: 0; padding: 4px 9px; font: inherit; font-size: 13px;
  color: var(--ink-2); background: transparent; border: 0; border-radius: 8px; cursor: pointer; white-space: nowrap;
}
.nwc-t { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
.nwc-chip:hover, .nwc-chip[aria-expanded='true'] { color: var(--ink); background: var(--paper-3); }
.nwc-chip.on { color: var(--azure-ink); background: var(--paper-3); }
.nwc-chip.dim { color: var(--ink-faint); }
.nwc-chip-static, .nwc-chip-static:hover { cursor: default; color: var(--ink-2); background: transparent; }
.nwc-caret { width: 10px; height: 10px; opacity: .7; }
.nwc-send {
  flex: none; display: inline-flex; align-items: center; justify-content: center; width: 32px; height: 32px; padding: 0;
  color: #fff; background: var(--azure); border: 0; border-radius: 50%; cursor: pointer;
}
.nwc-send:disabled { opacity: .45; cursor: default; }
.nwc-send.wide { width: auto; gap: 6px; padding: 0 14px; border-radius: 16px; }
.nwc-send-t { font-size: 13px; white-space: nowrap; }
.nwc-send.wide.busy .nwc-send-t { display: none; }
.nwc-send .wb-ico { width: 16px; height: 16px; }
/* 发送中：按钮自己转圈，不另写说明。 */
.nwc-send.busy { opacity: 1; }
.nwc-send.busy .wb-ico { display: none; }
.nwc-send.busy::after {
  content: ''; width: 14px; height: 14px; box-sizing: border-box; border-radius: 50%;
  border: 2px solid rgba(255, 255, 255, .45); border-top-color: #fff; animation: nwc-spin .9s linear infinite;
}
@keyframes nwc-spin { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .nwc-send.busy::after { animation: none; } }
/* 小标签旁的「需更新」：就近的更新入口。 */
.nwc-upd {
  padding: 2px 8px; margin-left: 2px; font: inherit; font-size: 12px; line-height: 1.5; color: var(--gold-ink);
  background: color-mix(in srgb, var(--gold) 14%, var(--paper)); border: 1px solid color-mix(in srgb, var(--gold) 45%, var(--line)); border-radius: 999px; cursor: pointer;
}
.nwc-upd:hover { background: color-mix(in srgb, var(--gold) 24%, var(--paper)); }
.nwc-bar {
  position: relative; z-index: 2; display: flex; flex-wrap: wrap; align-items: center; gap: 2px; margin: -10px 14px 0; padding: 16px 8px 6px;
  background: var(--paper-2); border: 1px solid var(--line-2); border-top: 0; border-radius: 0 0 14px 14px;
}
.nwc-pop-list { max-height: 260px; overflow: auto; }
.nwc-search { display: flex; align-items: center; gap: 6px; margin: 0 0 4px; padding: 6px 8px; border-bottom: 1px solid var(--line-2); color: var(--ink-faint); }
.nwc-search input { flex: 1; min-width: 0; padding: 0; font: inherit; font-size: 13px; color: var(--ink); background: transparent; border: 0; outline: 0; }
.nwc-pop-h { margin: 8px 8px 4px; font-size: 11.5px; color: var(--ink-faint); }
.nwc-opt {
  display: flex; align-items: center; gap: 8px; width: 100%; padding: 6px 8px; font: inherit; font-size: 13px; text-align: left; color: var(--ink);
  background: transparent; border: 0; border-radius: 7px; cursor: pointer;
}
.nwc-opt .wb-ico { color: var(--ink-2); }
.nwc-opt:hover:not(:disabled) { background: var(--paper-3); }
.nwc-opt.on { color: var(--azure-ink); font-weight: 600; }
.nwc-opt.off { color: var(--ink-faint); cursor: default; }
.nwc-opt.mono .nwc-opt-l { font-family: var(--mono, ui-monospace, monospace); font-size: 12.5px; }
.nwc-opt-l { min-width: 0; flex: 1; overflow-wrap: anywhere; }
.nwc-opt-s { flex: none; font-size: 11.5px; font-weight: 400; color: var(--ink-faint); }
.nwc-check { width: 12px; height: 12px; color: var(--azure) !important; }
.nwc-hr { margin: 4px 0; border: 0; border-top: 1px solid var(--line-2); }
.nwc-cn { margin: 10px 14px 0; padding: 12px 14px; background: var(--paper-2); border: 1px solid var(--line-2); border-radius: 12px; }
.nwc-cn-hint { margin: 0 0 10px; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); }
.nwc-cn-row { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 2fr); gap: 8px; }
.nwc-cn-row input {
  box-sizing: border-box; width: 100%; padding: 7px 10px; font: inherit; font-size: 13px; color: var(--ink);
  background: var(--paper); border: 1px solid var(--line); border-radius: 8px;
}
.nwc-cn-grant { display: flex; align-items: center; gap: 6px; margin-top: 10px; font-size: 12.5px; color: var(--ink-2); }
.nwc-draft {
  margin-top: 10px; padding: 5px 12px; font: inherit; font-size: 12.5px; color: var(--ink-2); background: transparent;
  border: 1px solid var(--line); border-radius: 8px; cursor: pointer;
}
.nwc-draft:hover:not(:disabled) { color: var(--ink); background: var(--paper-3); }
.nwc-draft:disabled { opacity: .5; cursor: default; }
.nwc-note { margin: 8px 16px 0; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.nwc-note.warn { color: var(--vermilion); text-wrap: balance; }
.nwc-keyline { display: flex; flex-direction: column; gap: 4px; }
.nwc-note.bad { color: var(--danger, var(--vermilion)); }
.nwc-note.locked { color: var(--gold-ink); }
.nwc-shell, .nwc-guide { margin: 8px 14px 0; }
.nwc-gate { display: flex; align-items: center; gap: 7px; margin: 6px 16px 0; font-size: 12px; color: var(--ink-faint); }
.nwc-gate .gd { width: 7px; height: 7px; border-radius: 999px; flex: none; background: var(--line); }
.nwc-gate.gate-on .gd { background: var(--teal); }
.nwc-gate.gate-off .gd { background: var(--gold); }
.nwc-gate.gate-off { color: var(--gold-ink); }
.nwc-link { padding: 0; font: inherit; font-size: 12.5px; color: var(--azure-strong, var(--azure)); background: none; border: 0; cursor: pointer; }
.nwc-link:hover { text-decoration: underline; }
.nwc-note .nwc-link { margin-left: 8px; }
.nwc-guide { padding: 10px 14px; background: var(--paper-2); border: 1px solid var(--line-2); border-radius: 12px; }
.nwc-keep { white-space: nowrap; }
.nwc-guide-t { margin: 0 0 8px; font-size: 13px; font-weight: 600; color: var(--ink); text-wrap: balance; line-break: strict; }
/* 深色下输入框下面那一排标签压暗、降对比：底色比页面再深一点，字和图标用淡一档的墨色；浅色不动。悬停 / 展开时才回到正常墨色。 */
:root[data-theme='dark'] .nwc-bar { background: color-mix(in srgb, var(--paper) 70%, var(--paper-2)); border-color: color-mix(in srgb, var(--line-2) 70%, var(--paper)); }
:root[data-theme='dark'] .nwc-bar .nwc-chip { color: var(--ink-faint); }
:root[data-theme='dark'] .nwc-bar .nwc-chip .wb-ico { opacity: .75; }
:root[data-theme='dark'] .nwc-bar .nwc-chip:hover, :root[data-theme='dark'] .nwc-bar .nwc-chip[aria-expanded='true'] { color: var(--ink-2); background: color-mix(in srgb, var(--paper-3) 70%, var(--paper)); }
:root[data-theme='dark'] .nwc-bar .nwc-chip.on { color: var(--azure-ink); }
@media (max-width: 760px) {
  .nwc { padding-top: 6vh; }
  .nwc-cn-row { grid-template-columns: 1fr; }
}
</style>
