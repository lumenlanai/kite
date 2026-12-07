<script setup lang="ts">
// 删机器时「同时清除历史归档」勾选：默认不勾 = 保留归档（用户资产）。
// 勾选后说明转警朱预警（不可逆）。用于 ConfirmDialog 的额外内容槽。
import { t } from '../i18n'

defineProps<{ modelValue: boolean }>()
const emit = defineEmits<{ (e: 'update:modelValue', v: boolean): void }>()
</script>

<template>
  <label class="apt">
    <input
      type="checkbox"
      class="apt-box"
      :checked="modelValue"
      @change="emit('update:modelValue', ($event.target as HTMLInputElement).checked)"
    />
    <span class="apt-body">
      <span class="apt-label">{{ t('fleet.remove.purgeArchives') }}</span>
      <span class="apt-note" :class="{ warn: modelValue }">
        {{ modelValue ? t('fleet.remove.purgeWarn') : t('fleet.remove.purgeHint') }}
      </span>
    </span>
  </label>
</template>

<style scoped>
.apt {
  display: flex;
  gap: 10px;
  align-items: flex-start;
  padding: 12px;
  margin-bottom: 14px;
  border: 1px solid var(--line);
  border-radius: 9px;
  background: var(--paper);
  cursor: pointer;
}
.apt-box {
  width: 18px;
  height: 18px;
  margin-top: 1px;
  flex: none;
  accent-color: var(--vermilion);
  cursor: pointer;
}
.apt-body {
  display: flex;
  flex-direction: column;
  gap: 3px;
}
.apt-label {
  font-size: 13px;
  color: var(--ink);
}
.apt-note {
  font-size: 12px;
  color: var(--ink-faint);
  line-height: 1.5;
}
/* 勾选后：转警朱预警（破坏性、不可逆）。 */
.apt-note.warn {
  color: var(--vermilion);
}
</style>
