<script setup lang="ts">
// 一键复制按钮（通用复用件）：icon 按钮 + **诚实成功/失败反馈**——
// 复用 util/clipboard.copyText（navigator.clipboard → execCommand 兜底 → 均失败返 false），
// 成功瞬时切对勾 + 「已复制」title，失败弹 toast（绝不「假成功」，红线）。SVG 走独立 icon 组件。
import { ref } from 'vue'
import { t } from '../i18n'
import { copyText } from '../util/clipboard'
import { toast } from '../composables/useToast'
import CopyIcon from './icons/CopyIcon.vue'

const props = withDefaults(
  defineProps<{
    text: string // 待复制文本
    size?: number | string // icon 尺寸
    label?: string // 无障碍/hover 文案（缺省「复制」）
  }>(),
  { size: 15, label: '' },
)
const emit = defineEmits<{ (e: 'copied', ok: boolean): void }>()

const copied = ref(false)
let resetTimer: ReturnType<typeof setTimeout> | null = null

async function onCopy() {
  const ok = await copyText(props.text)
  emit('copied', ok)
  if (!ok) {
    toast(t('common.copyFailed'))
    return
  }
  copied.value = true
  if (resetTimer) clearTimeout(resetTimer)
  resetTimer = setTimeout(() => (copied.value = false), 1400)
}
</script>

<template>
  <button
    type="button"
    class="copy-btn"
    :class="{ ok: copied }"
    :title="copied ? t('common.copied') : label || t('common.copy')"
    :aria-label="label || t('common.copy')"
    data-testid="copy-btn"
    @click.stop="onCopy"
  >
    <CopyIcon :size="size" :check="copied" />
  </button>
</template>

<style scoped>
.copy-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: 4px;
  border: 1px solid var(--line);
  border-radius: 6px;
  background: var(--paper);
  color: var(--ink-faint);
  cursor: pointer;
  transition:
    color 0.12s ease,
    border-color 0.12s ease,
    background 0.12s ease;
}
.copy-btn:hover {
  color: var(--ink);
  border-color: var(--line-2);
  background: var(--paper-2);
}
.copy-btn.ok {
  color: var(--azure);
  border-color: var(--azure);
}
</style>
