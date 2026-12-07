<script setup lang="ts">
// 授权卡的「看全文」（[汇流 DC-5c]，设计 6.4.4）：整页查看层，桌面与窄屏都能用，不靠悬停。
// 自己是一个模态 <dialog>：从「等你决定」牌堆（本身也是模态）里打开时叠在最上层，Esc 只关这一层。
// 原文照卡上同一套可见转义显示；「复制原文」复制的是原始字符串，一个字符都不改。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import AccessRevealedText from './AccessRevealedText.vue'
import type { Revealed, RevealMark } from '../../util/revealText'

const props = defineProps<{
  raw: string
  revealed: Revealed
  title: string
  labels: { copy: string; copied: string; close: string; lines: string }
  spacesLabel: (n: number) => string
  markTitle: (m: RevealMark) => string
}>()
const emit = defineEmits<{ close: [] }>()

const el = ref<HTMLDialogElement | null>(null)
const copied = ref(false)
let copiedTimer: ReturnType<typeof setTimeout> | undefined
const lineCount = computed(() => props.revealed.lines.length)

onMounted(() => {
  const d = el.value
  if (d && typeof d.showModal === 'function') {
    if (!d.open) d.showModal()
  } else d?.setAttribute('open', '')
})
onBeforeUnmount(() => {
  clearTimeout(copiedTimer)
  const d = el.value
  if (d?.open && typeof d.close === 'function') d.close()
})

async function copy() {
  try {
    await navigator.clipboard.writeText(props.raw)
    copied.value = true
    clearTimeout(copiedTimer)
    copiedTimer = setTimeout(() => (copied.value = false), 1600)
  } catch {
    // 浏览器不让写剪贴板：用户仍可在下面选中复制（选中复制得到的是标记，不是原字符——所以优先给这个按钮）。
  }
}
</script>

<template>
  <dialog ref="el" class="atv" :aria-label="title" data-testid="access-text-viewer" @cancel.prevent="emit('close')" @click.self="emit('close')">
    <div class="atv-box">
      <header class="atv-head">
        <h3 class="atv-title">{{ title }}</h3>
        <span class="atv-count">{{ labels.lines }}</span>
        <button type="button" class="atv-copy" data-testid="access-text-copy" @click="copy">{{ copied ? labels.copied : labels.copy }}</button>
        <button type="button" class="atv-x" :aria-label="labels.close" :title="labels.close" data-testid="access-text-close" @click="emit('close')">✕</button>
      </header>
      <div class="atv-body" tabindex="0" :data-lines="lineCount">
        <AccessRevealedText :lines="revealed.lines" :spaces-label="spacesLabel" :mark-title="markTitle" />
      </div>
      <slot />
    </div>
  </dialog>
</template>

<style scoped>
.atv {
  box-sizing: border-box;
  width: min(880px, calc(100vw - 32px));
  max-width: none;
  height: min(720px, calc(100dvh - 48px));
  max-height: none;
  margin: auto;
  padding: 0;
  border: 1px solid var(--line);
  border-radius: 14px;
  background: var(--paper-2);
  color: var(--ink);
  box-shadow: 0 24px 60px -16px rgba(0, 0, 0, 0.5);
}
.atv[open] { animation: atv-in 0.18s ease-out; }
@keyframes atv-in { from { opacity: 0; transform: translateY(8px) scale(0.99); } }
.atv::backdrop { background: rgba(10, 16, 24, 0.55); }
.atv-box { display: flex; flex-direction: column; height: 100%; min-height: 0; }
.atv-head { flex: none; display: flex; align-items: center; gap: 10px; padding: 12px 14px 10px 18px; border-bottom: 1px solid var(--line-2); }
.atv-title { flex: none; margin: 0; font-size: 15px; font-weight: 600; }
.atv-count { flex: 1 1 auto; min-width: 0; font-size: 12px; color: var(--ink-faint); white-space: nowrap; }
.atv-copy {
  flex: none;
  font: inherit;
  font-size: 12.5px;
  color: var(--azure-strong);
  background: var(--azure-wash);
  border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent);
  border-radius: 6px;
  padding: 5px 12px;
  cursor: pointer;
  white-space: nowrap;
}
.atv-copy:hover { background: color-mix(in srgb, var(--azure) 16%, var(--azure-wash)); }
.atv-x {
  flex: none;
  width: 30px;
  height: 30px;
  display: inline-grid;
  place-items: center;
  font-size: 13px;
  color: var(--ink-2);
  background: var(--paper-3);
  border: 0;
  border-radius: 50%;
  cursor: pointer;
}
.atv-x:hover { color: var(--ink); }
.atv-body { flex: 1 1 auto; min-height: 0; overflow: auto; overscroll-behavior: contain; padding: 12px 18px 16px; background: var(--paper); outline: none; }
.atv-body:focus-visible { box-shadow: inset 0 0 0 2px var(--azure-soft); }
@media (max-width: 560px) {
  .atv { width: 100vw; height: 100dvh; border-radius: 0; border: 0; }
}
@media (prefers-reduced-motion: reduce) {
  .atv[open] { animation: none; }
}
</style>
