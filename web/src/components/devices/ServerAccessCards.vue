<script setup lang="ts">
// 智能体访问权限：全部权限 / 每次问我 / 禁止访问，三张卡单选（默认「每次问我」）。向导与服务器详情页共用。
// 矩阵在 serverAccessMatrix.ts；改成「全部权限」：网页上本人点了即生效。
import { computed } from 'vue'
import ChoiceCards from '../common/ChoiceCards.vue'
import { t } from '../../i18n'
import { serverAccessOptions, type AccessMode } from './serverAccessMatrix'

const props = defineProps<{ modelValue: AccessMode; disabled?: boolean }>()
const emit = defineEmits<{ 'update:modelValue': [mode: AccessMode] }>()

const options = computed(() => serverAccessOptions(props.modelValue).map((o) => ({ ...o, disabled: props.disabled || undefined })))
function pick(id: string) {
  if (props.disabled || id === props.modelValue) return
  emit('update:modelValue', id as AccessMode)
}
</script>

<template>
  <section class="sac" data-testid="server-access">
    <h4 class="sac-title">{{ t('srv.access.title') }}</h4>
    <ChoiceCards :options="options" mode="select" :label="t('srv.access.title')" :min-card-width="220" :max-card-width="320" @pick="pick" />
  </section>
</template>

<style scoped>
.sac { min-width: 0; }
.sac-title { margin: 0 0 10px; font-size: 13px; font-weight: 600; color: var(--ink-2); }
</style>
