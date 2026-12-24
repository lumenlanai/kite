<script setup lang="ts">
// 拉一位新成员入群 = 在选定的电脑上新开一个对话：电脑 → 智能体 → 模型 → 思考深度，加一栏「角色 / 要求」。
// 电脑、智能体、模型、深度用的是新建对话与「启动主持」同一套字段组件和同一份可选项（这台电脑上报的模型与档位、设置页的派活分档），
// 不另造清单；选了分档就一键带出智能体、模型、深度，自己再改哪一项以自己改的为准。
import './groupsTone.css'
import { computed, onMounted } from 'vue'
import { t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import MachineSelect from '../MachineSelect.vue'
import AgentSelect from '../AgentSelect.vue'
import EffortSlider from '../EffortSlider.vue'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import { modelOptionFor } from '../../api/modelOptions'
import { useRunOptionsStore } from '../../stores/runOptions'
import { useDispatchPolicyStore } from '../../stores/dispatchPolicy'
import { tierName, tierSummary } from '../../api/dispatchPolicy'
import { catalogOf, shownModelName } from '../../util/modelPick'
import type { NewMemberDraft } from './memberDraft'

defineProps<{ index: number; removable: boolean }>()
const draft = defineModel<NewMemberDraft>({ required: true })
const emit = defineEmits<{ remove: [] }>()
const g = (key: string, p?: TParams) => t(key as MessageKey, p)

const runOptions = useRunOptionsStore()
const policy = useDispatchPolicyStore()
onMounted(() => {
  void runOptions.ensure()
  void policy.load()
})

const modelRow = computed(() => modelOptionFor(runOptions.models, draft.value.machineId, draft.value.agent))
const effortRow = computed(() => runOptions.efforts.find((e) => e.machineId === draft.value.machineId && e.agent === draft.value.agent) ?? null)
// 下拉里的名字取 relay 给的目录项（显示名、厂商）：只写模型名，同名跨厂商时写「厂商 · 模型」；取值仍是完整规范键。
const modelCatalog = computed(() => catalogOf(modelRow.value?.models ?? [], modelRow.value?.modelOptions, modelRow.value?.modelLabels))
const modelOptions = computed<KOption[]>(() => [
  { value: '', label: g('groups.join.modelDefault') },
  ...modelCatalog.value.map((o) => ({ value: o.key, label: shownModelName(modelCatalog.value, o.key) })),
])
const effortStops = computed(() => {
  const row = effortRow.value
  if (!row) return []
  const byModel = row.modelEfforts?.[draft.value.model]
  return byModel ?? row.companion
})
const tierOptions = computed<KOption[]>(() => [
  { value: '', label: g('groups.join.tierNone') },
  // 名称与摘要与设置页「派活分档」同一口径：tierName 取显示名，副行是 智能体 · 模型 · 深度。
  ...policy.tiers.map((tier) => {
    const runnable = tier.machines.some((m) => m.available)
    return { value: tier.key, label: tierName(tier.key, tier.label), sub: runnable ? tierSummary(tier) : g('groups.join.tierNoMachine'), disabled: !runnable }
  }),
])

function set<K extends keyof NewMemberDraft>(k: K, v: NewMemberDraft[K]) {
  draft.value = { ...draft.value, [k]: v }
}
// 换智能体：模型与深度回到默认（与新建对话一致）。
function setAgent(v: string) {
  draft.value = { ...draft.value, agent: v, model: '', effort: '' }
}
function setTier(key: string) {
  const tier = policy.tierByKey(key)
  if (!tier) { draft.value = { ...draft.value, tier: '' }; return }
  // 电脑：已选的那台能跑这一档就留着，否则带出第一台能跑的。
  const ok = tier.machines.filter((m) => m.available)
  const machineId = ok.some((m) => m.machineId === draft.value.machineId) ? draft.value.machineId : (ok[0]?.machineId ?? draft.value.machineId)
  draft.value = { ...draft.value, tier: key, machineId, agent: tier.agent, model: tier.model, effort: tier.effort }
}
</script>

<template>
  <fieldset class="gmf" data-testid="group-member-form">
    <legend>
      <span>{{ g('groups.join.nth', { n: index + 1 }) }}</span>
      <button v-if="removable" type="button" class="gmf-x" @click="emit('remove')">{{ g('groups.join.removeRow') }}</button>
    </legend>
    <label class="gmf-f wide">
      <span>{{ g('groups.join.tier') }}</span>
      <KSelect :model-value="draft.tier" :options="tierOptions" :label="g('groups.join.tier')" testid="gmf-tier" @update:model-value="(v) => setTier(v as string)" />
    </label>
    <label class="gmf-f">
      <span>{{ g('groups.join.machine') }}</span>
      <MachineSelect :model-value="draft.machineId" data-testid="gmf-machine" @update:model-value="(v) => set('machineId', v)" />
    </label>
    <label class="gmf-f">
      <span>{{ g('groups.join.agent') }}</span>
      <AgentSelect :model-value="draft.agent" :machine-id="draft.machineId" data-testid="gmf-agent" @update:model-value="setAgent" />
    </label>
    <label class="gmf-f">
      <span>{{ g('groups.join.model') }}</span>
      <KSelect :model-value="draft.model" :options="modelOptions" :disabled="!modelRow?.models.length" :label="g('groups.join.model')" testid="gmf-model" @update:model-value="(v) => set('model', v as string)" />
    </label>
    <!-- 思考深度：选了智能体后标题由滑杆自己带；还没选智能体时这里照样有标题，下面一行说明先选智能体。 -->
    <div class="gmf-f">
      <template v-if="!draft.agent">
        <span>{{ g('groups.join.effort') }}</span>
        <p class="gmf-hint" data-testid="gmf-effort-pick">{{ g('groups.join.effortPick') }}</p>
      </template>
      <EffortSlider v-else :model-value="draft.effort" :options="effortStops" :default-value="effortRow?.defaultEffort" @update:model-value="(v: string) => set('effort', v)" />
    </div>
    <label class="gmf-f wide">
      <span>{{ g('groups.join.role') }}</span>
      <textarea :value="draft.role" rows="2" :placeholder="g('groups.join.rolePh')" @input="set('role', ($event.target as HTMLTextAreaElement).value)" />
      <small>{{ g('groups.join.roleHint') }}</small>
    </label>
  </fieldset>
</template>

<style scoped>
.gmf { display: grid; grid-template-columns: 1fr 1fr; gap: 10px 12px; margin: 0 0 12px; padding: 10px 12px 12px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper-2); }
.gmf legend { display: flex; align-items: center; gap: 10px; padding: 0 4px; font-size: 12px; font-weight: 600; color: var(--ink-2); }
.gmf-x { border: 0; background: none; color: var(--gt-meta); font: inherit; font-weight: 400; cursor: pointer; }
.gmf-x:hover { color: var(--gt-bad); }
.gmf-f { display: flex; flex-direction: column; gap: 5px; min-width: 0; font-size: 13px; }
.gmf-f > span { font-weight: 600; font-size: 12px; color: var(--ink-2); }
.gmf-f.wide { grid-column: 1 / -1; }
.gmf-f textarea { box-sizing: border-box; width: 100%; resize: vertical; min-height: 52px; padding: 7px 10px; border: 1px solid var(--line-2); border-radius: 8px; background: var(--paper); color: var(--ink); font: inherit; line-height: 1.55; }
.gmf-hint { margin: 0; min-height: 30px; display: flex; align-items: center; padding: 0 10px; border: 1px dashed var(--line-2); border-radius: 8px; color: var(--ink-2); font-size: 12px; }
.gmf-f small { color: var(--gt-meta); font-size: 12px; line-height: 1.5; }
</style>
