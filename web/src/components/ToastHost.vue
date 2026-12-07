<script setup lang="ts">
// 全局瞬时提示宿主：App.vue 单挂一次，渲染 useToast 模块单例的在显提示。
// 顶栏下方居中、堆叠、aria-live 播报；motion 预算克制（淡入下落 + reduced-motion 降级）。
import { nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { dismissToast, pauseToast, resumeToast, useToasts, type ToastItem } from '../composables/useToast'
import PhraseText from './PhraseText.vue'

const { items } = useToasts()

// 模态弹窗（原生 <dialog>.showModal）在浏览器顶层，普通层级盖不过它，弹窗外的东西还是惰性的、点不到。
// 所以有模态弹窗开着时，把提示宿主放进那个弹窗里（跟弹窗同一个顶层、可读可点）；弹窗收起或没有弹窗时放回原处。
const hostEl = ref<HTMLElement | null>(null)
let home: HTMLElement | null = null
function openModal(): HTMLElement | null {
  try {
    return document.querySelector<HTMLElement>('dialog:modal')
  } catch {
    return document.querySelector<HTMLElement>('dialog[open]')
  }
}
function place() {
  const el = hostEl.value
  if (!el) return
  home ??= el.parentElement
  const modal = openModal()
  if (modal) {
    if (el.parentElement !== modal) modal.appendChild(el)
  } else if (home && el.parentElement !== home) home.appendChild(el)
}
let watcher: MutationObserver | undefined
onMounted(() => {
  place()
  // 弹窗是挂在 body 上的：它被拆掉时宿主要立刻回到原处，免得提示跟着弹窗一起没了。
  if (typeof MutationObserver === 'function') {
    watcher = new MutationObserver(place)
    watcher.observe(document.body, { childList: true })
  }
})
onBeforeUnmount(() => watcher?.disconnect())
watch(() => items.value.length, () => void nextTick(place))

function act(it: ToastItem) {
  it.action?.run()
  dismissToast(it.id)
}
// 失焦时焦点还留在这一条里（按钮之间移动）不算离开。
function onFocusOut(it: ToastItem, e: FocusEvent) {
  if (!(e.currentTarget as HTMLElement).contains(e.relatedTarget as Node | null)) resumeToast(it.id)
}
</script>

<template>
  <div ref="hostEl" class="toast-host" role="status" aria-live="polite" aria-atomic="false">
    <TransitionGroup name="toast">
      <div
        v-for="it in items"
        :key="it.id"
        class="toast"
        :class="it.kind"
        data-testid="toast"
        @pointerenter="pauseToast(it.id)"
        @pointerleave="resumeToast(it.id)"
        @focusin="pauseToast(it.id)"
        @focusout="onFocusOut(it, $event)"
      >
        <PhraseText :text="it.message" />
        <button v-if="it.action" type="button" class="toast-action" data-testid="toast-action" @click="act(it)">{{ it.action.label }}</button>
      </div>
    </TransitionGroup>
  </div>
</template>

<style scoped>
.toast-host {
  position: fixed;
  left: 50%;
  top: calc(52px + var(--kite-banner-h, 0px) + 12px);
  transform: translateX(-50%);
  z-index: var(--z-top);
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 8px;
  pointer-events: none;
  max-width: min(440px, calc(100vw - 32px));
}
.toast {
  pointer-events: auto;
  background: var(--paper-2);
  color: var(--ink);
  border: 1px solid var(--line-strong);
  font-size: 12.5px;
  line-height: 1.5;
  padding: 9px 14px;
  border-radius: 9px;
  box-shadow: 0 12px 32px -12px rgba(var(--shadow-rgb), 0.55);
  max-width: 100%;
  text-align: center;
}
.toast-action {
  margin-left: 10px;
  padding: 6px 8px;
  margin-block: -6px;
  border: none;
  background: none;
  font: inherit;
  color: var(--azure-ink);
  text-decoration: underline;
  text-underline-offset: 3px;
  cursor: pointer;
}
.toast.success {
  background: var(--paper-2);
}
.toast.error {
  background: var(--verm-ink, #8f3029);
}
.toast-enter-active,
.toast-leave-active {
  transition:
    opacity 0.2s ease,
    transform 0.2s ease;
}
.toast-enter-from,
.toast-leave-to {
  opacity: 0;
  transform: translateY(-6px);
}
@media (prefers-reduced-motion: reduce) {
  .toast-enter-active,
  .toast-leave-active {
    transition: opacity 0.2s ease;
  }
  .toast-enter-from,
  .toast-leave-to {
    transform: none;
  }
}
</style>
