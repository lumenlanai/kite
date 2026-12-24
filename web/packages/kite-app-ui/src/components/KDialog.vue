<script setup lang="ts">
// 弹框：新建 / 编辑一律用它，不往页面里插表单。Esc 或点遮罩关闭，Tab 在弹框内循环，关闭后焦点回到原处。
import { nextTick, ref, watch } from 'vue'
import close from '../icons/close.svg'

const props = defineProps<{ open: boolean; title: string; closeLabel?: string }>()
const emit = defineEmits<{ close: [] }>()

const box = ref<HTMLElement>()
let opener: Element | null = null
const FOCUSABLE = 'button:not(:disabled), [href], input:not(:disabled), select:not(:disabled), textarea:not(:disabled), [tabindex]:not([tabindex="-1"])'

watch(() => props.open, async (open) => {
  if (open) {
    opener = document.activeElement
    await nextTick()
    const first = box.value?.querySelector('.k-dialog-body')?.querySelector<HTMLElement>(FOCUSABLE)
    ;(first ?? box.value)?.focus()
  } else if (opener instanceof HTMLElement) {
    opener.focus()
    opener = null
  }
})
function onKey(event: KeyboardEvent) {
  if (event.key === 'Escape') {
    event.stopPropagation()
    emit('close')
    return
  }
  if (event.key !== 'Tab' || !box.value) return
  const items = [...box.value.querySelectorAll<HTMLElement>(FOCUSABLE)]
  if (!items.length) return
  const first = items[0]
  const last = items[items.length - 1]
  if (event.shiftKey && (document.activeElement === first || document.activeElement === box.value)) {
    event.preventDefault()
    last.focus()
  } else if (!event.shiftKey && document.activeElement === last) {
    event.preventDefault()
    first.focus()
  }
}
</script>

<template>
  <div v-if="open" class="k-scrim" data-testid="k-dialog-scrim" @mousedown.self="emit('close')">
    <div ref="box" class="k-dialog" role="dialog" aria-modal="true" :aria-label="title" tabindex="-1" data-testid="k-dialog" @keydown="onKey">
      <header class="k-dialog-head">
        <h3>{{ title }}</h3>
        <button type="button" class="k-dialog-close" :aria-label="closeLabel ?? title" data-testid="k-dialog-close" @click="emit('close')">
          <span class="k-ico" :style="{ '--src': `url(&quot;${close}&quot;)` }" aria-hidden="true"></span>
        </button>
      </header>
      <div class="k-dialog-body"><slot /></div>
      <footer v-if="$slots.footer" class="k-dialog-foot"><slot name="footer" /></footer>
    </div>
  </div>
</template>
