<script setup lang="ts">
// 「我分享出去的」弹窗（[真机反馈]）：从独立页 /shares 改为全局弹窗——点机器上「已分享 N」tag 即开，
// 不再跳页（与会员中心弹窗化同范式）。内容复用 SharedByMeList（撤销 / 改目录 / 复制·重发链接）。
import { watch } from 'vue'
import { t } from '../i18n'
import SharedByMeList from './SharedByMeList.vue'

const props = defineProps<{ open: boolean }>()
const emit = defineEmits<{ close: [] }>()

// Esc 关闭（与其它弹窗一致的可达性）。
function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape') emit('close')
}
watch(
  () => props.open,
  (o) => {
    if (o) window.addEventListener('keydown', onKey)
    else window.removeEventListener('keydown', onKey)
  },
)
</script>

<template>
  <div v-if="open" class="shares-overlay" @click.self="emit('close')">
    <div class="shares-card" role="dialog" aria-modal="true">
      <button class="shares-x" :aria-label="t('common.cancel')" @click="emit('close')">✕</button>
      <SharedByMeList />
    </div>
  </div>
</template>

<style scoped>
.shares-overlay {
  position: fixed;
  inset: 0;
  background: rgba(var(--mask-rgb), 0.4);
  display: flex;
  align-items: flex-start;
  justify-content: center;
  padding: 7vh 20px;
  z-index: 60;
}
.shares-card {
  position: relative;
  width: min(760px, 96vw);
  max-height: 84vh;
  overflow: auto;
  background: var(--paper-2);
  color: var(--ink);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 22px 24px;
  box-shadow: 0 18px 48px rgba(var(--shadow-rgb), 0.22);
}
.shares-x {
  position: absolute;
  top: 16px;
  right: 16px;
  border: none;
  background: none;
  color: var(--ink-faint);
  font-size: 16px;
  cursor: pointer;
  line-height: 1;
  padding: 4px;
}
.shares-x:hover {
  color: var(--ink);
}
</style>
