<script setup lang="ts">
// 设置·自动问候：provider 真实 resetAt 窗口 + machine×agent 显式开关。
//
// 这里刻意不复用 MachineScope：授权范围变化不应偷偷打开/关闭问候。所有行默认关；只有本人机器且本机
// 已安装的 CLI 才能新开。若一个旧策略对应的 CLI 后来被卸载，仍保留已开行让用户关掉，避免“卸载后关不了”。
import { computed, inject, onMounted, ref } from 'vue'
import { useFleetStore } from '../../stores/fleet'
import { useSettingsUiStore } from '../../stores/settingsUi'
import { settingsFootSlot } from './footActions'
import {
  fetchAgentSayHi,
  isSayHiAgent,
  putAgentSayHi,
  type AgentSayHiConfig,
  type AgentSayHiLastRun,
  type AgentSayHiWindow,
  type SayHiAgent,
  type SayHiVendor,
} from '../../api/agentSayHi'
import {
  fetchSupportedAgents,
  mergeSupportedAgentCatalog,
  type SupportedAgentSummary,
} from '../../api/supportedAgents'
import type { Machine } from '../../wire/view'
import { t } from '../../i18n'
import { useAgentFactsStore } from '../../stores/agentFacts'
import { quotaReasonText, sayHiReasonText } from '../../util/agentCodeText'
import { formatDateTime } from '../../util/datetime'

const emit = defineEmits<{ summary: [value: number | 'error' | null] }>()
const fleet = useFleetStore()
const settingsUi = useSettingsUiStore()
const agentFacts = useAgentFactsStore()

// 保存按钮落在设置弹窗底部动作栏（与「关闭」同一行）。teleport 出去的节点不随本 tab 的 v-show 隐藏，
// 故显式只在本 tab 活动时渲染；没有动作栏（单独挂载本组件）时就地渲染。
const footSlot = inject(settingsFootSlot, null)
const footTarget = computed(() => footSlot?.value ?? null)
const actionsVisible = computed(() => !footTarget.value || settingsUi.activeTab === 'sayHi')

interface SayHiRow {
  key: string
  machineId: string
  machineLabel: string
  online: boolean
  agent: SayHiAgent
  display: string
  installed: boolean
  enabled: boolean
  schedulable: boolean
  // 这一家在这台电脑上提供不提供自动问候，只看这台电脑上报的能力：
  //   yes 提供；no 明确不提供（行照常列出并说明原因，不悄悄抹掉）；unknown 这台电脑没有说（版本较旧或还没读到），先不让新开。
  offer: 'yes' | 'no' | 'unknown'
  // no / unknown 时这一行要说的话。
  offerNote: string
  nextRunAt: string
}

interface SayHiGroup {
  machineId: string
  machineLabel: string
  online: boolean
  rows: SayHiRow[]
}

function machineLabel(machine: Machine): string {
  return machine.displayName || machine.hostname || machine.id
}

function keyOf(machineId: string, agent: SayHiAgent): string {
  return `${machineId}\u0000${agent}`
}

function splitKey(key: string): { machineId: string; agent: SayHiAgent } | null {
  const separator = key.indexOf('\u0000')
  if (separator <= 0) return null
  const machineId = key.slice(0, separator)
  const agent = key.slice(separator + 1)
  return isSayHiAgent(agent) ? { machineId, agent } : null
}

function installedAgents(machine: Machine): Set<SayHiAgent> {
  const names = machine.supportedAgents?.length
    ? machine.supportedAgents.filter((agent) => agent.installed).map((agent) => agent.name)
    : machine.agents.filter((agent) => agent.installed !== false).map((agent) => agent.name)
  return new Set(names.filter(isSayHiAgent))
}

const loading = ref(false)
const loaded = ref(false)
const saving = ref(false)
const dirty = ref(false)
const saved = ref(false)
const error = ref('')
const lastRun = ref<AgentSayHiLastRun | null>(null)
const nextRunAt = ref('')
const windows = ref(new Map<SayHiVendor, AgentSayHiWindow>())
// draft 只记“服务端原有行”或用户动过的行；未出现的 machine×agent 天然等价 enabled=false。
const draft = ref(new Map<string, boolean>())
const originalKeys = ref(new Set<string>())
const remoteCatalog = ref<SupportedAgentSummary[]>([])

const ownedMachines = computed(() => fleet.machines.filter((machine) => machine.owned !== false))

// Agent 身份目录：Relay 产品全集优先；机群快照覆盖滚动升级/接口暂不可用；旧策略引用最后兜底。
// 功能能力（额度说明、是否有可信窗口）与身份目录正交，新 Agent 即使没有专属文案也不会再消失。
const agentCatalog = computed(() => {
  const fleetCatalog = ownedMachines.value.flatMap((machine): SupportedAgentSummary[] => {
    if (machine.supportedAgents?.length) {
      return machine.supportedAgents.map((agent) => ({
        name: agent.name,
        vendor: agent.vendor,
        display: agent.display,
      }))
    }
    return machine.agents.map((agent) => ({
      name: agent.name,
      vendor: agent.vendor,
      display: agent.name,
    }))
  })
  const referenced = [...draft.value.keys()]
    .map(splitKey)
    .filter((item): item is { machineId: string; agent: SayHiAgent } => item !== null)
    .map(({ agent }) => ({ name: agent, vendor: agent, display: agent }))
  return mergeSupportedAgentCatalog(remoteCatalog.value, fleetCatalog, referenced)
})
const catalogByName = computed(() => new Map(agentCatalog.value.map((agent) => [agent.name, agent])))
const agentOrder = computed(() => new Map(agentCatalog.value.map((agent, index) => [agent.name, index])))

function offerOf(machineId: string, agent: SayHiAgent): Pick<SayHiRow, 'offer' | 'offerNote'> {
  const cap = agentFacts.of(machineId, agent).info?.caps?.sayHi
  if (cap?.offered === true) return { offer: 'yes', offerNote: '' }
  if (cap?.offered === false) return { offer: 'no', offerNote: sayHiReasonText(cap.reason) }
  return { offer: 'unknown', offerNote: t('sayHi.offerUnknown') }
}

// 额度读取说明：取任意一台本人电脑上这一家上报的额度能力；谁也没报就说暂无。
function quotaText(agent: string): string {
  for (const machine of ownedMachines.value) {
    const cap = agentFacts.of(machine.id, agent).info?.caps?.quota
    if (cap) return quotaReasonText(cap.read, cap.reason)
  }
  return quotaReasonText()
}
function quotaReadable(agent: string): boolean {
  return ownedMachines.value.some((machine) => agentFacts.of(machine.id, agent).info?.caps?.quota?.read === 'yes')
}

const rows = computed<SayHiRow[]>(() => {
  const byMachine = new Map(ownedMachines.value.map((machine) => [machine.id, machine]))
  const keys = new Set<string>()
  for (const machine of ownedMachines.value) {
    for (const agent of installedAgents(machine)) keys.add(keyOf(machine.id, agent))
  }
  // 旧策略对应 CLI 已卸载时仍展示；他人/已移除机器不展示，下一次整体替换 PUT 会清掉孤儿项。
  for (const key of draft.value.keys()) {
    const parsed = splitKey(key)
    if (parsed && byMachine.has(parsed.machineId)) keys.add(key)
  }

  return [...keys]
    .map((key): SayHiRow | null => {
      const parsed = splitKey(key)
      if (!parsed) return null
      const machine = byMachine.get(parsed.machineId)
      if (!machine) return null
      const installed = installedAgents(machine).has(parsed.agent)
      const metadata = catalogByName.value.get(parsed.agent)
      const vendor = metadata?.vendor ?? parsed.agent
      const window = windows.value.get(vendor)
      return {
        key,
        machineId: machine.id,
        machineLabel: machineLabel(machine),
        online: machine.online,
        agent: parsed.agent,
        display: metadata?.display ?? parsed.agent,
        installed,
        enabled: draft.value.get(key) ?? false,
        schedulable: window !== undefined,
        ...offerOf(parsed.machineId, parsed.agent),
        nextRunAt: window?.nextRunAt ?? '',
      }
    })
    .filter((row): row is SayHiRow => row !== null)
    .sort((a, b) => {
      const machineIndexA = ownedMachines.value.findIndex((machine) => machine.id === a.machineId)
      const machineIndexB = ownedMachines.value.findIndex((machine) => machine.id === b.machineId)
      if (machineIndexA !== machineIndexB) return machineIndexA - machineIndexB
      return (agentOrder.value.get(a.agent) ?? 999) - (agentOrder.value.get(b.agent) ?? 999)
    })
})

const groups = computed<SayHiGroup[]>(() => {
  const result: SayHiGroup[] = []
  for (const row of rows.value) {
    let group = result[result.length - 1]
    if (!group || group.machineId !== row.machineId) {
      group = {
        machineId: row.machineId,
        machineLabel: row.machineLabel,
        online: row.online,
        rows: [],
      }
      result.push(group)
    }
    group.rows.push(row)
  }
  return result
})

const enabledCount = computed(() => rows.value.filter((row) => row.enabled).length)
const summaryText = computed(() =>
  enabledCount.value ? t('settings.tab.sayHiSumOn', { n: enabledCount.value }) : t('settings.tab.sayHiSumOff'),
)

// 区域格式跟界面语言走、时区跟这台设备走：
// `Intl.DateTimeFormat(undefined, …)` 跟的是浏览器默认区域，不是用户在云鸢里选的语言。
function formatTimestamp(value: string): string {
  return formatDateTime(value, { month: 'short', hour12: undefined })
}

const lastRunStatus = computed(() => {
  if (!lastRun.value) return ''
  if (lastRun.value.status === 'succeeded') return t('sayHi.lastRunSucceeded')
  if (lastRun.value.status === 'failed') return t('sayHi.lastRunFailed')
  if (lastRun.value.status === 'claimed') return t('sayHi.lastRunRunning')
  return t('sayHi.lastRunUnknown')
})

const lastRunDetail = computed(() => {
  const run = lastRun.value
  if (!run) return ''
  const parts: string[] = []
  if (run.machineId) parts.push(fleet.machineLabel(run.machineId) || run.machineId)
  if (run.agent) parts.push(catalogByName.value.get(run.agent)?.display ?? run.agent)
  if (run.completedAt) parts.push(formatTimestamp(run.completedAt))
  else if (run.scheduleDate) parts.push(run.scheduleDate)
  return parts.join(' · ')
})

const lastRunReason = computed(() => {
  const code = lastRun.value?.errorCode
  if (!code) return ''
  if (code === 'agent_not_logged_in' || code === 'not_logged_in') return t('sayHi.reasonNotLoggedIn')
  if (code === 'quota_exhausted' || code === 'rate_limited') return t('sayHi.reasonQuota')
  if (code === 'deadline_exceeded' || code === 'timeout') return t('sayHi.reasonTimeout')
  if (code === 'agent_not_installed') return t('sayHi.reasonNotInstalled')
  if (code === 'unsupported_vendor' || code === 'unsafe_cli_version' || code === 'unsupported') {
    return t('sayHi.reasonUnsupported')
  }
  if (code === 'agent_unavailable' || code === 'unavailable' || code === 'daemon_disconnected') {
    return t('sayHi.reasonUnavailable')
  }
  if (code === 'temp_workspace_failed' || code === 'safe_config_failed') return t('sayHi.reasonPrepare')
  return t('sayHi.reasonFailed')
})

const validationError = computed(() => {
  if (enabledCount.value > 256) return t('sayHi.tooMany')
  return ''
})

function applyConfig(config: AgentSayHiConfig) {
  lastRun.value = config.lastRun ?? null
  nextRunAt.value = config.nextRunAt ?? ''
  windows.value = new Map(config.windows.map((window) => [window.vendor, window]))
  const next = new Map<string, boolean>()
  const originals = new Set<string>()
  for (const policy of config.policies) {
    const key = keyOf(policy.machineId, policy.agent)
    next.set(key, policy.enabled)
    originals.add(key)
  }
  draft.value = next
  originalKeys.value = originals
  dirty.value = false
  saved.value = false
  loaded.value = true
  emit('summary', config.policies.filter((policy) => policy.enabled).length)
}

async function load() {
  loading.value = true
  loaded.value = false
  error.value = ''
  saved.value = false
  emit('summary', null)
  try {
    const [config, catalog] = await Promise.all([
      fetchAgentSayHi(),
      fetchSupportedAgents().catch(() => []),
    ])
    remoteCatalog.value = catalog
    applyConfig(config)
  } catch (reason) {
    error.value = (reason as Error).message || t('sayHi.loadFailed')
    emit('summary', 'error')
  } finally {
    loading.value = false
  }
}

function touch() {
  dirty.value = true
  saved.value = false
}

function toggle(row: SayHiRow) {
  // 已卸载、不提供、或缺少可信 provider reset 周期的开关只允许从开→关（存量策略仍要关得掉）。
  if ((!row.installed || !row.schedulable || row.offer !== 'yes') && !row.enabled) return
  const next = new Map(draft.value)
  next.set(row.key, !row.enabled)
  draft.value = next
  touch()
  emit('summary', rows.value.filter((item) => item.enabled).length)
}

async function save() {
  error.value = ''
  saved.value = false
  if (validationError.value) {
    error.value = validationError.value
    return
  }
  saving.value = true
  try {
    const policies = rows.value
      .filter((row) => row.enabled || originalKeys.value.has(row.key))
      .map((row) => {
        return { machineId: row.machineId, agent: row.agent, enabled: row.enabled }
      })
    const result = await putAgentSayHi({
      policies,
    })
    applyConfig(result)
    saved.value = true
  } catch (reason) {
    error.value = (reason as Error).message || t('sayHi.saveFailed')
  } finally {
    saving.value = false
  }
}

onMounted(() => void load())
</script>

<template>
  <div class="sh" data-testid="settings-say-hi">
    <section class="sh-card sh-explain">
      <h3>{{ t('sayHi.title') }}</h3>
      <p>{{ t('sayHi.intro') }}</p>
      <p class="sh-warn">{{ t('sayHi.costWarning') }}</p>
      <p>{{ t('sayHi.dedupe') }}</p>
    </section>

    <section class="sh-card">
      <div class="sh-section-head">
        <div>
          <h3>{{ t('sayHi.schedule') }}</h3>
          <p>{{ t('sayHi.scheduleHint') }}</p>
        </div>
        <span class="sh-summary" data-testid="say-hi-summary">{{ summaryText }}</span>
      </div>
      <p class="sh-note">{{ t('sayHi.offlineHint') }}</p>
      <div v-if="lastRun || (nextRunAt && !dirty)" class="sh-run-summary" data-testid="say-hi-run-summary">
        <div v-if="lastRun">
          <span>{{ t('sayHi.lastRun') }}</span>
          <strong :class="{ failed: lastRun.status === 'failed' }">{{ lastRunStatus }}</strong>
          <small v-if="lastRunDetail">{{ lastRunDetail }}</small>
          <small v-if="lastRunReason" class="failed">{{ lastRunReason }}</small>
        </div>
        <div v-if="nextRunAt && !dirty">
          <span>{{ t('sayHi.nextRun') }}</span>
          <strong>{{ formatTimestamp(nextRunAt) }}</strong>
        </div>
      </div>
    </section>

    <div v-if="loading" class="sh-state" data-testid="say-hi-loading">{{ t('common.loading') }}</div>
    <div v-else-if="!loaded" class="sh-state error" data-testid="say-hi-load-error">
      <span>{{ error || t('sayHi.loadFailed') }}</span>
      <button type="button" :disabled="loading" @click="load">{{ t('sayHi.retry') }}</button>
    </div>

    <template v-else>
      <section class="sh-card">
        <h3>{{ t('sayHi.policies') }}</h3>
        <p class="sh-lead">{{ t('sayHi.policiesHint') }}</p>
        <div v-if="groups.length" class="sh-machines">
          <section v-for="group in groups" :key="group.machineId" class="sh-machine">
            <header>
              <span class="sh-machine-name">{{ group.machineLabel }}</span>
              <span class="sh-machine-id">{{ group.machineId }}</span>
              <span class="sh-status" :class="{ online: group.online }">
                {{ group.online ? t('sayHi.online') : t('sayHi.offline') }}
              </span>
            </header>
            <label
              v-for="row in group.rows"
              :key="row.key"
              class="sh-agent"
              :class="{ stale: !row.installed }"
              :data-testid="`say-hi-policy-${row.machineId}-${row.agent}`"
            >
              <span class="sh-agent-info">
                <span class="sh-agent-name">{{ row.display }}</span>
                <span v-if="!row.installed" class="sh-uninstalled">{{ t('sayHi.uninstalled') }}</span>
                <span
                  v-else-if="row.offer !== 'yes'"
                  class="sh-not-offered"
                  :data-offer="row.offer"
                  :data-testid="`say-hi-not-offered-${row.machineId}-${row.agent}`"
                >
                  {{ row.offerNote }}
                </span>
                <span
                  v-else-if="row.nextRunAt"
                  class="sh-next-inline"
                  :data-testid="`say-hi-next-${row.machineId}-${row.agent}`"
                >
                  {{ t('sayHi.nextRunInline', { time: formatTimestamp(row.nextRunAt) }) }}
                </span>
                <span v-else class="sh-unscheduled">{{ t('sayHi.waitingForReset') }}</span>
              </span>
              <span class="sh-toggle">
                <input
                  type="checkbox"
                  :checked="row.enabled"
                  :disabled="saving || ((!row.installed || !row.schedulable || row.offer !== 'yes') && !row.enabled)"
                  :aria-label="`${row.machineLabel} ${row.display}`"
                  @change="toggle(row)"
                />
                <span aria-hidden="true" />
              </span>
            </label>
          </section>
        </div>
        <div v-else class="sh-empty" data-testid="say-hi-empty">{{ ownedMachines.length ? t('sayHi.empty') : t('sayHi.noMachines') }}</div>
      </section>

      <section class="sh-card">
        <h3>{{ t('sayHi.quotaMatrix') }}</h3>
        <p class="sh-lead">{{ t('sayHi.quotaMatrixHint') }}</p>
        <div class="sh-matrix">
          <div
            v-for="agent in agentCatalog"
            :key="agent.name"
            class="sh-matrix-row"
            :data-testid="`say-hi-quota-${agent.name}`"
          >
            <span>{{ agent.display }}</span>
            <span :class="quotaReadable(agent.name) ? 'supported' : 'unsupported'">
              {{ quotaText(agent.name) }}
            </span>
          </div>
        </div>
      </section>

      <Teleport v-if="actionsVisible" :to="footTarget ?? 'body'" :disabled="!footTarget">
        <div class="sh-actions" :class="{ 'in-foot': !!footTarget }">
          <span v-if="error" class="sh-error" role="alert">{{ error }}</span>
          <span v-else-if="saved" class="sh-saved" data-testid="say-hi-saved">{{ t('sayHi.saved') }}</span>
          <button
            type="button"
            class="sh-save"
            data-testid="say-hi-save"
            :disabled="saving || !!validationError || !dirty"
            @click="save"
          >
            {{ saving ? t('sayHi.saving') : t('common.save') }}
          </button>
        </div>
      </Teleport>
    </template>
  </div>
</template>

<style scoped>
.sh {
  display: flex;
  flex-direction: column;
  gap: 12px;
}
.sh-card {
  padding: 14px 16px;
  border: 1px solid var(--line);
  border-radius: 12px;
  background: var(--paper-2);
}
.sh-card h3 {
  margin: 0;
  color: var(--ink);
  font-size: 13.5px;
  font-weight: 600;
}
.sh-card p {
  margin: 6px 0 0;
  color: var(--ink-2);
  font-size: 12.5px;
  line-height: 1.55;
}
.sh-explain .sh-warn {
  color: var(--vermilion);
  font-weight: 600;
}
.sh-section-head {
  display: flex;
  justify-content: space-between;
  gap: 12px;
  align-items: flex-start;
}
.sh-summary {
  flex: none;
  color: var(--ink-faint);
  font-size: 12px;
}
.sh-note {
  color: var(--ink-faint) !important;
}
.sh-validation {
  color: var(--vermilion) !important;
}
.sh-run-summary {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 8px;
  margin-top: 10px;
  padding-top: 10px;
  border-top: 1px solid var(--line-2);
}
.sh-run-summary > div {
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.sh-run-summary span,
.sh-run-summary small {
  color: var(--ink-faint);
  font-size: 11px;
}
.sh-run-summary small.failed {
  color: var(--verm-ink);
}
.sh-run-summary strong {
  color: var(--ink-2);
  font-size: 12px;
  font-weight: 600;
}
.sh-run-summary strong.failed {
  color: var(--vermilion);
}
.sh-lead {
  margin-bottom: 10px !important;
}
.sh-machines {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.sh-machine {
  overflow: hidden;
  border: 1px solid var(--line-2);
  border-radius: 9px;
  background: var(--paper);
}
.sh-machine header {
  display: flex;
  align-items: center;
  gap: 7px;
  padding: 8px 10px;
  border-bottom: 1px solid var(--line-2);
  background: var(--paper-3);
}
.sh-machine-name {
  color: var(--ink);
  font-size: 12.5px;
  font-weight: 600;
}
.sh-machine-id {
  min-width: 0;
  overflow: hidden;
  color: var(--ink-faint);
  font-family: var(--mono);
  font-size: 10.5px;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.sh-status {
  margin-left: auto;
  color: var(--ink-faint);
  font-size: 11px;
}
.sh-status.online {
  color: var(--teal-ink);
}
.sh-agent {
  display: flex;
  align-items: center;
  justify-content: space-between;
  min-height: 42px;
  padding: 0 10px;
  border-top: 1px solid var(--line-2);
  cursor: pointer;
}
.sh-agent:first-of-type {
  border-top: 0;
}
.sh-agent.stale {
  cursor: default;
}
.sh-agent-info {
  display: flex;
  min-width: 0;
  flex-direction: column;
  align-items: flex-start;
  gap: 2px;
  padding: 6px 8px 6px 0;
}
.sh-agent-name {
  color: var(--ink-2);
  font-size: 12.5px;
}
.sh-uninstalled {
  color: var(--ink-faint);
  font-size: 11px;
}
.sh-next-inline,
.sh-unscheduled {
  overflow: hidden;
  max-width: 100%;
  color: var(--ink-faint);
  font-size: 11px;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.sh-unscheduled {
  color: var(--verm-ink);
}
/* 「不提供自动问候」的说明可以换行——把原因说清楚比截断更重要。 */
.sh-not-offered {
  max-width: 100%;
  color: var(--ink-faint);
  font-size: 11px;
  line-height: 1.45;
}
.sh-toggle {
  position: relative;
  width: 34px;
  height: 20px;
  flex: none;
}
.sh-toggle input {
  position: absolute;
  inset: 0;
  z-index: 1;
  margin: 0;
  cursor: pointer;
  opacity: 0;
}
.sh-toggle input:disabled {
  cursor: not-allowed;
}
.sh-toggle span {
  position: absolute;
  inset: 0;
  border: 1px solid var(--line);
  border-radius: 999px;
  background: var(--paper-3);
  transition: 0.15s ease;
}
.sh-toggle span::after {
  position: absolute;
  top: 2px;
  left: 2px;
  width: 14px;
  height: 14px;
  border-radius: 50%;
  background: var(--ink-faint);
  content: '';
  transition: 0.15s ease;
}
.sh-toggle input:checked + span {
  border-color: var(--azure);
  background: var(--azure);
}
.sh-toggle input:checked + span::after {
  transform: translateX(14px);
  background: var(--on-accent);
}
.sh-toggle input:focus-visible + span {
  outline: 2px solid var(--azure);
  outline-offset: 2px;
}
.sh-toggle input:disabled + span {
  opacity: 0.5;
}
.sh-empty,
.sh-state {
  padding: 22px 12px;
  color: var(--ink-faint);
  font-size: 12.5px;
  text-align: center;
}
.sh-state.error {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 10px;
  color: var(--vermilion);
}
.sh-state button {
  border: 1px solid var(--line);
  border-radius: 7px;
  background: var(--paper-2);
  color: var(--ink-2);
  padding: 5px 10px;
  cursor: pointer;
}
.sh-matrix {
  margin-top: 10px;
  border-top: 1px solid var(--line-2);
}
.sh-matrix-row {
  display: grid;
  grid-template-columns: minmax(125px, 0.8fr) minmax(220px, 1.6fr);
  gap: 10px;
  padding: 7px 0;
  border-bottom: 1px solid var(--line-2);
  color: var(--ink-2);
  font-size: 11.5px;
}
.sh-matrix-row .supported {
  color: var(--teal-ink);
}
.sh-matrix-row .unsupported {
  color: var(--ink-faint);
}
.sh-actions {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  min-height: 32px;
  gap: 10px;
}
/* 落在设置弹窗底部动作栏里时不再自撑高度，与同行的「关闭」对齐。 */
.sh-actions.in-foot {
  min-height: 0;
  width: 100%;
}
.sh-actions.in-foot .sh-save {
  padding: 6px 16px;
}
.sh-error {
  margin-right: auto;
  color: var(--vermilion);
  font-size: 12px;
}
.sh-saved {
  color: var(--teal-ink);
  font-size: 12px;
}
.sh-save {
  border: 1px solid var(--azure);
  border-radius: 8px;
  background: var(--azure);
  color: var(--on-accent);
  padding: 7px 16px;
  font: inherit;
  font-size: 13px;
  cursor: pointer;
}
.sh-save:disabled {
  cursor: not-allowed;
  opacity: 0.5;
}
@media (max-width: 560px) {
  .sh-schedule-grid {
    grid-template-columns: 1fr;
  }
  .sh-matrix-row {
    grid-template-columns: 1fr;
    gap: 3px;
  }
  .sh-run-summary {
    grid-template-columns: 1fr;
  }
}
</style>
