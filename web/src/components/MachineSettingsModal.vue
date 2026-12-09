<script setup lang="ts">
// 机器设置弹窗（从 MachineTree 内联单列弹窗抽出重构）：宽两栏 + 左侧分区导航。
// 三区段：①可驱动智能体（含默认智能体——同属「谁能驱动」语义）②终端 ③安全工作区。
// 左导航项带当前值摘要（随编辑态实时变化），不进区段也能一眼总览；区段用 v-show 切换——
// 编辑态跨区段保留，且既有测试/自动化按 DOM 查询的锚点（.sc-agent-tog 等）恒在。
// 纯前端信息架构重构：保存/校验/Shell 闸态/目录浏览逻辑与拆出前逐字等价，不动 relay 契约。
import { computed, defineAsyncComponent, onMounted, ref, watch } from 'vue'
import DirPicker from './DirPicker.vue'
import DefaultFolderPicker from './DefaultFolderPicker.vue'
import DefaultAgentPicker from './DefaultAgentPicker.vue'
import CustomAgentRows from './CustomAgentRows.vue'
import KSelect from './ui/KSelect.vue'
import ConfirmDialog from './ConfirmDialog.vue'
import AnchoredPopover from './AnchoredPopover.vue'
import { AdminRunError, adminRunErrorText, createAdminRun } from '../api/adminRuns'
import { toastError } from '../composables/useToast'
import { useDecisionsStore } from '../stores/decisions'
import { useMachineActions } from '../composables/useMachineActions'
import { workspaceExample } from '../util/osCommands'
import { installSectionLocation } from '../util/agentInstall'
import { useAgentCatalog } from '../composables/useAgentCatalog'
import { useRouter } from 'vue-router'
import { machineAutoApproval, machinePermissionModes, noModeLabel, normalizeAgentPermissionMode } from '../util/agentPermissions'
import { t } from '../i18n'
import AgentKeyRow from './agentKey/AgentKeyRow.vue'
import { useAgentKeyStore } from '../stores/agentKey'
import { useFleetStore } from '../stores/fleet'
import { MACHINE_NAME_MAX } from '../util/machineName'
import { commitBasics } from '../util/machineDefaults'
import type { MessageKey } from '../i18n/messages'
import type { AgentCaps, AgentSandbox } from '../wire/events'
import type { Machine, SupportedAgent } from '../wire/view'

// 「支持全集(S)」由 relay 下发的 m.supportedAgents 提供（每项带本机已装标注 I），
// web 不再硬编码；旧 relay 未下发 supportedAgents 时，只列这台电脑上报的那几家。

// 只收机器编号，从机群快照实时取这台机器：机群每推一帧快照都会换一批新对象，弹窗开着时安装进度、密钥状态
// 等字段才会跟着变（持有打开那一刻的对象，要关掉重开才读得到新值）。表单的编辑态仍是打开时回显一次。
const props = defineProps<{ machineId: string }>()
const emit = defineEmits<{ close: []; upgrade: [] }>()

const fleet = useFleetStore()
const found = computed(() => fleet.machines.find((m) => m.id === props.machineId))
// 这台电脑在快照里没了（被移除），或打开时就不在快照里：弹窗收起；收起前用最后见到的那一份
// （从没见过就用一个空壳）把画面撑住，不抛空。
let lastSeen: Machine = found.value ?? { id: props.machineId, online: false, pending: 0, agents: [] }
const machine = computed<Machine>(() => found.value ?? lastSeen)
watch(found, (m) => {
  if (m) lastSeen = m
  else emit('close')
})
onMounted(() => { if (!found.value) emit('close') })

const machineActions = useMachineActions()

// ── 分区导航：单区段可见，摘要总览 ──
type SectionKey = 'name' | 'agents' | 'permissions' | 'shell' | 'workspaces'
const activeSection = ref<SectionKey>('agents')
function switchSection(k: SectionKey) {
  activeSection.value = k
}

// ── 编辑态（初始化 = 打开即回显该机现态，与拆出前 startScopeEdit 等价；组件按 v-if 挂载，每次打开全新初始化）──
// 勾选态(A) 真相源 = m.allowedAgents（非从可见 agents 反推）。空/缺 = 不限 → 全勾支持集。
const allowed = machine.value.allowedAgents ?? []
const scopeSel = ref<string[]>(
  allowed.length
    ? [...allowed]
    : (machine.value.supportedAgents?.map((s) => s.name) ?? machine.value.agents.map((a) => a.name)),
)
const scopeShell = ref(!!machine.value.shellAllowed) // 回显现态：智能体可以使用这台电脑的终端（授权范围里的 agent-shell）
const scopeDefaultAgent = ref(machine.value.defaultAgent ?? '') // [B9] 回显默认 agent（空=未设）
// 各 agent 默认权限档（机器级）：回显该机现态（agentPermissions），未配 / 档串已不在枚举内（旧配置）→ 'default'。
const permStored = machine.value.agentPermissions ?? {}
const permissionAgentNames = machine.value.supportedAgents?.map((agent) => agent.name) ?? machine.value.agents.map((agent) => agent.name)
const permSel = ref<Record<string, string>>(
  Object.fromEntries(
    permissionAgentNames.map((agent) => [agent, normalizeAgentPermissionMode(permStored[agent], machinePermissionModes(machine.value.agents, agent))]),
  ),
)
const defaultFolder = ref(machine.value.defaultWorkspace ?? '') // 默认工作目录（空=沿用机器自带）
const nameText = ref(machine.value.displayName ?? '') // 回显当前名称（空=使用主机名）
const scopeWs = ref((machine.value.workspaces ?? []).join('\n')) // 回显工作区前缀（空=不限）
const scopeErr = ref('')
const scopeSaving = ref(false)
const wsBrowsing = ref(false)

// 「可驱动智能体」行 = 支持全集(S) ⋈ 本机已装(I)。优先 relay 下发的 supportedAgents；
// 旧 relay 未下发时回落：只列这台电脑上报的（已装的）几家。
const scopeRows = computed<SupportedAgent[]>(() => {
  const m = machine.value
  if (m.supportedAgents?.length) return m.supportedAgents
  return m.agents.map((a) => ({ name: a.name, vendor: a.vendor, display: a.custom?.display || a.name, installed: a.installed !== false, version: a.version }))
})
// DeepSeek 密钥状态：每一行取自己的 keySupport.agentKey 投影；点按钮的去处按动作名分派。打开机器设置时请 relay 现问一次密钥保管应用。
const agentKey = useAgentKeyStore()
onMounted(() => void agentKey.refreshSupport())
const hasKeyRow = (r: SupportedAgent) => !!r.keySupport || r.keyResult?.code === 'none_needed'
// 支持全集全部进入权限设置；功能映射缺失只决定“能否编辑”，不再决定“是否出现”。
const permRows = computed(() =>
  scopeRows.value.map((agent) => ({
    agent: agent.name,
    vendor: agent.vendor,
    display: agent.display || agent.name,
    modes: machinePermissionModes(machine.value.agents, agent.name) ?? [],
    autoApproval: machineAutoApproval(machine.value.agents, agent.name),
  })),
)
// ── 沙箱支持：默认审批行末尾的操作位 ──
// 状态来自 machine.agents[].sandbox；点击经管理员授权通道执行登记好的模板，授权终端弹框与各种结局的呈现归通道自己。
// 操作位在每一行都占同样的位置，状态出现、消失、切换时行高与下拉的位置、宽度都不变；通道用不了时置灰，悬停说明原因。
const SANDBOX_ENABLE = 'sandbox_userns_enable'
const SANDBOX_DISABLE = 'sandbox_userns_disable'
const SANDBOX_ACTION: Record<AgentSandbox['state'], MessageKey> = {
  suggested: 'sandbox.action.suggested',
  enabled: 'sandbox.action.enabled',
  stale: 'sandbox.action.stale',
  failed: 'sandbox.action.failed',
}
const SANDBOX_TIP: Partial<Record<AgentSandbox['state'], MessageKey>> = { suggested: 'sandbox.tip.suggested', stale: 'sandbox.tip.stale' }
const CHANNEL_OFF: Record<string, MessageKey> = {
  platform_unsupported: 'adminRun.err.platform_unsupported',
  extra_auth: 'adminRun.err.extra_auth',
  sudo_missing: 'adminRun.err.sudo_missing',
  terminal_off: 'adminRun.err.shell_disabled',
}
interface SandboxView {
  state: AgentSandbox['state']
  busy: boolean
  label: MessageKey
  template: string
  /** 通道此刻用不了的原因（悬停说明用的词条）；空 = 能点。 */
  off: MessageKey | ''
  tip: MessageKey | ''
}
function sandboxOff(template: string, vendor: string): MessageKey | '' {
  const m = machine.value
  const unsupported: MessageKey = 'adminRun.err.admin_run_unsupported'
  if (!m.adminRun) return unsupported
  if (!m.adminRun.available) return CHANNEL_OFF[m.adminRun.reason ?? ''] ?? unsupported
  const tpl = m.adminRun.templates.find((x) => x.name === template)
  if (!tpl?.params.some((p) => p.name === 'agent' && p.values.includes(vendor))) return unsupported
  if (!m.online) return 'adminRun.err.machine_offline'
  if (m.adminRunActive) return 'adminRun.err.admin_run_busy'
  return ''
}
const sandboxViews = computed(() => {
  const out: Record<string, SandboxView> = {}
  const active = machine.value.adminRunActive
  for (const row of permRows.value) {
    const state = machine.value.agents.find((a) => a.name === row.agent)?.sandbox?.state
    if (!state) continue
    const template = state === 'enabled' || state === 'failed' ? SANDBOX_DISABLE : SANDBOX_ENABLE
    const mine = !!active && (active.template === SANDBOX_ENABLE || active.template === SANDBOX_DISABLE) && active.args?.agent === row.vendor
    out[row.agent] = {
      state,
      busy: mine,
      label: mine ? 'sandbox.action.busy' : SANDBOX_ACTION[state],
      template,
      off: mine ? '' : sandboxOff(template, row.vendor),
      tip: mine ? '' : (SANDBOX_TIP[state] ?? ''),
    }
  }
  return out
})
const sandboxStarting = ref(false)
const sandboxAsk = ref<{ vendor: string; display: string; state: AgentSandbox['state'] } | null>(null)
const sandboxRunId = ref('')
const SandboxTerminal = defineAsyncComponent(() => import('./AdminTerminalDialog.vue'))
// 授权终端弹框读的是等你决定里同一张卡：发起后卡一到就打开，状态随卡走。
const decisions = useDecisionsStore()
const sandboxRun = computed(() => (sandboxRunId.value ? decisions.items.find((d) => d.access?.admin?.runId === sandboxRunId.value)?.access?.admin : undefined))
async function startSandbox(vendor: string, template: string) {
  if (sandboxStarting.value) return
  sandboxStarting.value = true
  try {
    const created = await createAdminRun({ machineId: machine.value.id, template, args: { agent: vendor }, requestId: globalThis.crypto?.randomUUID?.() ?? `rq_${Date.now()}_${Math.round(Math.random() * 1e9)}` })
    sandboxRunId.value = created.runId
  } catch (e) {
    toastError(e instanceof AdminRunError ? adminRunErrorText(e.code, e.reason, t('adminRun.err.template_unavailable')) : t('adminRun.err.template_unavailable'))
  } finally {
    sandboxStarting.value = false
  }
}
function onSandbox(row: { vendor: string; display: string; agent: string }) {
  const v = sandboxViews.value[row.agent]
  if (!v || v.busy || v.off) return
  if (v.template === SANDBOX_DISABLE) sandboxAsk.value = { vendor: row.vendor, display: row.display, state: v.state }
  else void startSandbox(row.vendor, v.template)
}
function confirmSandboxOff() {
  const ask = sandboxAsk.value
  sandboxAsk.value = null
  if (ask) void startSandbox(ask.vendor, SANDBOX_DISABLE)
}
// 悬停 / 聚焦浮出说明：置灰时说原因，能点时说这一项是做什么的。
const sandboxTip = ref<{ agent: string; el: HTMLElement; text: string } | null>(null)
function showSandboxTip(row: { agent: string; display: string }, e: Event) {
  const v = sandboxViews.value[row.agent]
  const key = v?.off || v?.tip
  sandboxTip.value = key ? { agent: row.agent, el: e.currentTarget as HTMLElement, text: t(key, { agent: row.display }) } : null
}
// 默认 agent 候选 = 允许(A) ∩ 已装(I)：只有既允许又装了的才能当委派/起会话回落。
const defaultAgentCandidates = computed(() => {
  const installedNames = new Set(scopeRows.value.filter((r) => r.installed).map((r) => r.name))
  return scopeSel.value.filter((n) => installedNames.has(n))
})
// 这台电脑的终端现态（hello.AllowShell 上报）：默认可用；本机硬关闭或云鸢需要更新时不可用（原因见 shellOffReason）；
// 旧 daemon 没上报就如实说看不出，不冒充。与「允许智能体使用终端」勾选项互相独立。
const shellGateState = computed<'on' | 'off' | 'unknown'>(() => {
  const v = machine.value.shellEnabled
  return v === true ? 'on' : v === false ? 'off' : 'unknown'
})
const shellGateText = computed(() =>
  shellGateState.value === 'on'
    ? t('fleet.scope.shellGateOn')
    : shellGateState.value === 'off'
      ? t(machine.value.shellOffReason === 'update_required' ? 'fleet.scope.shellGateUpdate' : 'fleet.scope.shellGateLocalOff')
      : t('fleet.scope.shellGateUnknown'),
)
// 工作区前缀输入示例随该机真实 OS 自适应：Windows 盘符反斜杠 / 类 Unix 正斜杠；OS 未知给两形态。
const wsPlaceholder = computed(() => workspaceExample(machine.value.os))

// ── 左导航摘要（随编辑态实时变化，克制陈述事实）──
const wsCount = computed(
  () =>
    scopeWs.value
      .split('\n')
      .map((s) => s.trim())
      .filter(Boolean).length,
)
const installedCount = computed(() => scopeRows.value.filter((r) => r.installed).length)
const agentsSummary = computed(() =>
  t('fleet.scope.sum.agents', { allowed: scopeSel.value.length, installed: installedCount.value }),
)
const shellSummary = computed(() => (scopeShell.value ? t('fleet.scope.sum.shellGranted') : t('fleet.scope.sum.shellNotGranted')))
const wsSummary = computed(() =>
  wsCount.value ? t('fleet.scope.sum.wsN', { n: wsCount.value }) : t('fleet.scope.sum.wsAny'),
)
// 某个 agent 的放行档下拉项；无开关的 agent 只给一条「暂无可配置」并整个禁用。
const permOptions = (row: { modes: readonly { value: string; label: string }[]; autoApproval?: AgentCaps['autoApproval'] }) =>
  row.modes.length === 0
    ? [{ value: 'default', label: noModeLabel(row.autoApproval, 'fleet.scope.perm.unsupported') }]
    : row.modes.map((m) => ({ value: m.value, label: m.label }))
// 权限档导航摘要：定制数（非 'default' 的项数），全默认则如实说。
const permCustomCount = computed(
  () => permRows.value.filter((row) => row.modes.length && permSel.value[row.agent] !== 'default').length,
)
const permSummary = computed(() =>
  permCustomCount.value
    ? t('fleet.scope.perm.sum.n', { n: permCustomCount.value })
    : t('fleet.scope.perm.sum.all'),
)
const machineName = computed(
  () => machine.value.displayName || machine.value.hostname || machine.value.id,
)
// 导航项（标签 + 摘要）：在 script 侧组装，模板只渲染（vue-tsc 不吃模板内联类型断言）。
const nameSummary = computed(() => nameText.value.trim() || t('fleet.scope.sum.nameHost'))
const navItems = computed<{ key: SectionKey; label: string; summary: string }[]>(() => [
  { key: 'name', label: t('fleet.scope.nav.name'), summary: nameSummary.value },
  { key: 'agents', label: t('fleet.scope.agentsLabel'), summary: agentsSummary.value },
  { key: 'permissions', label: t('fleet.scope.perm.sec'), summary: permSummary.value },
  { key: 'shell', label: t('fleet.scope.shellSec'), summary: shellSummary.value },
  { key: 'workspaces', label: t('fleet.scope.nav.workspaces'), summary: wsSummary.value },
])

// ── 「未安装」的两种成因────────────────────────────────
//
// 🔴 它们此前是同一句话，而下一步完全相反：一种照着装就好，另一种装多少次都没用——
// 这台机器上的接入程序还不认识这一家，根本不会去找它。用户 2026-08-14 装好 CodeBuddy 与
// DeepSeek Harness 后两家都仍显示「未安装」，界面一个字都没解释。
function notProbed(agent: SupportedAgent): boolean {
  return !agent.installed && agent.detection === 'not_probed'
}

// 只有真的有一版在等着装，才给「更新接入程序」这个按钮——否则按下去什么也不会发生，
// 那比不给按钮更糟。没有待装版本时只说明情况。
const canOfferUpgrade = computed(
  () => !!machine.value.upgradePendingTarget && machine.value.owned !== false && machine.value.online,
)

// ── 就地重探────────────────────────────────────────────
//
// 装完回到同一个地方，看到的还是「未安装」，而重探入口藏在机群树的右键菜单里。
// 把它放到状态旁边：装完点一下，当场知道成没成。
const rescanning = ref(false)
const rescanState = ref<'' | 'done' | 'failed'>('')
async function rescanHere() {
  if (rescanning.value || !machine.value.online) return
  rescanning.value = true
  rescanState.value = ''
  try {
    await machineActions.rescan(machine.value)
    rescanState.value = 'done'
  } catch {
    rescanState.value = 'failed'
  } finally {
    rescanning.value = false
  }
}

// 装好了但还用不了的原因码 → 一句用户话；认不出的码不显示（不漏码）。
function agentStatusText(code: string): string {
  if (code === 'dsh_key_missing') return t('fleet.scope.status.keyMissing')
  if (code === 'dsh_update_required') return t('fleet.scope.status.updateRequired')
  return ''
}
// 这一行的安装进度只读快照里 daemon 上报的事实；安装、升级、重试都只在设备页的「编码工具」区做（一件事一个入口），
// 这里只如实说一句「正在安装 / 没装成」，并给同一个跳转。
function installPhase(agent: SupportedAgent): 'installing' | 'failed' | 'idle' {
  if (agent.install === 'installing' || agent.install === 'requested') return 'installing'
  if (agent.installState === 'preparing' || agent.installState === 'repairing' || agent.installState === 'updating') return 'installing'
  return agent.install === 'failed' || agent.installState === 'failed' ? 'failed' : 'idle'
}
// 安装表里的家，安装入口在设备页这台电脑的「编码工具」区：关掉弹框、跳过去。
const router = useRouter()
const { installableHere } = useAgentCatalog()
function openTools() {
  const id = machine.value.id
  emit('close')
  void router.push(installSectionLocation(id))
}
function toggleScopeAgent(name: string) {
  const i = scopeSel.value.indexOf(name)
  if (i >= 0) scopeSel.value.splice(i, 1)
  else scopeSel.value.push(name)
}
// 浏览器选中目录 → 去重追加一行到 scopeWs（前缀归一比对，与 relay/DirPicker 同口径），并收起浏览器。
function onAddWsPrefix(path: string) {
  const norm = (p: string) => {
    let s = p.replace(/\\/g, '/').replace(/\/+$/, '') // 反斜杠→正斜杠、去尾斜杠
    if (s.length >= 2 && s[1] === ':' && /[A-Za-z]/.test(s[0])) s = s.toLowerCase() // Windows 盘符整体小写比较
    return s
  }
  const cur = scopeWs.value
    .split('\n')
    .map((s) => s.trim())
    .filter(Boolean)
  if (!cur.some((p) => norm(p) === norm(path))) cur.push(path)
  scopeWs.value = cur.join('\n')
  wsBrowsing.value = false
}
async function submitScope() {
  const m = machine.value
  scopeErr.value = ''
  scopeSaving.value = true
  try {
    // 显式构 scope 列表：选中的 agent + （勾选「允许智能体使用终端」时）agent-shell。
    // 智能体用终端默认关，只认显式的 agent-shell；本人开终端不看它。
    // 名称：较现态有变更才 PATCH；空 = 恢复显示主机名。
    await commitBasics(machineActions, m, 'name', nameText.value)
    const agents = [...scopeSel.value]
    if (scopeShell.value) agents.push('agent-shell')
    await machineActions.setScope(m, agents)
    // 工作区前缀：每行一个、去空白空行；仅当较现态有变更才单独 PATCH（避免无谓审计 / 请求）。
    const ws = scopeWs.value
      .split('\n')
      .map((s) => s.trim())
      .filter(Boolean)
    const prev = m.workspaces ?? []
    const wsChanged = ws.length !== prev.length || ws.some((p, i) => p !== prev[i])
    if (wsChanged) await machineActions.setWorkspaces(m, ws)
    // 默认工作目录：在可访问目录保存之后提交（relay 按保存后的可访问目录校验）；较现态有变更才 PATCH。
    await commitBasics(machineActions, m, 'folder', defaultFolder.value)
    // [B9/] 默认 agent：仅取「允许且已装」候选内的值（去勾或未装的不能当默认）；较现态有变更才 PATCH。
    const nextDefault =
      scopeDefaultAgent.value && defaultAgentCandidates.value.includes(scopeDefaultAgent.value)
        ? scopeDefaultAgent.value
        : ''
    await commitBasics(machineActions, m, 'agent', nextDefault)
    // 各 agent 默认权限档（机器级）：'default' 不入库（= 原生默认）；较现态有变更才 PATCH（避免无谓审计）。
    const prevPerms = m.agentPermissions ?? {}
    const nextPerms: Record<string, string> = { ...prevPerms }
    for (const row of permRows.value) {
      if (!row.modes.length) continue
      const mode = permSel.value[row.agent]
      if (mode && mode !== 'default') nextPerms[row.agent] = mode
      else delete nextPerms[row.agent]
    }
    const permsChanged =
      Object.keys(nextPerms).length !== Object.keys(prevPerms).length ||
      Object.entries(nextPerms).some(([a, mode]) => prevPerms[a] !== mode)
    if (permsChanged) await machineActions.setAgentPermissions(m, nextPerms)
    emit('close')
  } catch (e) {
    scopeErr.value = (e as Error).message || t('fleet.scope.saveFailed')
  } finally {
    scopeSaving.value = false
  }
}
</script>

<template>
  <div class="ctx-mask" @click.self="emit('close')">
    <div class="ctx-dialog ms-dialog" role="dialog" aria-modal="true">
      <div class="ms-head">
        <span class="ttl">{{ t('fleet.scope.edit') }}</span>
        <span class="ms-mname mono">{{ machineName }}</span>
      </div>
      <!-- 凭证存储降级标注：headless 无 Secret Service，daemon 已自动回退 0600
           凭证文件（重启免重新授权）。诚实可观测 + 修复指引，金 wash「注意」语义、不当故障渲染。 -->
      <div v-if="machine.credFileFallback" class="ms-credwarn" data-testid="ms-credfallback">
        {{ t('fleet.scope.credFileFallback') }}
      </div>
      <div class="ms-body">
        <!-- 左侧分区导航：区段名 + 当前值摘要（随编辑态实时变化）。 -->
        <nav class="ms-nav" :aria-label="t('fleet.scope.edit')">
          <button
            v-for="s in navItems"
            :key="s.key"
            type="button"
            class="ms-nav-item"
            :class="{ on: activeSection === s.key }"
            :data-section="s.key"
            :aria-current="activeSection === s.key ? 'true' : undefined"
            @click="switchSection(s.key)"
          >
            <span class="ms-nav-lbl">{{ s.label }}</span>
            <span class="ms-nav-sum tnum">{{ s.summary }}</span>
          </button>
        </nav>
        <!-- 右侧内容区：v-show 切换（编辑态跨区段保留、DOM 锚点恒在），各自滚动。 -->
        <div class="ms-pane">
          <!-- ⓪ 基本设置：名称（空 = 显示主机名）、默认工作目录（选择，不手输）、默认智能体（选择）。与设备页右栏、智能体工具同一份数据。 -->
          <section v-show="activeSection === 'name'" class="ms-sec ms-basics">
            <div class="ms-basic">
              <label class="ms-basic-ttl" for="ms-name-input">{{ t('fleet.scope.nameLabel') }}</label>
              <p class="ms-basic-lead">{{ t('dev.edit.name.lead') }}</p>
              <input
                id="ms-name-input" v-model="nameText" class="ms-name-input" type="text" :maxlength="MACHINE_NAME_MAX"
                :placeholder="machine.hostname || machine.id" spellcheck="false" data-testid="ms-name-input"
              />
              <p class="ms-basic-hint" data-testid="ms-name-host">{{ machine.hostname ? t('dev.edit.name.hint', { host: machine.hostname }) : t('dev.edit.name.hintNoHost') }}</p>
            </div>
            <div class="ms-basic">
              <div class="ms-basic-ttl">{{ t('fleet.scope.defaultFolder') }}</div>
              <p class="ms-basic-lead">{{ t('dev.edit.folder.lead') }}</p>
              <p v-if="machine.defaultWorkspaceStale" class="ms-basic-warn" data-testid="ms-folder-stale">{{ t('dev.folder.stale') }}</p>
              <div class="ms-basic-pick"><DefaultFolderPicker v-model="defaultFolder" :machine="machine" /></div>
            </div>
            <!-- 默认 agent（[B9 真机验反馈]）：委派 / 起会话未指定时的回落，只能从「允许且已装」候选里选（随上方勾选实时变化）。 -->
            <div class="ms-basic scope-default">
              <div class="ms-basic-ttl">{{ t('fleet.scope.defaultAgent') }}</div>
              <p class="ms-basic-lead">{{ t('dev.edit.agent.lead') }}</p>
              <div class="ms-basic-pick"><DefaultAgentPicker v-model="scopeDefaultAgent" :machine="machine" :choices="defaultAgentCandidates" /></div>
            </div>
          </section>
          <!-- ① 可驱动智能体（含默认智能体）。 三态正交：勾选=允许(A)、徽标=已装(I)、行=支持(S)。 -->
          <section v-show="activeSection === 'agents'" class="ms-sec">
            <div class="scope-sec-lbl scope-sec-lbl-row">
              <span>{{ t('fleet.scope.agentsLabel') }}</span>
              <!-- 装完就在原地点一下，不必再回机群树右键菜单去找。 -->
              <button
                type="button"
                class="sc-rescan"
                data-testid="sc-rescan"
                :disabled="rescanning || !machine.online"
                :title="machine.online ? '' : t('fleet.scope.rescanOffline')"
                @click="rescanHere"
              >
                {{ rescanning ? t('fleet.scope.rescanBusy') : t('fleet.scope.rescan') }}
              </button>
            </div>
            <p v-if="!machine.online" class="sc-rescan-note" data-testid="sc-rescan-offline">
              {{ t('fleet.scope.rescanOffline') }}
            </p>
            <p v-else-if="rescanState === 'done'" class="sc-rescan-note" data-testid="sc-rescan-done">
              {{ t('fleet.scope.rescanDone') }}
            </p>
            <p v-else-if="rescanState === 'failed'" class="sc-rescan-note warn" data-testid="sc-rescan-failed">
              {{ t('fleet.scope.rescanFailed') }}
            </p>
            <div class="scope-agents">
              <div v-for="r in scopeRows" :key="r.name" class="sc-agent" :class="{ notinst: !r.installed }">
                <div class="sc-agent-hd">
                  <button
                    type="button"
                    class="sc-agent-tog"
                    :class="{ on: scopeSel.includes(r.name) }"
                    role="checkbox"
                    :aria-checked="scopeSel.includes(r.name)"
                    :data-agent="r.name"
                    @click="toggleScopeAgent(r.name)"
                  >
                    <span class="sc-box" aria-hidden="true"></span>
                    <span class="sc-name">{{ r.name }}</span>
                  </button>
                  <span v-if="r.installed" class="sc-inst yes" data-installed="1">
                    {{ t('fleet.scope.installed') }}<span v-if="r.version" class="sc-ver mono"> {{ r.version }}</span>
                  </span>
                  <!-- 这台机器上的接入程序还不认识这一家：装了也不会被发现，安装命令给了反而误导。 -->
                  <template v-else-if="notProbed(r)">
                    <span class="sc-inst unknown" data-detection="not_probed">{{ t('fleet.scope.notProbed') }}</span>
                  </template>
                  <template v-else>
                    <span v-if="installPhase(r) === 'installing'" class="sc-inst busy" data-install="installing" :data-testid="`sc-installing-${r.name}`">
                      <i class="sc-spin" aria-hidden="true"></i>{{ t('fleet.scope.installing') }}
                    </span>
                    <span v-else class="sc-inst no" data-installed="0" data-detection="probed">{{ installPhase(r) === 'failed' ? t('fleet.scope.installFailed') : t('fleet.scope.notInstalled') }}</span>
                    <!-- 安装表里的家（含 DeepSeek）：安装 / 重试都到设备页这台电脑的「编码工具」区做。 -->
                    <button
                      v-if="installableHere(r.vendor, machine.os)"
                      type="button"
                      class="sc-inst-link sc-inst-act"
                      :data-testid="`sc-open-tools-${r.name}`"
                      @click="openTools"
                    >
                      {{ t('install.section') }}
                    </button>
                  </template>
                </div>
                <!-- 装好了但还用不了：一行提示色的原因。需要密钥只说原因、没有按钮；需要更新才给「更新云鸢」。 -->
                <!-- DeepSeek：relay 给了密钥状态就用同一套说法与按钮（填写 / 更换 / 停止使用 / 更新云鸢…）；给了 keySupport 却没有 agentKey 是「暂时查不到」，不给填写与更换；整个没给才回到下面只说一句话。 -->
                <div v-if="r.installed && hasKeyRow(r)" class="sc-inst-hint sc-keyrow" :data-testid="`sc-key-${r.name}`">
                  <AgentKeyRow :agent="r" :machine-id="machine.id" @upgrade="emit('upgrade')" />
                </div>
                <div v-else-if="r.installed && r.status && agentStatusText(r.status)" class="sc-inst-hint sc-status" :data-status="r.status" :data-testid="`sc-status-${r.name}`">
                  {{ agentStatusText(r.status) }}
                  <button v-if="r.status === 'dsh_update_required' && canOfferUpgrade" type="button" class="sc-inst-link sc-inst-act" data-testid="sc-status-upgrade" @click="emit('upgrade')">
                    {{ t('fleet.scope.notProbedAction') }}
                  </button>
                </div>
                <div v-if="notProbed(r)" class="sc-inst-hint" :data-testid="`sc-not-probed-${r.name}`">
                  {{ t('fleet.scope.notProbedHint') }}
                  <button
                    v-if="canOfferUpgrade"
                    type="button"
                    class="sc-inst-link"
                    data-testid="sc-not-probed-upgrade"
                    @click="emit('upgrade')"
                  >
                    {{ t('fleet.scope.notProbedAction') }}
                  </button>
                </div>
                <div v-if="!r.installed && scopeSel.includes(r.name)" class="sc-inst-hint">
                  {{ t('fleet.scope.allowedNotInstalledHint') }}
                </div>
              </div>
            </div>
            <CustomAgentRows :machine="machine" />
            <div class="desc">{{ t('fleet.scope.editHint') }}</div>
          </section>
          <!-- ② 各 agent 默认权限档（机器级）：Agent 全集来自 Relay；「默认」= 跟随原生行为、不入库。
               无权限开关或 Web 尚无能力映射时照常成行，下拉禁用并明确说明。 -->
          <section v-show="activeSection === 'permissions'" class="ms-sec">
            <div class="scope-sec-lbl">{{ t('fleet.scope.perm.sec') }}</div>
            <div class="scope-perms">
              <div v-for="row in permRows" :key="row.agent" class="sc-perm" :data-agent="row.agent">
                <span class="sc-perm-name mono">{{ row.agent }}</span>
                <KSelect
                  v-model="permSel[row.agent]"
                  class="sc-perm-sel"
                  :data-agent="row.agent"
                  :options="permOptions(row)"
                  :label="row.agent"
                  :disabled="row.modes.length === 0"
                  :testid="`ms-perm-${row.agent}`"
                />
                <span class="sc-perm-extra" :data-testid="`sandbox-slot-${row.agent}`">
                  <button
                    v-if="sandboxViews[row.agent]"
                    type="button"
                    class="sc-sandbox"
                    :class="{ quiet: sandboxViews[row.agent].busy || sandboxViews[row.agent].state === 'enabled' || sandboxViews[row.agent].state === 'failed', off: !!sandboxViews[row.agent].off }"
                    :aria-disabled="sandboxViews[row.agent].busy || !!sandboxViews[row.agent].off ? 'true' : undefined"
                    :data-state="sandboxViews[row.agent].busy ? 'busy' : sandboxViews[row.agent].state"
                    :data-testid="`sandbox-${row.agent}`"
                    @click="onSandbox(row)"
                    @mouseenter="showSandboxTip(row, $event)"
                    @focus="showSandboxTip(row, $event)"
                    @mouseleave="sandboxTip = null"
                    @blur="sandboxTip = null"
                  >{{ t(sandboxViews[row.agent].label) }}</button>
                </span>
              </div>
            </div>
            <div class="desc">{{ t('fleet.scope.perm.hint') }}</div>
            <AnchoredPopover :open="!!sandboxTip" :anchor="sandboxTip?.el ?? null" placement="bottom-end" :width="300" role="tooltip" initial-focus="none" :restore-focus="false" testid="sandbox-tip" @close="sandboxTip = null">
              <span class="sc-sandbox-tip">{{ sandboxTip?.text }}</span>
            </AnchoredPopover>
            <ConfirmDialog
              :open="!!sandboxAsk"
              :title="t('sandbox.off.title', { agent: sandboxAsk?.display ?? '' })"
              :message="sandboxAsk?.state === 'failed' ? t('sandbox.off.body.failed', { agent: sandboxAsk?.display ?? '' }) : t('sandbox.off.body.enabled', { agent: sandboxAsk?.display ?? '' })"
              :confirm-label="t('sandbox.off.confirm')"
              :cancel-label="t('sandbox.off.cancel')"
              data-testid="sandbox-off-confirm"
              @confirm="confirmSandboxOff"
              @cancel="sandboxAsk = null"
            />
            <SandboxTerminal v-if="sandboxRun" :machine-name="machineName" :admin="sandboxRun" @close="sandboxRunId = ''" />
          </section>
          <!-- ③ 终端：这台电脑的终端现态（三态，位置固定）+ 是否开放给智能体的勾选项。 -->
          <section v-show="activeSection === 'shell'" class="ms-sec">
            <div class="scope-sec-lbl">{{ t('fleet.scope.shellSec') }}</div>
            <div class="shell-gate" :class="`gate-${shellGateState}`" data-testid="shell-gate-state">
              <span class="gd"></span>{{ shellGateText }}
            </div>
            <label class="scope-shell">
              <input type="checkbox" :checked="scopeShell" @change="scopeShell = ($event.target as HTMLInputElement).checked" />
              <span>{{ t('fleet.scope.shell') }}</span>
            </label>
            <div class="desc scope-shell-hint">{{ t('fleet.scope.shellHint') }}</div>
          </section>
          <!-- ④ 安全工作区：每行一个前缀，空=不限目录；示例随该机 OS 自适应，与新建终端联动。 -->
          <section v-show="activeSection === 'workspaces'" class="ms-sec">
            <div class="scope-ws">
              <div class="scope-sec-lbl">{{ t('fleet.scope.workspaces') }}</div>
              <textarea
                v-model="scopeWs"
                class="scope-ws-input mono"
                rows="4"
                spellcheck="false"
                :placeholder="wsPlaceholder"
              ></textarea>
              <!-- 浏览添加目录：复用新建终端的目录选择器，浏览该机真实目录树选中即追加。离线机置灰。 -->
              <button
                type="button"
                class="ws-browse"
                :disabled="!machine.online"
                :title="machine.online ? '' : t('fleet.scope.workspacesBrowseOffline')"
                @click="wsBrowsing = true"
              >
                {{ t('fleet.scope.workspacesBrowse') }}
              </button>
              <div class="desc">{{ t('fleet.scope.workspacesHint') }}</div>
              <!-- modal 聚焦目录选择器：不传 prefixes=不受约束（这里正是在「定义」前缀），可切盘符浏览整机。 -->
              <DirPicker v-if="wsBrowsing" :machine-id="machine.id" modal @select="onAddWsPrefix" @close="wsBrowsing = false" />
            </div>
          </section>
        </div>
      </div>
      <div class="ms-foot">
        <div v-if="scopeErr" class="rename-err">{{ scopeErr }}</div>
        <div class="acts">
          <button class="btn ghost" @click="emit('close')">{{ t('common.cancel') }}</button>
          <button class="btn ok" :disabled="scopeSaving" @click="submitScope">
            {{ scopeSaving ? t('common.save') + '…' : t('common.save') }}
          </button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
/* 基本设置：每项 标题 → 说明 → 控件，与设备页单项弹框（MachineBasicsDialog）同一观感。 */
.ms-basic + .ms-basic { margin-top: 18px; padding-top: 18px; border-top: 1px solid var(--line); }
.ms-basic-ttl { display: block; font-size: 14px; font-weight: 600; color: var(--ink); }
.ms-basic-lead { margin: 4px 0 10px; font-size: 13px; line-height: 1.65; color: var(--ink-2); word-break: keep-all; overflow-wrap: anywhere; text-wrap: pretty; }
.ms-basic-hint { margin: 8px 0 0; font-size: 12px; line-height: 1.6; color: var(--ink-faint); overflow-wrap: anywhere; }
.ms-basic-warn { margin: 0 0 10px; padding: 9px 12px; font-size: 12.5px; line-height: 1.6; color: var(--ink); background: color-mix(in srgb, var(--warn-ink, #b7791f) 10%, transparent); border-radius: 8px; }
.ms-basic-pick { margin: 0 -10px; }
.ms-name-input { display: block; width: 100%; box-sizing: border-box; padding: 10px 12px; font: inherit; font-size: 15px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; transition: border-color .15s, box-shadow .15s; }
.ms-name-input:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
/* 弹窗壳：与 MachineTree 各小弹窗同源观感（.ctx-mask/.ctx-dialog 范式），仅本弹窗放宽为两栏。 */
.ctx-mask {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.32);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: var(--z-dialog);
}
.ctx-dialog.ms-dialog {
  width: min(720px, 94vw);
  /* 固定高度（非 max-height）：区段切换/展开不改变弹窗外形，导航与页脚位置稳定，内容区自滚。 */
  height: min(600px, 88vh);
  display: flex;
  flex-direction: column;
  overflow: hidden;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 0; /* 头/体/脚各自控 padding，别沿用窄弹窗的整体内边距 */
  box-shadow: 0 12px 40px rgba(0, 0, 0, 0.18);
}
.ms-head {
  display: flex;
  align-items: baseline;
  gap: 10px;
  padding: 16px 22px 12px;
  border-bottom: 1px solid var(--line);
  flex: none;
}
/* 凭证存储降级标注：金 wash 注意语义。 */
.ms-credwarn {
  flex: none;
  margin: 10px 22px 0;
  padding: 7px 11px;
  font-size: 11.5px;
  line-height: 1.55;
  color: var(--gold-ink);
  background: var(--gold-wash);
  border: 1px solid var(--gold-line);
  border-radius: 7px;
}
.ms-head .ttl {
  font-size: 15px;
  font-weight: 600;
  color: var(--ink);
}
.ms-mname {
  font-family: var(--mono);
  font-size: 12.5px;
  color: var(--ink-2);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ms-body {
  flex: 1;
  display: flex;
  min-height: 0;
}
/* 左导航：区段名 + 摘要总览。当前区段用品牌淡底（语义=所在位置，非唤醒）。 */
.ms-nav {
  width: 190px;
  flex: none;
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding: 10px 8px;
  border-right: 1px solid var(--line);
  overflow-y: auto;
}
.ms-nav-item {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 3px;
  padding: 9px 11px;
  border: 0;
  border-radius: 8px;
  background: transparent;
  font-family: inherit;
  text-align: left;
  cursor: pointer;
}
.ms-nav-item:hover {
  background: var(--paper-2);
}
.ms-nav-item.on {
  background: var(--azure-wash);
}
.ms-nav-lbl {
  font-size: 13px;
  font-weight: 600;
  color: var(--ink-2);
}
.ms-nav-item.on .ms-nav-lbl {
  color: var(--azure-strong);
}
.ms-nav-sum {
  font-size: 12px;
  color: var(--ink-faint);
}
.ms-pane {
  flex: 1;
  min-width: 0;
  overflow-y: auto;
  padding: 16px 22px 18px;
}
.ms-foot {
  flex: none;
  padding: 10px 22px 14px;
  border-top: 1px solid var(--line);
}
.ms-foot .acts {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
  margin-top: 8px;
}
.ms-foot .rename-err {
  font-size: 12px;
  color: var(--vermilion);
}
.btn {
  font-size: 13px;
  padding: 7px 16px;
  border-radius: 8px;
  cursor: pointer;
  font-family: inherit;
  border: 1px solid var(--line);
  background: var(--paper-2);
  color: var(--ink-2);
}
.btn.ok {
  background: var(--azure);
  border-color: var(--azure);
  color: var(--on-accent);
}
.btn.ok:disabled {
  opacity: 0.6;
  cursor: not-allowed;
}
.desc {
  font-size: 13px;
  color: var(--ink-2);
  line-height: 1.6;
  margin-bottom: 14px;
}
/* ── 以下区段内样式自 MachineTree 弹窗原样迁移（类名/语义不变）── */
.scope-sec-lbl {
  font-size: 13px;
  font-weight: 600;
  color: var(--ink);
  margin-bottom: 7px;
}
.scope-agents {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-bottom: 12px;
}
.sc-agent {
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.sc-agent-hd {
  display: flex;
  align-items: center;
  gap: 9px;
  flex-wrap: wrap;
}
/* 勾选=允许(A)，走品牌主色（长空青），语义与 sc-chip.on 一致。 */
.sc-agent-tog {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  padding: 3px 5px 3px 3px;
  background: transparent;
  border: 0;
  cursor: pointer;
  color: var(--ink);
}
.sc-box {
  width: 15px;
  height: 15px;
  border: 1.5px solid var(--line-2);
  border-radius: 4px;
  background: var(--paper);
  flex: none;
}
.sc-agent-tog.on .sc-box {
  border-color: var(--azure);
  background: var(--azure);
  box-shadow: inset 0 0 0 2px var(--paper);
}
.sc-name {
  font-family: var(--mono);
  font-size: 13px;
}
.sc-agent.notinst .sc-name {
  color: var(--ink-faint);
}
/* 已装=松石绿（在位/成功）；未装=次要中性。徽标只承载 I 语义，不用唤醒色。 */
.sc-inst {
  font-size: 12px;
}
.sc-inst.yes {
  color: var(--teal);
}
.sc-inst.no {
  color: var(--ink-faint);
}
/* 「这台机器认不出它」与「找过了没装」是两种事，配色也别混：后者是中性缺席，
   前者要提示这里有个需要处理的落差。 */
.sc-inst.unknown {
  color: var(--gold);
}
/* 正在安装：次要字色 + 转圈，与「已装」同位；装好了但用不了的原因用提示色（和「认不出」同一级），不用警示红。 */
.sc-inst.busy {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  color: var(--ink-2);
}
.sc-spin {
  width: 10px;
  height: 10px;
  border-radius: 50%;
  border: 1.5px solid var(--azure-soft);
  border-top-color: var(--azure);
  animation: sc-spin 0.9s linear infinite;
}
@keyframes sc-spin {
  to {
    transform: rotate(360deg);
  }
}
@media (prefers-reduced-motion: reduce) {
  .sc-spin {
    animation: none;
  }
}
.sc-inst-hint.sc-keyrow {
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.sc-inst-hint.sc-status {
  color: var(--gold-ink);
}
.sc-inst-link[disabled] {
  color: var(--ink-faint);
  cursor: default;
  text-decoration: none;
}
.scope-sec-lbl-row {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
}
.sc-rescan {
  font-size: 12px;
  color: var(--azure);
  background: transparent;
  border: 0;
  padding: 0;
  cursor: pointer;
  text-decoration: underline;
}
.sc-rescan[disabled] {
  color: var(--ink-faint);
  cursor: default;
  text-decoration: none;
}
.sc-rescan-note {
  margin: 0 0 8px;
  font-size: 12px;
  color: var(--ink-faint);
}
.sc-rescan-note.warn {
  color: var(--gold);
}
.sc-ver {
  color: var(--ink-2);
}
.sc-inst-link {
  font-size: 12px;
  color: var(--azure);
  background: transparent;
  border: 0;
  padding: 0;
  cursor: pointer;
  text-decoration: underline;
}
/* 这一行里的动作按钮：点按范围加大到指尖可点（≥28px 高），负外距让版面保持原样；放在 .sc-inst-link 之后，不被它的 padding: 0 盖掉。 */
.sc-inst-link.sc-inst-act {
  padding: 7px 8px;
  margin: -7px -8px;
}
.sc-inst-hint {
  margin-left: 24px;
  font-size: 12px;
  color: var(--ink-faint);
}
/* 各 agent 默认权限档：vendor 名 + 档位 select，一行一项克制排布。 */
.scope-perms {
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-bottom: 12px;
}
.sc-perm {
  display: flex;
  align-items: center;
  gap: 10px;
}
.sc-perm-name {
  width: 76px;
  flex: none;
  font-size: 13px;
  color: var(--ink);
}
.sc-perm-sel {
  flex: 1;
  min-width: 0;
}
/* 行末操作位：每一行都有、宽度固定，平时为空；状态变化只改里面的字，行高与下拉的位置、宽度不动。 */
.sc-perm-extra {
  flex: none;
  box-sizing: border-box;
  width: 120px;
  display: flex;
  align-items: center;
  justify-content: flex-end;
  height: 32px;
}
.sc-sandbox {
  max-width: 100%;
  font-size: 12px;
  line-height: 15px;
  max-height: 30px;
  overflow: hidden;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  text-align: right;
  color: var(--azure);
  background: transparent;
  border: 0;
  padding: 0;
  cursor: pointer;
}
.sc-sandbox.quiet {
  color: var(--ink-faint);
}
.sc-sandbox[data-state='busy'],
.sc-sandbox.off {
  cursor: not-allowed;
}
.sc-sandbox.off {
  color: var(--ink-faint);
  opacity: 0.7;
}
.sc-sandbox-tip {
  display: block;
  font-size: 12px;
  line-height: 1.5;
  color: var(--ink);
}
/* 允许智能体使用终端的勾选项：金色提示突出谨慎。 */
.scope-shell {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 13px;
  color: var(--ink);
  margin: 4px 0 6px;
  cursor: pointer;
}
.scope-shell input {
  cursor: pointer;
}
.scope-shell-hint {
  color: var(--gold-ink) !important;
  font-size: 12px !important;
  margin-bottom: 6px;
}
/* 这台电脑的终端现态：三态点 + 一句现况。 */
.shell-gate {
  display: flex;
  align-items: center;
  gap: 7px;
  font-size: 12px;
  color: var(--ink-faint);
  margin-bottom: 6px;
}
.shell-gate .gd {
  width: 7px;
  height: 7px;
  border-radius: 999px;
  flex: none;
  background: var(--line);
}
.shell-gate.gate-on .gd {
  background: var(--teal);
}
.shell-gate.gate-off .gd {
  background: var(--gold);
}
.shell-gate.gate-off {
  color: var(--gold-ink);
}
/* 工作区前缀编辑。宽布局下不再需要区段顶部分隔线（分区已由导航承担）。 */
.scope-ws-input {
  width: 100%;
  box-sizing: border-box;
  font-size: 12.5px;
  color: var(--ink);
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 8px 11px;
  resize: vertical;
  margin-bottom: 6px;
}
.scope-ws-input:focus {
  outline: none;
  border-color: var(--azure);
}
.ws-browse {
  font-size: 12px;
  font-family: inherit;
  color: var(--ink-2);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 6px 11px;
  cursor: pointer;
  margin-bottom: 6px;
}
.ws-browse:hover:not(:disabled) {
  color: var(--azure);
  border-color: var(--azure-soft);
}
.ws-browse:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
/* 窄视口（≤720px）降级：上下结构，导航横排可滚，摘要收起。 */
@media (max-width: 720px) {
  .sc-perm-extra {
    width: 96px;
  }
  .ctx-dialog.ms-dialog {
    width: 94vw;
    max-height: 90vh;
  }
  .ms-body {
    flex-direction: column;
  }
  .ms-nav {
    width: auto;
    flex-direction: row;
    overflow-x: auto;
    overflow-y: hidden;
    border-right: 0;
    border-bottom: 1px solid var(--line);
    padding: 8px;
  }
  .ms-nav-item {
    flex: none;
  }
  .ms-nav-sum {
    display: none;
  }
}
</style>
