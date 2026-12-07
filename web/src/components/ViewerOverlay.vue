<script setup lang="ts">
// 全屏查看浮层：看大图与看文件差异共用这一份。
// 关的方式只有三种，两处一致：点蒙版（内容外的空白）、右上角关闭按钮、Esc。拖动之后松手不算「点蒙版」。
// 进出场动效与焦点进出交给 DialogMotion（从点开它的那张缩略图 / 那一行长出来）；开着时页面本身不跟着滚。
// 内容里哪些地方算蒙版，由内容自己标 data-viewer-backdrop（比如看大图时图片四周的空白）。
import { onBeforeUnmount, ref, watch } from 'vue'
import DialogMotion from './DialogMotion.vue'
import type { DialogAnchor } from '../lib/dialogMotion'
import { t } from '../i18n'

const props = defineProps<{
  open: boolean
  anchor?: DialogAnchor | null
  label: string
  testid?: string
  /** dark：看图用的深色蒙版；默认是看文字用的浅一档蒙版。 */
  tone?: 'dark' | 'light'
}>()
const emit = defineEmits<{ close: [] }>()

// 收回动画播完（DialogMotion 的 closed）才卸掉，否则收不回去。
const mounted = ref(props.open)
watch(
  () => props.open,
  (v) => {
    if (v) mounted.value = true
  },
)

const MOVE = 4
const isBackdrop = (el: EventTarget | null, root: EventTarget | null) => el === root || (el as HTMLElement | null)?.hasAttribute?.('data-viewer-backdrop') === true
let down: { x: number; y: number; backdrop: boolean } | null = null
function onDown(e: PointerEvent) {
  down = { x: e.clientX, y: e.clientY, backdrop: isBackdrop(e.target, e.currentTarget) }
}
function onClick(e: MouseEvent) {
  const d = down
  down = null
  // 按下去的地方不是空白（按在图片上拖动 / 点图片）就不算「点蒙版」：
  // 内容自己抓了指针（setPointerCapture）时，浏览器会把 click 改投给抓指针的那一层，不能只看 click 落在哪。
  if (d && (!d.backdrop || Math.hypot(e.clientX - d.x, e.clientY - d.y) > MOVE)) return
  if (isBackdrop(e.target, e.currentTarget)) emit('close')
}

// Esc 只关这一层，不再往外传（它可能开在别的弹框上面）。
function onKey(e: KeyboardEvent) {
  if (e.key !== 'Escape') return
  e.stopPropagation()
  e.preventDefault()
  emit('close')
}
let prevOverflow: string | null = null
function lock(on: boolean) {
  const root = document.documentElement
  if (on && prevOverflow === null) {
    prevOverflow = root.style.overflow
    root.style.overflow = 'hidden'
  } else if (!on && prevOverflow !== null) {
    root.style.overflow = prevOverflow
    prevOverflow = null
  }
}
watch(
  () => props.open,
  (v) => {
    if (v) window.addEventListener('keydown', onKey, true)
    else window.removeEventListener('keydown', onKey, true)
    lock(v)
  },
  { immediate: true },
)
onBeforeUnmount(() => {
  window.removeEventListener('keydown', onKey, true)
  lock(false)
})
</script>

<template>
  <Teleport to="body">
    <DialogMotion
      v-if="mounted"
      :open="open"
      :origin="anchor?.origin ?? null"
      :return-focus="anchor?.el ?? null"
      class="vo-motion"
      @closed="mounted = false"
    >
      <div
        class="vo"
        :class="tone === 'dark' ? 'dark' : 'light'"
        role="dialog"
        aria-modal="true"
        :aria-label="label"
        :data-testid="testid"
        tabindex="-1"
        @pointerdown="onDown"
        @click="onClick"
      >
        <slot />
        <button type="button" class="vo-close" data-testid="viewer-close" :aria-label="t('common.close')" :title="t('common.close')" @click.stop="emit('close')">
          <i class="wb-ico" style="--src: url(/icons/wb/close.svg)" aria-hidden="true"></i>
        </button>
      </div>
    </DialogMotion>
  </Teleport>
</template>

<style scoped>
.vo-motion {
  --kd-z: var(--z-sheet);
}
.vo {
  position: relative;
  box-sizing: border-box;
  display: flex;
  align-items: center;
  justify-content: center;
  width: 100vw;
  height: 100vh;
  height: 100dvh;
  outline: none;
}
.vo.dark {
  background: rgba(8, 12, 18, 0.72);
}
.vo-close {
  position: absolute;
  top: 14px;
  right: 14px;
  z-index: 2;
  display: grid;
  place-items: center;
  width: 40px;
  height: 40px;
  padding: 0;
  border: 1px solid var(--line);
  border-radius: 50%;
  background: var(--paper-2);
  color: var(--ink);
  cursor: pointer;
  box-shadow: 0 4px 14px rgba(var(--shadow-rgb), 0.18);
}
.vo-close .wb-ico {
  width: 18px;
  height: 18px;
}
.vo.dark .vo-close {
  border-color: rgba(255, 255, 255, 0.18);
  background: rgba(20, 26, 34, 0.72);
  color: #fff;
}
.vo-close:hover {
  background: var(--paper-3);
}
.vo.dark .vo-close:hover {
  background: rgba(40, 48, 60, 0.9);
}
.vo-close:focus-visible {
  outline: 2px solid var(--azure);
  outline-offset: 2px;
}
</style>
