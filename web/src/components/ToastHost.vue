<script setup lang="ts">
// 全局瞬时提示宿主：App.vue 单挂一次，渲染 useToast 模块单例的在显提示。
// 页面顶部居中（浮在顶栏之上，有横幅时让开横幅）、堆叠、aria-live 播报；motion 预算克制（淡入下落 + reduced-motion 降级）。
// 底色用浮层专用的 --toast-bg，比压着的顶栏深一档，配描边与阴影（数值见 kite.css）。
// 提醒级（warn）与普通提示同一底色，正文与图标用提醒色 --toast-warn-ink（浅色 6.84:1、深色 9.17:1，均过 AA）。
// 带按钮的提示排成一行：图标、正文、按钮同一行，按钮靠右；正文超过最大宽度才换行，按钮在整块里垂直居中。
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
        :class="[it.kind, { 'has-action': !!it.action }]"
        data-testid="toast"
        @pointerenter="pauseToast(it.id)"
        @pointerleave="resumeToast(it.id)"
        @focusin="pauseToast(it.id)"
        @focusout="onFocusOut(it, $event)"
      >
        <div class="toast-line">
          <img v-if="it.kind === 'error'" class="toast-ico" src="../assets/icons/toast-error.svg" alt="" aria-hidden="true" />
          <i v-else-if="it.kind === 'warn'" class="toast-ico toast-ico-warn" aria-hidden="true"></i>
          <span class="toast-msg"><PhraseText :text="it.message" /></span>
        </div>
        <div v-if="it.action" class="toast-actions">
          <button type="button" class="toast-action" data-testid="toast-action" @click="act(it)">{{ it.action.label }}</button>
        </div>
      </div>
    </TransitionGroup>
  </div>
</template>

<style scoped>
.toast-host {
  position: fixed;
  left: 50%;
  top: calc(var(--kite-banner-h, 0px) + 8px);
  transform: translateX(-50%);
  z-index: var(--z-top);
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 8px;
  pointer-events: none;
  /* left: 50% 会把可用宽度减半，窄屏上文字会被按钮压住：宽度按内容算，只受下面的上限约束。 */
  width: max-content;
  max-width: min(440px, calc(100vw - 32px));
}
/* 提示浮在顶栏上，点击穿过去落到下面的导航；只有提示自己的按钮接点击。 */
.toast {
  background: var(--toast-bg);
  color: var(--ink);
  border: 1px solid var(--toast-line);
  font-size: 12.5px;
  line-height: 1.5;
  padding: 9px 14px;
  border-radius: 9px;
  box-shadow: var(--toast-shadow);
  max-width: 100%;
  text-align: start;
}
.toast.warn {
  color: var(--toast-warn-ink);
  font-weight: 500;
}
.toast-ico-warn {
  background: currentColor;
  -webkit-mask: url('../assets/icons/toast-warn.svg') center/contain no-repeat;
  mask: url('../assets/icons/toast-warn.svg') center/contain no-repeat;
}
.toast.has-action {
  display: flex;
  align-items: center;
  gap: 14px;
}
.toast.has-action .toast-line {
  flex: 1 1 auto;
  min-width: 0;
}
.toast-line {
  display: flex;
  align-items: flex-start;
  gap: 8px;
}
.toast-ico {
  flex: none;
  width: 14px;
  height: 14px;
  margin-top: 2px;
}
.toast-msg {
  min-width: 0;
  text-wrap: pretty;
  line-break: strict;
}
.toast-actions {
  display: flex;
  justify-content: flex-end;
  margin-top: 8px;
}
.toast.has-action .toast-actions {
  flex: none;
  margin-top: 0;
}
.toast-action {
  pointer-events: auto;
  padding: 4px 12px;
  min-height: 28px;
  /* 次级按钮：文字色 10% 的淡底，不描边（留 1px 透明边，尺寸不变）；文字与正文同色。
     按钮字对按钮底（静止 / 悬停）：深色 普通 10.25 / 9.08、提醒 7.47 / 6.80；浅色 普通 11.43 / 10.55、提醒 5.89 / 5.54，均过 AA。 */
  border: 1px solid transparent;
  border-radius: 7px;
  background: color-mix(in srgb, currentColor 10%, transparent);
  font: inherit;
  font-weight: 600;
  color: inherit;
  cursor: pointer;
}
.toast-action:hover {
  background: color-mix(in srgb, currentColor 14%, transparent);
}
.toast-action:focus-visible {
  outline: 2px solid var(--azure-ink);
  outline-offset: 2px;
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
