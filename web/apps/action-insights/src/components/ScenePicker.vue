<script setup lang="ts">
// 什么时候带上：多选，最多 3 个。
import { SCENES, SCENES_MAX, sceneName } from '../rules'
import { t, type MessageKey } from '../i18n'

const props = defineProps<{ modelValue: string[]; disabled?: boolean }>()
const emit = defineEmits<{ 'update:modelValue': [value: string[]] }>()
const has = (scene: string) => props.modelValue.includes(scene)
const toggle = (scene: string) => emit('update:modelValue', has(scene) ? props.modelValue.filter((x) => x !== scene) : [...props.modelValue, scene])
</script>

<template>
  <div class="sp" role="group" :aria-label="t('rules.edit.scenes')">
    <button
      v-for="s in SCENES" :key="s" type="button" :aria-pressed="has(s)" :title="t(`rules.sceneHint.${s}` as MessageKey)"
      :disabled="disabled || (!has(s) && modelValue.length >= SCENES_MAX)" :data-testid="`rule-scene-${s}`" @click="toggle(s)"
    >{{ sceneName(s) }}</button>
  </div>
</template>

<style scoped>
.sp { display: flex; flex-wrap: wrap; gap: 6px; }
.sp button { min-height: 28px; padding: 0 11px; border: var(--k-bw) solid var(--k-line); border-radius: 999px; background: var(--k-bg); color: var(--k-text-2); font: inherit; font-size: 12.5px; cursor: pointer; }
.sp button[aria-pressed='true'] { border-color: var(--k-accent-solid); background: var(--k-accent-bg); color: var(--k-accent); }
.sp button:disabled { opacity: .5; cursor: default; }
</style>
