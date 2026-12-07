<script setup lang="ts">
// 智能体选择器：选项来自所选机器实际上报的 agent 清单，不再让用户手打名字打错。
// 未选机器时禁用并说明原因——空下拉不解释，用户只会以为坏了。
// 与 MachineSelect 同理保留未知值：策略里存过、当前机器已卸载的 agent 不能被静默抹掉。
import { computed, useAttrs } from 'vue'
import KSelect, { type KOption } from './ui/KSelect.vue'
import { useFleetStore } from '../stores/fleet'
import { orderMachineAgents } from '../stores/fleet'
import { t } from '../i18n'
import { dispatchBlock, dispatchBlockText } from '../util/agentCaps'

const props = defineProps<{
  modelValue: string
  /** 该 agent 所属机器；空表示尚未选机。 */
  machineId: string
  disabled?: boolean
}>()
const emit = defineEmits<{ 'update:modelValue': [string] }>()

defineOptions({ inheritAttrs: false })
const attrs = useAttrs()
// 外面照旧写 data-testid / class，落到下拉按钮和根上。
const testid = computed(() => (attrs['data-testid'] as string | undefined) || 'agent-select')

const fleet = useFleetStore()

const machine = computed(() => fleet.activeMachines.find((m) => m.id === props.machineId) ?? null)

const options = computed(() => {
  const list = (machine.value ? orderMachineAgents(machine.value) : []).map((agent) => ({
    name: agent.name,
    shown: agent.custom?.display || agent.name,
    installed: agent.installed !== false,
    missing: false,
    // 这里是派活的地方：电脑说它不能派活的置灰，并说明为什么。
    blockedText: dispatchBlockText(dispatchBlock(agent)),
  }))
  if (props.modelValue && !list.some((item) => item.name === props.modelValue)) {
    list.push({ name: props.modelValue, shown: props.modelValue, installed: true, missing: true, blockedText: '' })
  }
  return list
})

const placeholder = computed(() => {
  if (!props.machineId) return t('targetSelect.agentNeedsMachine')
  if (options.value.length === 0) return t('targetSelect.agentNone')
  return t('targetSelect.agentPick')
})

// 空值项写占位文案；后缀（已卸载 / 未安装）并进名字里。
const selectOptions = computed<KOption[]>(() => [
  { value: '', label: placeholder.value },
  ...options.value.map((item) => ({
    value: item.name,
    label:
      item.shown +
      (item.missing ? t('targetSelect.agentMissing') : !item.installed ? t('targetSelect.notInstalled') : ''),
    // 当前已选中的那一项即使不能派活也不能被静默清掉，只是不再能新选。
    disabled: !!item.blockedText && item.name !== props.modelValue,
    hint: item.blockedText || undefined,
  })),
])
</script>

<template>
  <KSelect
    class="target-select"
    :class="attrs.class"
    :model-value="modelValue"
    :options="selectOptions"
    :disabled="disabled || !machineId"
    :testid="testid"
    @update:model-value="emit('update:modelValue', $event as string)"
  />
</template>

<style scoped>
.target-select.ksel-field {
  display: inline-flex;
  width: auto;
  min-width: 0;
}
</style>
