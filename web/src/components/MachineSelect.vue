<script setup lang="ts">
// 机器选择器：凡是「选一台机」的表单位都用它，不再让用户手打 machine id。
// machine id（m_xxx）是后台标识、对用户没有意义，交互里一律显示友好名（displayName || hostname）。
//
// 保留未知值：策略里可能存着一台已下线 / 已换 id 的机器，机群快照里查不到。这种值必须
// 原样留在选项里（标注「不在当前机群」并回显 id），否则一进页面就把用户存过的配置悄悄清空。
import { computed, useAttrs } from 'vue'
import KSelect, { type KOption } from './ui/KSelect.vue'
import { useFleetStore } from '../stores/fleet'
import { t } from '../i18n'
import { machineDispatchable, purposeShown } from '../util/machinePurpose'

const props = defineProps<{
  modelValue: string
  disabled?: boolean
  /** 未选中时的占位文案；省略则用「选择机器」。 */
  placeholder?: string
}>()
const emit = defineEmits<{ 'update:modelValue': [string] }>()

defineOptions({ inheritAttrs: false })
const attrs = useAttrs()
// 外面照旧写 data-testid / class，落到下拉按钮和根上。
const testid = computed(() => (attrs['data-testid'] as string | undefined) || 'machine-select')

const fleet = useFleetStore()

const options = computed(() => {
  // 只列能派活的电脑（没有任何用途设了「不派活」的）；已经选着的那台即使后来被设了「不派活」也留在选项里并注明，
  // 否则一进页面就把存过的配置悄悄清空。
  const list = fleet.activeMachines
    .filter((m) => machineDispatchable(m) || m.id === props.modelValue)
    .map((m) => ({
      id: m.id,
      label: m.displayName || m.hostname || m.id,
      online: m.online,
      missing: false,
      blocked: !machineDispatchable(m),
      unknownKind: purposeShown(m) === 'unknown',
    }))
  if (props.modelValue && !list.some((item) => item.id === props.modelValue)) {
    list.push({ id: props.modelValue, label: props.modelValue, online: false, missing: true, blocked: false, unknownKind: false })
  }
  return list
})

// 机群为空时占位文案要说清「不是你没选，是还没有机器可选」。
const emptyPlaceholder = computed(() =>
  fleet.activeMachines.length === 0
    ? t('targetSelect.machineNone')
    : options.value.length === 0
      ? t('targetSelect.machineNoneDispatchable')
      : props.placeholder || t('targetSelect.machinePick'),
)

// 空值项写占位文案；每台机器的后缀（不在机群 / 用途 / 离线）并进名字里。
const selectOptions = computed<KOption[]>(() => [
  { value: '', label: emptyPlaceholder.value },
  ...options.value.map((item) => ({
    value: item.id,
    label:
      item.label +
      (item.missing
        ? t('targetSelect.machineMissing')
        : item.unknownKind
          ? t('targetSelect.machineKindUnknown')
          : item.blocked
            ? t('targetSelect.machineKindBlocked')
            : !item.online
              ? t('targetSelect.offline')
              : ''),
  })),
])
</script>

<template>
  <KSelect
    class="target-select"
    :class="attrs.class"
    :model-value="modelValue"
    :options="selectOptions"
    :disabled="disabled"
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
