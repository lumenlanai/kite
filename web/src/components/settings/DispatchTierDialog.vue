<script setup lang="ts">
// 新增 / 修改「派活分档」里的一档：名称、一句话用途（智能体按它选档）、智能体、模型、思考深度。
// 新档必须选好智能体；已经存着的档可以先不选（这一档暂时不能派活，表里会标出来）。
// 选项来自各台机器自报的清单；存的时候不判当下能不能用，下方如实列出这一档在每台机器上的情况。
import { computed, onMounted, ref, watch } from 'vue'
import KSelect from '../ui/KSelect.vue'
import { t } from '../../i18n'
import { effortLevelName, modelDisplayName } from '../../util/modelLabel'
import { useModelLabels } from '../../composables/useModelLabels'
import { splitTail } from '../../util/cjkText'
import {
  isRecommendedTierKey,
  storedTierDescription,
  tierAvailability,
  tierDescription,
  tierMissingReason,
  tierName,
  tierNameKey,
  type MachineOptions,
  type TierKey,
  type TierValues,
} from '../../api/dispatchPolicy'

const props = defineProps<{
  /** 新的自定义档为空串。 */
  tierKey: TierKey
  initial: TierValues | null
  /** 这一档已经存在账号里（可以先不选智能体）。 */
  saved: boolean
  /** 其它档位当前显示名，用来当场提示重名。 */
  otherNames: string[]
  machines: MachineOptions[]
  busy: boolean
  error: string
}>()
const emit = defineEmits<{ close: []; save: [values: TierValues] }>()

const NAME_MAX = 40
const DESC_MAX = 240

const dialog = ref<HTMLDialogElement>()
const builtin = computed(() => !!props.tierKey && isRecommendedTierKey(props.tierKey))
const label = ref(props.initial?.label ?? '')
const description = ref(props.tierKey ? tierDescription(props.tierKey, props.initial?.description) : props.initial?.description ?? '')
const agent = ref(props.initial?.agent ?? '')
const { labelsForAgent } = useModelLabels()
const model = ref(props.initial?.model ?? '')
const effort = ref(props.initial?.effort ?? '')
const touched = ref(false)

const union = (lists: string[][], current: string): string[] => {
  const out = [...new Set(lists.flat())]
  return current && !out.includes(current) ? [...out, current] : out
}
const agentChoices = computed(() => union([props.machines.flatMap((m) => m.agents.map((a) => a.agent))], props.initial?.agent ?? agent.value))
const rowsOfAgent = computed(() => props.machines.flatMap((m) => m.agents.filter((a) => a.agent === agent.value)))
const modelChoices = computed(() => union(rowsOfAgent.value.map((a) => a.models), model.value))
const effortChoices = computed(() => union(rowsOfAgent.value.map((a) => a.efforts), effort.value))
// 三个下拉的选项：智能体的空值项在已存档里是「先不选」，新档位里是不可选的提示。
const agentOptions = computed(() => [
  { value: '', label: props.saved ? t('dispatchPolicy.dialog.noAgent') : t('dispatchPolicy.dialog.pickAgent'), disabled: !props.saved },
  ...agentChoices.value.map((name) => ({ value: name, label: name })),
])
const modelOptions = computed(() => [
  { value: '', label: t('dispatchPolicy.agentDefault') },
  ...modelChoices.value.map((item) => ({ value: item, label: modelDisplayName(item, labelsForAgent(agent.value)) })),
])
const effortOptions = computed(() => [
  { value: '', label: t('dispatchPolicy.agentDefault') },
  ...effortChoices.value.map((item) => ({ value: item, label: effortLevelName(item) })),
])

// 换了智能体，原来选的模型与深度是别家的名字，不再适用。
watch(agent, (next, prev) => {
  if (next !== prev) {
    model.value = ''
    effort.value = ''
  }
})

const availability = computed(() => (agent.value ? tierAvailability({ agent: agent.value, model: model.value, effort: effort.value }, props.machines) : []))
const reason = tierMissingReason

const defaultLabel = computed(() => (builtin.value ? tierName(props.tierKey, '') : ''))
const shownLabel = computed(() => (props.tierKey ? tierName(props.tierKey, label.value.trim()) : label.value.trim()))
const nameError = computed(() => {
  const name = label.value.trim() || defaultLabel.value
  if (!name) return t('dispatchPolicy.dialog.nameRequired')
  if (props.otherNames.some((other) => tierNameKey(other) === tierNameKey(name))) return t('dispatchPolicy.dialog.nameTaken')
  return ''
})
const descError = computed(() => (description.value.trim() ? '' : t('dispatchPolicy.dialog.descRequired')))
const agentError = computed(() => (!agent.value && !props.saved ? t('dispatchPolicy.dialog.agentRequired') : ''))
const valid = computed(() => !nameError.value && !descError.value && !agentError.value)

const title = computed(() => {
  if (!props.tierKey) return t('dispatchPolicy.dialog.addTitle')
  if (!props.saved) return t('dispatchPolicy.dialog.newTitle', { name: shownLabel.value })
  return t('dispatchPolicy.dialog.editTitle', { name: shownLabel.value })
})

function save() {
  touched.value = true
  if (!valid.value || props.busy) return
  emit('save', {
    key: props.tierKey,
    label: label.value.trim(),
    description: storedTierDescription(props.tierKey, description.value, props.initial?.description),
    agent: agent.value,
    model: agent.value ? model.value : '',
    effort: agent.value ? effort.value : '',
  })
}
const lead = computed(() => splitTail(t('dispatchPolicy.dialog.lead')))
onMounted(() => dialog.value?.showModal())
</script>

<template>
  <Teleport to="body">
    <dialog ref="dialog" class="dtd" aria-labelledby="dtd-title" data-testid="dispatch-tier-dialog" @cancel.prevent="!busy && emit('close')">
      <h2 id="dtd-title">{{ title }}</h2>
      <p class="dtd-lead">{{ lead[0] }}<span class="nw">{{ lead[1] }}</span></p>
      <form novalidate @submit.prevent="save">
        <label>{{ t('dispatchPolicy.dialog.label') }}
          <input
            v-model="label"
            :maxlength="NAME_MAX"
            :placeholder="defaultLabel || t('dispatchPolicy.dialog.namePlaceholder')"
            :aria-invalid="touched && !!nameError"
            :aria-describedby="touched && nameError ? 'dtd-name-err' : undefined"
            data-testid="dtd-label"
          />
          <span v-if="touched && nameError" id="dtd-name-err" class="dtd-field-err" data-testid="dtd-name-error">{{ nameError }}</span>
        </label>
        <label>{{ t('dispatchPolicy.dialog.desc') }}
          <textarea
            v-model="description"
            rows="2"
            :maxlength="DESC_MAX"
            :placeholder="t('dispatchPolicy.dialog.descPlaceholder')"
            :aria-invalid="touched && !!descError"
            aria-describedby="dtd-desc-help"
            data-testid="dtd-desc"
          />
          <span id="dtd-desc-help" :class="touched && descError ? 'dtd-field-err' : 'dtd-help'">{{ touched && descError ? descError : t('dispatchPolicy.dialog.descHelp') }}</span>
        </label>
        <label>{{ t('dispatchPolicy.col.agent') }}
          <KSelect
            v-model="agent"
            :options="agentOptions"
            :label="t('dispatchPolicy.col.agent')"
            :aria-invalid="touched && !!agentError"
            :aria-describedby="touched && agentError ? 'dtd-agent-err' : undefined"
            testid="dtd-agent"
          />
          <span v-if="touched && agentError" id="dtd-agent-err" class="dtd-field-err">{{ agentError }}</span>
        </label>
        <div class="dtd-pair">
          <label>{{ t('dispatchPolicy.col.model') }}
            <KSelect v-model="model" :options="modelOptions" :label="t('dispatchPolicy.col.model')" :disabled="!agent" testid="dtd-model" />
          </label>
          <label>{{ t('dispatchPolicy.col.effort') }}
            <KSelect v-model="effort" :options="effortOptions" :label="t('dispatchPolicy.col.effort')" :disabled="!agent" testid="dtd-effort" />
          </label>
        </div>
        <p v-if="agent" class="dtd-note">{{ t('dispatchPolicy.dialog.defaultNote') }}</p>
        <p v-else-if="saved" class="dtd-note warn" data-testid="dtd-no-agent-note">{{ t('dispatchPolicy.dialog.noAgentNote') }}</p>
        <section v-if="agent" class="dtd-avail" data-testid="dtd-availability">
          <h3>{{ t('dispatchPolicy.dialog.availTitle') }}</h3>
          <p v-if="!availability.length" class="dtd-note">{{ t('dispatchPolicy.noMachines') }}</p>
          <ul v-else>
            <li v-for="m in availability" :key="m.machineId" :class="{ bad: !m.available }" :data-testid="`dtd-machine-${m.machineId}`">
              <span class="dtd-mname">{{ m.machineName }}</span>
              <span class="dtd-mstate">{{ m.available ? t('dispatchPolicy.available') : reason(m) }}</span>
            </li>
          </ul>
        </section>
        <p v-if="error" class="dtd-err" role="alert" data-testid="dtd-error">{{ error }}</p>
        <footer>
          <button type="button" :disabled="busy" data-testid="dtd-cancel" @click="emit('close')">{{ t('common.cancel') }}</button>
          <button type="submit" class="primary" :disabled="busy" data-testid="dtd-save">{{ busy ? t('dispatchPolicy.saving') : t('common.save') }}</button>
        </footer>
      </form>
    </dialog>
  </Teleport>
</template>

<style scoped>
.dtd { margin: auto; box-sizing: border-box; width: min(520px, calc(100vw - 24px)); max-height: calc(100dvh - 32px); overflow: auto; border: 1px solid var(--line); border-radius: 14px; padding: 22px; background: var(--paper); color: var(--ink); }
.dtd::backdrop { background: #0008; }
h2 { margin: 0 0 8px; font-size: 19px; }
h3 { margin: 0 0 6px; font-size: 13px; color: var(--ink-2); font-weight: 600; }
p { line-height: 1.6; text-wrap: pretty; line-break: strict; }
.dtd-lead { margin: 0 0 6px; color: var(--ink-2); font-size: 13px; }
.nw { white-space: nowrap; }
form { display: grid; gap: 12px; min-width: 0; }
label { display: grid; gap: 6px; min-width: 0; color: var(--ink-2); font-size: 12.5px; }
input, textarea { box-sizing: border-box; width: 100%; min-width: 0; padding: 8px 9px; border: 1px solid var(--line); border-radius: 7px; background: var(--paper-2); color: var(--ink); font: inherit; font-size: 13px; }
textarea { resize: vertical; min-height: 56px; line-height: 1.5; }
input:focus-visible, textarea:focus-visible, button:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
[aria-invalid='true']:not(.ksel) { border-color: var(--verm-ink, #c0392b); }
.ksel :deep(.ksel-btn[aria-invalid='true']) { border-color: var(--verm-ink, #c0392b); }
.dtd-help { color: var(--ink-faint); font-size: 12px; line-height: 1.5; }
.dtd-field-err { color: var(--verm-ink, #c0392b); font-size: 12px; line-height: 1.5; }
.dtd-pair { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 10px; }
.dtd-note { margin: 0; color: var(--ink-faint); font-size: 12px; }
.dtd-note.warn { color: var(--gold-ink); }
.dtd-avail { border-top: 1px solid var(--line-2); padding-top: 10px; }
.dtd-avail ul { display: grid; gap: 4px; margin: 0; padding: 0; list-style: none; }
.dtd-avail li { display: flex; justify-content: space-between; gap: 12px; font-size: 12.5px; }
.dtd-mname { min-width: 0; overflow-wrap: anywhere; color: var(--ink); }
.dtd-mstate { flex: none; color: var(--ink-2); }
.dtd-avail li.bad .dtd-mstate { color: var(--ink-faint); }
.dtd-err { margin: 0; color: var(--verm-ink, #c0392b); font-size: 12.5px; }
footer { display: flex; justify-content: flex-end; gap: 8px; margin-top: 4px; }
button { font: inherit; padding: 8px 14px; border: 1px solid var(--line); border-radius: 7px; background: var(--paper-2); color: var(--ink); cursor: pointer; }
button:disabled { opacity: .6; cursor: default; }
.primary { border-color: transparent; background: var(--azure); color: var(--on-accent); }
@media (max-width: 520px) { .dtd-pair { grid-template-columns: minmax(0, 1fr); } }
</style>
