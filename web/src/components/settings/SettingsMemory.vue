<script setup lang="ts">
/**
 * 记忆设置。
 *
 * 一个开关（**只管上下文层**——事实层没有开关，只能逐条改删）、
 * 一个按机器分组的智能体单选、节奏三选一、以及上次跑了多久 / 读了多少条。
 *
 * 🔴 **不许悄悄跑**：提炼烧的是用户自己的订阅额度，用了多少必须看得见。
 *
 * 控件出处：开关抄 `SettingsSayHi.vue` 的 `.sh-toggle`（34×20，
 * 开 `--azure` + `--on-accent` 钮，关 `--paper-3` + `--line` 边 + `--ink-faint` 钮）——
 * 使用已有的开关组件。智能体矩阵按机器分组、
 * 离线组压暗，抄 `SettingsApproval.vue`。
 */
import { computed, onMounted, ref } from 'vue'
import { useFleetStore } from '../../stores/fleet'
import { useNowTick } from '../../util/clock'
import { formatElapsed } from '../../util/format'
import { memoryLastRunText } from '../../util/memoryLastRun'
import { installedApprovalAgents as installedAgents } from '../../util/approvalSummary'
import type { Machine } from '../../wire/view'
import { t } from '../../i18n'
import {
  fetchMemoryContext,
  saveMemorySettings,
  type MemorySettings,
} from '../../api/memory'
import { kiteCap } from '@lumenlanai/kite-web/hooks'

// 「由谁来整理」是固定说明、不按机器选（内网团队版：固定用本人工作空间）。
const teamEd = kiteCap('memoryTeamCard')
const emit = defineEmits<{ (e: 'summary', on: boolean | 'error'): void }>()

const fleet = useFleetStore()
const settings = ref<MemorySettings | null>(null)
const loading = ref(true)
const failed = ref(false)
const saving = ref(false)
const error = ref('')
/** 关掉时问一句「已经读出来的要不要一起清掉」，不替用户决定。 */
const askPurge = ref(false)

function machineLabel(machine: Machine): string {
  return machine.displayName?.trim() || machine.hostname?.trim() || t('memory.unnamedMachine')
}

const groups = computed(() =>
  fleet.machines
    .filter((machine) => machine.owned !== false)
    .map((machine) => ({
      machineId: machine.id,
      label: machineLabel(machine),
      online: machine.online,
      agents: installedAgents(machine),
    }))
    .filter((group) => group.agents.length > 0),
)

const contextEnabled = computed({
  get: () => settings.value?.contextEnabled ?? false,
  set: (value: boolean) => {
    if (!settings.value) return
    settings.value.contextEnabled = value
    // 关掉时先问，别顺手把已经读出来的清了——那是不可逆的。
    if (!value) askPurge.value = true
    else void persist()
  },
})

const currentAgentKey = computed(() =>
  settings.value?.agentMachineId && settings.value.agent
    ? `${settings.value.agentMachineId} ${settings.value.agent}`
    : '',
)

// 正在整理：与记忆页同一个事实、同一句话。
const nowTick = useNowTick()
const digesting = computed(() => Boolean(settings.value?.digestStartedAt))
const digestElapsed = computed(() => {
  const started = Date.parse(settings.value?.digestStartedAt ?? '')
  if (!Number.isFinite(started)) return ''
  return formatElapsed(nowTick.value - started)
})

// 「上次整理」那一行的口径收敛在 util 里——记忆页也显示同一行，
// 两边各写一遍的结果一定是两边慢慢说得不一样。
const lastRunText = computed(() => memoryLastRunText(settings.value))

async function load() {
  loading.value = true
  failed.value = false
  try {
    const context = await fetchMemoryContext()
    settings.value = context.settings
    emit('summary', context.enabled)
  } catch {
    failed.value = true
    emit('summary', 'error')
  } finally {
    loading.value = false
  }
}

onMounted(load)

async function persist(purgeOnDisable = false) {
  const value = settings.value
  if (!value) return
  saving.value = true
  error.value = ''
  try {
    settings.value = await saveMemorySettings({
      contextEnabled: value.contextEnabled,
      agentMachineId: value.agentMachineId,
      agent: value.agent,
      cadence: value.cadence,
      revision: value.revision,
      purgeOnDisable,
    })
    emit('summary', settings.value.contextEnabled)
  } catch {
    error.value = t('settings.memory.saveFailed')
    await load()
  } finally {
    saving.value = false
  }
}

async function resolvePurge(purge: boolean) {
  askPurge.value = false
  await persist(purge)
}

async function pickAgent(machineId: string, agent: string) {
  if (!settings.value) return
  settings.value.agentMachineId = machineId
  settings.value.agent = agent
  await persist()
}

async function pickCadence(cadence: MemorySettings['cadence']) {
  if (!settings.value) return
  settings.value.cadence = cadence
  await persist()
}

</script>

<template>
  <div class="mset" data-testid="settings-memory">
    <!-- ① 事实层：说清它一直记着，以及为什么没有开关。 -->
    <section class="mset-card">
      <h3>{{ t('settings.memory.factsLead') }}</h3>
      <p>{{ t('settings.memory.factsDetail') }}</p>
    </section>

    <div v-if="loading" class="mset-state" data-testid="memory-settings-loading">{{ t('memory.loading') }}</div>
    <div v-else-if="failed" class="mset-state error" data-testid="memory-settings-failed">
      <span>{{ t('memory.loadFailed') }}</span>
      <button type="button" @click="load">{{ t('sayHi.retry') }}</button>
    </div>

    <template v-else-if="settings">
      <!-- ② 上下文层：一个开关。 -->
      <section class="mset-card">
        <div class="mset-head">
          <div>
            <h3>{{ t('settings.memory.contextLead') }}</h3>
            <p>{{ t('settings.memory.contextDetail') }}</p>
          </div>
          <label class="mset-toggle">
            <input
              v-model="contextEnabled"
              type="checkbox"
              :disabled="saving"
              data-testid="memory-context-toggle"
              :aria-label="t('settings.memory.contextLead')"
            />
            <span></span>
          </label>
        </div>

        <div v-if="askPurge" class="mset-purge" data-testid="memory-purge-ask">
          <span>{{ t('settings.memory.purgeAsk') }}</span>
          <button type="button" class="btn" data-testid="memory-purge-yes" @click="resolvePurge(true)">
            {{ t('settings.memory.purgeYes') }}
          </button>
          <button type="button" class="btn" data-testid="memory-purge-no" @click="resolvePurge(false)">
            {{ t('settings.memory.purgeNo') }}
          </button>
        </div>
      </section>

      <!-- ③ 由谁来整理：按机器分组，离线组压暗。 -->
      <section v-if="settings.contextEnabled && teamEd" class="mset-card" data-testid="memory-agent-team">
        <h3>{{ t('settings.memory.agent') }}</h3>
        <p class="mset-note">{{ t('team.sd.mem.agentTeam') }}</p>
      </section>
      <section v-else-if="settings.contextEnabled" class="mset-card">
        <h3>{{ t('settings.memory.agent') }}</h3>
        <p class="mset-note">{{ t('settings.memory.agentHint') }}</p>
        <p v-if="!currentAgentKey" class="mset-warn" data-testid="memory-agent-none">
          {{ t('settings.memory.agentNone') }}
        </p>
        <div class="mset-machines">
          <section
            v-for="group in groups"
            :key="group.machineId"
            class="mset-machine"
            :class="{ offline: !group.online }"
          >
            <header>
              <span class="mset-machine-name">{{ group.label }}</span>
              <span class="mset-status" :class="{ online: group.online }">
                {{ group.online ? t('sayHi.online') : t('sayHi.offline') }}
              </span>
            </header>
            <label
              v-for="agent in group.agents"
              :key="`${group.machineId}-${agent}`"
              class="mset-agent"
              :data-testid="`memory-agent-${group.machineId}-${agent}`"
            >
              <input
                type="radio"
                name="memory-agent"
                :checked="currentAgentKey === `${group.machineId} ${agent}`"
                :disabled="saving || !group.online"
                @change="pickAgent(group.machineId, agent)"
              />
              <span>{{ agent }}</span>
            </label>
          </section>
        </div>
      </section>

      <!-- ④ 节奏 + 上次跑的实情。 -->
      <section v-if="settings.contextEnabled" class="mset-card">
        <h3>{{ t('settings.memory.cadence') }}</h3>
        <div class="mset-cadence">
          <label
            v-for="option in (['manual', 'daily', 'idle'] as const)"
            :key="option"
            class="mset-cadence-item"
            :class="{ on: settings.cadence === option }"
            :data-testid="`memory-cadence-${option}`"
          >
            <input
              type="radio"
              name="memory-cadence"
              :checked="settings.cadence === option"
              :disabled="saving"
              @change="pickCadence(option)"
            />
            <span>{{ t(`settings.memory.cadence.${option}`) }}</span>
          </label>
        </div>

        <!-- 记忆页提供整理操作。设置页也显示整理状态。 -->
        <div class="mset-run" data-testid="memory-last-run">
          <span class="mset-run-label">{{ t('settings.memory.lastRun') }}</span>
          <span
            v-if="digesting"
            class="mset-run-detail"
            data-testid="memory-digest-running"
          >{{ t('memory.digest.running', { duration: digestElapsed }) }}</span>
          <span v-else class="mset-run-detail">{{ lastRunText }}</span>
        </div>
      </section>

      <p v-if="error" class="mset-error" data-testid="memory-settings-error">{{ error }}</p>
    </template>
  </div>
</template>

<style scoped>
.mset { display: flex; flex-direction: column; gap: 10px; }
.mset-card {
  padding: 13px 15px;
  border: 1px solid var(--line);
  border-radius: 10px;
  background: var(--paper-2);
}
.mset-card h3 { margin: 0 0 6px; font-size: 13.5px; font-weight: 600; color: var(--ink); }
.mset-card p { margin: 0; color: var(--ink-2); font-size: 12.5px; line-height: 1.65; }
.mset-head { display: flex; align-items: flex-start; gap: 14px; }
.mset-head > div { flex: 1 1 auto; min-width: 0; }
.mset-note { margin-top: 4px !important; color: var(--ink-faint) !important; }
.mset-warn { margin-top: 8px !important; color: var(--ink-faint) !important; }

/* 开关：抄 SettingsSayHi 的 .sh-toggle，34×20。 */
.mset-toggle { position: relative; flex: none; width: 34px; height: 20px; }
.mset-toggle input { position: absolute; inset: 0; z-index: 1; margin: 0; cursor: pointer; opacity: 0; }
.mset-toggle span {
  position: absolute;
  inset: 0;
  border: 1px solid var(--line);
  border-radius: 999px;
  background: var(--paper-3);
  transition: 0.15s ease;
}
.mset-toggle span::after {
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
.mset-toggle input:checked + span { border-color: var(--azure); background: var(--azure); }
.mset-toggle input:checked + span::after { transform: translateX(14px); background: var(--on-accent); }
.mset-toggle input:focus-visible + span { outline: 2px solid var(--azure); outline-offset: 2px; }
.mset-toggle input:disabled + span { opacity: 0.5; }

.mset-purge {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 9px;
  margin-top: 12px;
  padding: 9px 11px;
  border: 1px solid var(--gold-line);
  border-radius: 9px;
  color: var(--ink-2);
  font-size: 12.5px;
}
.mset-purge > span { flex: 1 1 200px; }

.mset-machines { display: flex; flex-direction: column; gap: 8px; margin-top: 10px; }
.mset-machine { border: 1px solid var(--line); border-radius: 9px; padding: 8px 10px; }
.mset-machine.offline { opacity: 0.55; }
.mset-machine header { display: flex; align-items: baseline; gap: 8px; margin-bottom: 4px; }
.mset-machine-name { font-size: 12.5px; font-weight: 600; color: var(--ink); }
.mset-status { color: var(--ink-faint); font-size: 11px; }
.mset-status.online { color: var(--teal); }
.mset-agent {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 4px 2px;
  font-size: 12.5px;
  color: var(--ink);
  cursor: pointer;
}
.mset-agent input { accent-color: var(--azure); }

.mset-cadence { display: flex; flex-wrap: wrap; gap: 8px; margin-top: 8px; }
.mset-cadence-item {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 5px 11px;
  border: 1px solid var(--line);
  border-radius: 999px;
  font-size: 12.5px;
  color: var(--ink-2);
  cursor: pointer;
}
.mset-cadence-item.on { border-color: var(--azure-soft); background: var(--azure-wash); color: var(--azure-ink); }
.mset-cadence-item input { accent-color: var(--azure); }

.mset-run {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 10px;
  margin-top: 12px;
  padding-top: 11px;
  border-top: 1px solid var(--line-2);
  font-size: 12.5px;
}
.mset-run-label { color: var(--ink-faint); }
.mset-run-detail { flex: 1 1 auto; min-width: 0; color: var(--ink-2); }
.mset-state { padding: 22px 12px; color: var(--ink-faint); font-size: 12.5px; text-align: center; }
.mset-state.error { display: flex; align-items: center; justify-content: center; gap: 10px; color: var(--vermilion); }
.mset-state button {
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 5px 10px;
  background: var(--paper-2);
  color: var(--ink-2);
  font: inherit;
  cursor: pointer;
}
.mset-error { margin: 0; color: var(--vermilion); font-size: 12.5px; }
</style>
