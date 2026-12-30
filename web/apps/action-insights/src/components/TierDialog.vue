<script setup lang="ts">
// 新增 / 编辑一档。选项在弹框打开时才读；保存失败或冲突时弹框不关，已填的内容都在。
import { computed, onMounted, ref, watch } from 'vue'
import { KButton, KDialog, KPicker, type KiteApp } from '../../../../packages/kite-app-ui/src'
import { readTool } from '../api'
import { effortName, modelName, nameKey, storedDesc, tierDesc, tierName, type MachineOptions, type Policy, type Tier, type TierValues } from '../dispatch'
import { t } from '../i18n'

const props = defineProps<{ app: KiteApp; policy: Policy; tier: Tier; saved: boolean; busy: boolean }>()
const emit = defineEmits<{ close: []; save: [values: TierValues] }>()

const initial = props.tier
const label = ref(initial.label)
const description = ref(tierDesc(props.policy, initial.key, initial.description))
const agent = ref(initial.agent)
const model = ref(initial.model)
const effort = ref(initial.effort)
const touched = ref(false)
const machines = ref<MachineOptions[] | null>(null)
const optionsFailed = ref(false)

async function loadOptions() {
  optionsFailed.value = false
  try {
    machines.value = (await readTool<Policy>(props.app, 'kite_get_dispatch_policy', { includeOptions: true })).machines ?? []
  } catch {
    optionsFailed.value = true
  }
}
onMounted(loadOptions)

const union = (lists: (string[] | undefined)[], current: string) => [...new Set([...lists.flatMap((x) => x ?? []), current])].filter(Boolean)
const all = computed(() => (machines.value ?? []).flatMap((m) => m.agents ?? []))
const rows = computed(() => all.value.filter((a) => a.agent === agent.value))
const agents = computed(() => union([all.value.map((a) => a.agent)], agent.value).map((value) => ({ value, label: value })))
const models = computed(() => union(rows.value.map((a) => a.models), model.value).map((value) => {
  const named = rows.value.find((a) => a.modelLabels?.[value])?.modelLabels?.[value]
  return { value, label: modelName(value, named ?? (value === initial.model ? initial.modelLabel : '')) }
}))
const efforts = computed(() => union(rows.value.map((a) => a.modelEfforts?.[model.value] ?? a.efforts), effort.value).map((value) => ({ value, label: effortName(value) })))
// 换了智能体，原来选的模型与深度是别家的，不再适用。
watch(agent, () => { model.value = ''; effort.value = '' })

const fallbackName = computed(() => (initial.key ? tierName({ key: initial.key, label: '' }) : ''))
const errors = computed(() => {
  const name = label.value.trim() || fallbackName.value
  const taken = (props.policy.tiers ?? []).some((x) => x.key !== initial.key && nameKey(tierName(x)) === nameKey(name))
  return {
    name: !name ? t('dispatch.dialog.nameRequired') : taken ? t('dispatch.dialog.nameTaken') : '',
    desc: description.value.trim() ? '' : t('dispatch.dialog.descRequired'),
    agent: agent.value || props.saved ? '' : t('dispatch.dialog.agentRequired'),
  }
})
const problem = computed(() => (touched.value ? errors.value.name || errors.value.desc || errors.value.agent : ''))
const title = computed(() => (props.saved ? t('dispatch.dialog.edit', { name: tierName(initial) }) : t('dispatch.dialog.add')))

function save() {
  touched.value = true
  if (problem.value || props.busy) return
  emit('save', {
    key: initial.key, label: label.value.trim(), description: storedDesc(props.policy, initial.key, description.value),
    agent: agent.value, model: model.value, effort: effort.value,
  })
}
const close = () => { if (!props.busy) emit('close') }
</script>

<template>
  <KDialog :open="true" :title="title" :close-label="t('dispatch.close')" @close="close">
    <form id="tier-form" class="td-form" novalidate data-testid="tier-dialog" @submit.prevent="save">
      <label>{{ t('dispatch.col.name') }}
        <input v-model="label" maxlength="40" :placeholder="fallbackName || t('dispatch.dialog.namePlaceholder')" :aria-invalid="touched && !!errors.name" data-testid="tier-name" />
      </label>
      <label>{{ t('dispatch.dialog.desc') }}
        <textarea v-model="description" rows="2" maxlength="240" :placeholder="t('dispatch.dialog.descPlaceholder')" :aria-invalid="touched && !!errors.desc" data-testid="tier-desc" />
      </label>
      <div class="td-field"><span>{{ t('dispatch.col.agent') }}</span>
        <KPicker v-model="agent" :options="agents" :label="t('dispatch.col.agent')" :none="saved" :hint="!machines && !optionsFailed ? t('actionInsights.loading') : saved ? t('dispatch.dialog.noAgent') : t('dispatch.pickAgent')" :disabled="!machines" :aria-invalid="touched && !!errors.agent" />
      </div>
      <div class="td-pair">
        <div class="td-field"><span>{{ t('dispatch.col.model') }}</span>
          <KPicker v-model="model" :options="models" :label="t('dispatch.col.model')" none :hint="t('dispatch.dialog.inherit')" :disabled="!machines || !agent" />
        </div>
        <div class="td-field"><span>{{ t('dispatch.col.effort') }}</span>
          <KPicker v-model="effort" :options="efforts" :label="t('dispatch.col.effort')" none :hint="t('dispatch.dialog.inherit')" :disabled="!machines || !agent" />
        </div>
      </div>
      <p class="td-status" role="status" data-testid="tier-status">
        <template v-if="problem">{{ problem }}</template>
        <template v-else-if="optionsFailed">{{ t('dispatch.dialog.optionsFailed') }} <button type="button" class="k-link" @click="loadOptions">{{ t('actionInsights.retry') }}</button></template>
      </p>
    </form>
    <template #footer>
      <KButton :disabled="busy" @click="close">{{ t('dispatch.cancel') }}</KButton>
      <KButton variant="primary" type="submit" form="tier-form" :disabled="busy" data-testid="tier-save">{{ busy ? t('dispatch.saving') : t('dispatch.save') }}</KButton>
    </template>
  </KDialog>
</template>

<style scoped>
.td-form { display: grid; gap: 12px; }
.td-form label, .td-field { display: grid; gap: 5px; min-width: 0; color: var(--k-text-2); font-size: 12.5px; }
.td-form input, .td-form textarea { width: 100%; padding: 7px 10px; border: var(--k-bw) solid var(--k-line); border-radius: 8px; background: var(--k-bg); color: var(--k-text); font: inherit; font-size: 13px; }
.td-form textarea { min-height: 58px; resize: vertical; }
.td-form textarea:focus-visible { outline: 2px solid var(--k-ring); outline-offset: 2px; }
.td-form [aria-invalid='true'] { border-color: var(--k-bad-solid); }
.td-pair { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 10px; }
/* 位置一直留着：提示出现与消失都不顶开字段。 */
.td-status { height: 28px; margin: 0; overflow: hidden; color: var(--k-bad); font-size: 12.5px; line-height: 28px; white-space: nowrap; text-overflow: ellipsis; }
@media (max-width: 480px) { .td-pair { grid-template-columns: minmax(0, 1fr); } }
</style>
