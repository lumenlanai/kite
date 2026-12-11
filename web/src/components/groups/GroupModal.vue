<script setup lang="ts">
// 群组页的弹框外壳：遮罩 + 卡片，Esc / 点遮罩关闭。新建、编辑一律在弹框里，不插进页面。
import { onBeforeUnmount, watch } from 'vue'

const props = defineProps<{ open: boolean; title: string; wide?: boolean; tall?: boolean }>()
const emit = defineEmits<{ (e: 'close'): void }>()

function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape') emit('close')
}
watch(
  () => props.open,
  (open) => (open ? window.addEventListener('keydown', onKey) : window.removeEventListener('keydown', onKey)),
  { immediate: true },
)
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
</script>

<template>
  <Teleport to="body">
    <div v-if="open" class="gm-mask" @click.self="emit('close')">
      <div class="gm-box" :class="{ wide, tall }" role="dialog" aria-modal="true" :aria-label="title">
        <div class="gm-title">{{ title }}</div>
        <div class="gm-body"><slot /></div>
        <div class="gm-acts"><slot name="actions" /></div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.gm-mask {
  position: fixed; inset: 0; z-index: var(--z-dialog);
  background: var(--float-scrim); backdrop-filter: blur(var(--float-scrim-blur));
  display: flex; align-items: center; justify-content: center; padding: 16px;
}
.gm-box {
  width: min(480px, 100%); max-height: min(86vh, 760px); display: flex; flex-direction: column;
  background: var(--paper); border: 1px solid var(--line); border-radius: 14px;
  box-shadow: 0 18px 48px rgba(var(--shadow-rgb), .35);
}
.gm-box.wide { width: min(640px, 100%); }
/* 里面有会变长的表单列表（拉人）：弹框定高，列表在里面滚。 */
.gm-box.tall { height: min(86vh, 760px); }
.gm-title { padding: 18px 20px 6px; font-size: 16px; font-weight: 600; color: var(--ink); }
.gm-body { padding: 8px 20px; min-height: 0; flex: 1 1 auto; display: flex; flex-direction: column; overflow: hidden; }
/* 弹框里只有一个滚动区：会大量增长的列表自己滚（.picks / .hits），弹框本身不滚，避免双滚动条。 */
.gm-acts { display: flex; justify-content: flex-end; gap: 8px; padding: 12px 20px 18px; }
</style>
