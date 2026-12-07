<script setup lang="ts">
// 「什么时候带上」：场景卡片多选，最多 3 个；每张卡一行名字加一行说明（何时带上）。
import { t, type MessageKey } from '../../i18n'
import { RULE_SCENES, RULE_SCENES_MAX } from '../../api/rules'

const props = defineProps<{ modelValue: string[]; invalid?: boolean }>()
const emit = defineEmits<{ 'update:modelValue': [string[]] }>()

function toggle(scene: string) {
  const has = props.modelValue.includes(scene)
  if (!has && props.modelValue.length >= RULE_SCENES_MAX) return
  emit('update:modelValue', has ? props.modelValue.filter((s) => s !== scene) : [...props.modelValue, scene])
}
const full = () => props.modelValue.length >= RULE_SCENES_MAX
</script>

<template>
  <div class="rsp" role="group" :aria-label="t('rules.edit.scenes')" :class="{ invalid }" data-testid="rule-scenes">
    <button
      v-for="s in RULE_SCENES"
      :key="s"
      type="button"
      class="rsp-card"
      :aria-pressed="modelValue.includes(s)"
      :disabled="!modelValue.includes(s) && full()"
      :data-testid="`rule-scene-${s}`"
      @click="toggle(s)"
    >
      <b>{{ t(`rules.scene.${s}` as MessageKey) }}</b>
      <small>{{ t(`rules.sceneHint.${s}` as MessageKey) }}</small>
    </button>
  </div>
</template>

<style scoped>
.rsp { display: grid; grid-template-columns: repeat(auto-fill, minmax(150px, 1fr)); gap: 8px; }
.rsp.invalid { outline: 1px solid var(--verm-ink); outline-offset: 3px; border-radius: 8px; }
.rsp-card { display: grid; gap: 2px; min-width: 0; padding: 8px 10px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper-2); color: var(--ink); font: inherit; text-align: left; cursor: pointer; transition: border-color .15s ease, background-color .15s ease; }
.rsp-card b { font-size: 13px; font-weight: 600; }
.rsp-card small { color: var(--ink-faint); font-size: 11.5px; line-height: 1.4; text-wrap: pretty; line-break: strict; }
.rsp-card:hover:not(:disabled) { border-color: var(--azure-soft); }
.rsp-card[aria-pressed='true'] { border-color: var(--azure); background: var(--azure-wash); }
.rsp-card[aria-pressed='true'] b { color: var(--azure-ink); }
.rsp-card:disabled { opacity: .5; cursor: default; }
.rsp-card:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
</style>
