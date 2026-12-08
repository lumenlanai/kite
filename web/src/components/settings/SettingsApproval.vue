<script setup lang="ts">
// 设置·默认审批：机器 × 智能体矩阵，逐格选起会话时的审批档。
//
// 起会话默认就带各家的自动审批档（daemon factoryPermissionModes），远程操控不必逐条点同意；这里是
// 让用户按机器、按智能体改掉那个默认的地方——某台机器上的某个 agent 想更保守（只读 / 先出计划）或更
// 放开（无护栏）都在同一屏改完，不用逐台机器开机器设置（用户 2026-07-24 反馈）。
//
// 数据与机器设置弹窗里的「各 agent 默认权限档」同源（machine.agentPermissions，同一 PATCH 接口）：
// 两处改的是同一份配置，谁后保存谁生效。
import { computed, inject, ref, watch } from 'vue'
import { useFleetStore } from '../../stores/fleet'
import { useSettingsUiStore } from '../../stores/settingsUi'
import { useMachineActions } from '../../composables/useMachineActions'
import KSelect from '../ui/KSelect.vue'
import { settingsFootSlot } from './footActions'
import { machineAutoApproval, machinePermissionModes, noModeLabel, normalizeAgentPermissionMode } from '../../util/agentPermissions'
import { countCustomApprovalModes, installedApprovalAgents as installedAgents } from '../../util/approvalSummary'
import type { AgentCaps } from '../../wire/events'
import type { Machine } from '../../wire/view'
import { t } from '../../i18n'

const emit = defineEmits<{ summary: [value: number] }>()
const fleet = useFleetStore()
const settingsUi = useSettingsUiStore()
const machineActions = useMachineActions()

const footSlot = inject(settingsFootSlot, null)
const footTarget = computed(() => footSlot?.value ?? null)
const actionsVisible = computed(() => !footTarget.value || settingsUi.activeTab === 'approval')

const saving = ref(false)
const saved = ref(false)
const error = ref('')
// draft 只记用户在本屏动过的格子：machineId → agent → 档位串。未动过的格子恒以服务端现态渲染，
// 避免把「还没读到的机器配置」当成用户选择写回去。
const draft = ref(new Map<string, string>())

interface ApprovalRow {
  agent: string
  mode: string
  modes: { value: string; label: string }[]
}

interface ApprovalGroup {
  machineId: string
  label: string
  online: boolean
  rows: ApprovalRow[]
}

function keyOf(machineId: string, agent: string): string {
  return `${machineId}\u0000${agent}`
}

function machineLabel(machine: Machine): string {
  return machine.displayName || machine.hostname || machine.id
}

// Agent 身份来自 Relay 下发的支持全集/安装态；没有审批能力映射也必须成行并明确禁用，不能因 Web
// 尚未认识新 Agent 就静默消失。


function storedMode(machine: Machine, agent: string): string {
  return normalizeAgentPermissionMode(machine.agentPermissions?.[agent], machinePermissionModes(machine.agents, agent))
}

const groups = computed<ApprovalGroup[]>(() =>
  fleet.machines
    .filter((machine) => machine.owned !== false)
    .map((machine) => ({
      machineId: machine.id,
      label: machineLabel(machine),
      online: machine.online,
      rows: installedAgents(machine).map((agent) => ({
        agent,
        mode: draft.value.get(keyOf(machine.id, agent)) ?? storedMode(machine, agent),
        autoApproval: machineAutoApproval(machine.agents, agent),
        modes: (machinePermissionModes(machine.agents, agent) ?? []).map((mode) => ({
          value: mode.value,
          label: mode.label,
        })),
      })),
    }))
    .filter((group) => group.rows.length > 0),
)

// 摘要 = 明确改掉出厂默认的格子数（选「默认」不算定制）。与侧栏摘要同一份口径，
// 见 util/approvalSummary.ts —— 它不依赖本面板是否挂载。
const customCount = computed(() => countCustomApprovalModes(fleet.machines))
const dirty = computed(() => draft.value.size > 0)

// 某个 agent 的放行档下拉项；无开关的 agent 只给一条「暂无可配置」并整个禁用。
function rowOptions(row: { modes: readonly { value: string; label: string }[]; autoApproval?: AgentCaps['autoApproval'] }) {
  return row.modes.length === 0
    ? [{ value: 'default', label: noModeLabel(row.autoApproval, 'settings.approval.unsupported') }]
    : row.modes.map((mode) => ({ value: mode.value, label: mode.label }))
}
function select(machineId: string, agent: string, mode: string) {
  const next = new Map(draft.value)
  next.set(keyOf(machineId, agent), mode)
  draft.value = next
  saved.value = false
  error.value = ''
}

async function save() {
  if (!dirty.value || saving.value) return
  saving.value = true
  error.value = ''
  saved.value = false
  try {
    // 只 PATCH 真被改过的机器；每台机器提交它当前全部非默认档（接口语义是整体替换）。
    const touched = new Set<string>()
    for (const key of draft.value.keys()) touched.add(key.slice(0, key.indexOf('\u0000')))
    for (const group of groups.value) {
      if (!touched.has(group.machineId)) continue
      const machine = fleet.machines.find((item) => item.id === group.machineId)
      if (!machine) continue
      // 保留未被当前 Web 认识的存量映射；只替换本页真正可编辑的 Agent，避免编辑 claude 时顺手
      // 擦掉由新版客户端写入的 future-cli 配置。
      const perms: Record<string, string> = { ...(machine.agentPermissions ?? {}) }
      for (const row of group.rows) {
        if (!row.modes.length) continue
        if (row.mode && row.mode !== 'default') perms[row.agent] = row.mode
        else delete perms[row.agent]
      }
      await machineActions.setAgentPermissions(machine, perms)
    }
    draft.value = new Map()
    saved.value = true
  } catch (reason) {
    error.value = (reason as Error).message || t('settings.approval.saveFailed')
  } finally {
    saving.value = false
  }
}

watch(customCount, (n) => emit('summary', n), { immediate: true })
</script>

<template>
  <div class="ap" data-testid="settings-approval">
    <section class="ap-card">
      <h3>{{ t('settings.approval.title') }}</h3>
      <p>{{ t('settings.approval.intro') }}</p>
      <p class="ap-note">{{ t('settings.approval.delegateNote') }}</p>
    </section>

    <section class="ap-card">
      <div class="ap-head">
        <h3>{{ t('settings.approval.matrix') }}</h3>
        <span class="ap-summary" data-testid="approval-summary">
          {{ customCount ? t('settings.approval.sumN', { n: customCount }) : t('settings.approval.sumAll') }}
        </span>
      </div>
      <div v-if="groups.length" class="ap-machines">
        <section v-for="group in groups" :key="group.machineId" class="ap-machine">
          <header>
            <span class="ap-machine-name">{{ group.label }}</span>
            <span class="ap-status" :class="{ online: group.online }">
              {{ group.online ? t('sayHi.online') : t('sayHi.offline') }}
            </span>
          </header>
          <label
            v-for="row in group.rows"
            :key="row.agent"
            class="ap-row"
            :data-testid="`approval-${group.machineId}-${row.agent}`"
          >
            <span class="ap-agent mono">{{ row.agent }}</span>
            <KSelect
              class="ap-select"
              :model-value="row.mode"
              :options="rowOptions(row)"
              :disabled="saving || row.modes.length === 0"
              :label="`${group.label} ${row.agent}`"
              :testid="`approval-sel-${group.machineId}-${row.agent}`"
              @update:model-value="select(group.machineId, row.agent, $event as string)"
            />
          </label>
        </section>
      </div>
      <div v-else class="ap-empty" data-testid="approval-empty">{{ t('settings.approval.empty') }}</div>
    </section>

    <Teleport v-if="actionsVisible" :to="footTarget ?? 'body'" :disabled="!footTarget">
      <div class="ap-actions" :class="{ 'in-foot': !!footTarget }">
        <span v-if="error" class="ap-error" role="alert">{{ error }}</span>
        <span v-else-if="saved" class="ap-saved" data-testid="approval-saved">{{ t('sayHi.saved') }}</span>
        <button
          type="button"
          class="ap-save"
          data-testid="approval-save"
          :disabled="saving || !dirty"
          @click="save"
        >
          {{ saving ? t('sayHi.saving') : t('common.save') }}
        </button>
      </div>
    </Teleport>
  </div>
</template>

<style scoped>
.ap {
  display: flex;
  flex-direction: column;
  gap: 12px;
}
.ap-card {
  padding: 14px 16px;
  border: 1px solid var(--line);
  border-radius: 12px;
  background: var(--paper-2);
}
.ap-card h3 {
  margin: 0;
  color: var(--ink);
  font-size: 13.5px;
  font-weight: 600;
}
.ap-card p {
  margin: 6px 0 0;
  color: var(--ink-2);
  font-size: 12.5px;
  line-height: 1.55;
}
.ap-note {
  color: var(--ink-faint) !important;
}
.ap-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 10px;
}
.ap-summary {
  flex: none;
  color: var(--ink-faint);
  font-size: 12px;
}
.ap-machines {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.ap-machine {
  overflow: hidden;
  border: 1px solid var(--line-2);
  border-radius: 9px;
  background: var(--paper);
}
.ap-machine header {
  display: flex;
  align-items: center;
  gap: 7px;
  padding: 8px 10px;
  border-bottom: 1px solid var(--line-2);
  background: var(--paper-3);
}
.ap-machine-name {
  color: var(--ink);
  font-size: 12.5px;
  font-weight: 600;
}
.ap-status {
  margin-left: auto;
  color: var(--ink-faint);
  font-size: 11px;
}
.ap-status.online {
  color: var(--teal-ink);
}
.ap-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  min-height: 42px;
  padding: 6px 10px;
  border-top: 1px solid var(--line-2);
}
.ap-row:first-of-type {
  border-top: 0;
}
.ap-agent {
  flex: 1 1 auto;
  min-width: 0;
  color: var(--ink-2);
  font-size: 12.5px;
}
.ap-select {
  flex: none;
  width: min(216px, 62%);
  min-width: 0;
  font-size: 12px;
  text-align: left;
  text-align-last: left;
}
/* 下拉自己的宽度规则（整行宽）比单一类名更具体，这里压回统一列宽。 */
.ap-row .ap-select { width: min(216px, 62%); }
.ap-empty {
  padding: 22px 12px;
  color: var(--ink-faint);
  font-size: 12.5px;
  text-align: center;
}
.ap-actions {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 10px;
  min-height: 32px;
}
.ap-actions.in-foot {
  width: 100%;
  min-height: 0;
}
.ap-error {
  margin-right: auto;
  color: var(--vermilion);
  font-size: 12px;
}
.ap-saved {
  color: var(--teal-ink);
  font-size: 12px;
}
.ap-save {
  padding: 6px 16px;
  border: 1px solid var(--azure);
  border-radius: 8px;
  background: var(--azure);
  color: var(--on-accent);
  font: inherit;
  font-size: 13px;
  cursor: pointer;
}
.ap-save:disabled {
  cursor: not-allowed;
  opacity: 0.5;
}
</style>
