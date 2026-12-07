<script setup lang="ts">
// 模块内分页（知识：记忆/文档/会话归档；设备：电脑/语音助手设备硬件；项目：进度/验收）。
// 白色滑块随选中项弹性移动。只有切换分页时才滑动：首帧、字体加载完、计数出现等让按钮变宽变窄时，
// 滑块直接贴到选中项上（不带动画），免得底块和选中项错开。
// 键盘：方向键左右 / Home / End 按显示顺序切换。
import { nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'

// tone：计数的颜色（near 琥珀 / full 朱红），只换色，字与宽度不变。
const props = defineProps<{ items: { key: string; label: string; count?: number; tone?: 'near' | 'full' }[]; modelValue: string }>()
const emit = defineEmits<{ 'update:modelValue': [string] }>()
const root = ref<HTMLElement | null>(null)
const ind = ref({ x: 0, w: 0 })
// 只有用户切换分页的那一下带动画。
const sliding = ref(false)

function place(): boolean {
  const el = root.value?.querySelector<HTMLElement>('button.on')
  if (!el) return false
  const next = { x: el.offsetLeft, w: el.offsetWidth }
  if (next.x === ind.value.x && next.w === ind.value.w) return false
  ind.value = next
  return true
}
function placeStill() {
  sliding.value = false
  place()
}

let ro: ResizeObserver | null = null
function observe() {
  if (!ro || !root.value) return
  ro.disconnect()
  ro.observe(root.value)
  for (const b of root.value.querySelectorAll('button')) ro.observe(b)
}
onMounted(() => {
  placeStill()
  if (typeof ResizeObserver !== 'undefined') {
    // 正在滑动时只改目标位置（选中项变粗会让宽度变），不打断动画；平时直接贴上去。
    ro = new ResizeObserver(() => (sliding.value ? place() : placeStill()))
    observe()
  }
  void document.fonts?.ready.then(() => placeStill())
})
onBeforeUnmount(() => ro?.disconnect())
watch(() => props.modelValue, () => {
  // 减少动态效果时不滑动，也就收不到 transitionend：直接贴上去。
  sliding.value = !window.matchMedia?.('(prefers-reduced-motion: reduce)').matches
  // 位置没变就不会有 transitionend，别让滑动状态挂着。
  void nextTick(() => {
    if (!place()) sliding.value = false
  })
})
watch(() => props.items.map((i) => `${i.key}:${i.label}:${i.count ?? ''}`).join('|'), () => void nextTick(() => { observe(); placeStill() }))

function onKey(e: KeyboardEvent) {
  const keys = props.items.map((i) => i.key)
  const at = keys.indexOf(props.modelValue)
  let next = -1
  if (e.key === 'ArrowRight') next = (at + 1) % keys.length
  else if (e.key === 'ArrowLeft') next = (at - 1 + keys.length) % keys.length
  else if (e.key === 'Home') next = 0
  else if (e.key === 'End') next = keys.length - 1
  if (next < 0) return
  e.preventDefault()
  emit('update:modelValue', keys[next]!)
  void nextTick(() => root.value?.querySelector<HTMLElement>('button.on')?.focus())
}
</script>

<template>
  <div ref="root" class="wb-tabs" role="tablist" @keydown="onKey">
    <span
      class="wb-tabs-ind"
      :class="{ sliding }"
      data-testid="wb-tabs-ind"
      :style="{ transform: `translateX(${ind.x}px)`, width: `${ind.w}px` }"
      @transitionend.self="sliding = false"
    ></span>
    <button
      v-for="it in items" :key="it.key" type="button" role="tab"
      :class="{ on: it.key === modelValue }" :aria-selected="it.key === modelValue" :tabindex="it.key === modelValue ? 0 : -1"
      @click="emit('update:modelValue', it.key)"
    >
      <span class="lb" :data-t="it.label">{{ it.label }}</span><span v-if="it.count != null" class="n" :data-tone="it.tone">{{ it.count }}</span>
    </button>
  </div>
</template>

<style scoped>
.wb-tabs { position: relative; display: inline-flex; gap: 2px; padding: 3px; border-radius: 9px; background: var(--paper-3); }
.wb-tabs-ind {
  position: absolute; top: 3px; left: 0; height: calc(100% - 6px); border-radius: 7px; background: var(--paper-2);
  box-shadow: 0 1px 2px rgba(var(--shadow-rgb), .08), 0 1px 6px rgba(var(--shadow-rgb), .05);
}
.wb-tabs-ind.sliding { transition: transform .36s cubic-bezier(.34,1.56,.64,1), width .36s cubic-bezier(.34,1.56,.64,1); }
button { position: relative; z-index: 1; border: 0; background: none; padding: 5px 14px; border-radius: 7px; font: inherit; font-size: 12.5px; color: var(--ink-2); cursor: pointer; transition: color .18s; }
button.on { color: var(--ink); font-weight: 600; }
/* 选中项字重变粗会让按钮变宽、整条页签跟着抖：用不可见的粗体副本把宽度按粗体先占住。 */
.lb { display: inline-flex; flex-direction: column; align-items: center; }
.lb::after { content: attr(data-t); height: 0; overflow: hidden; visibility: hidden; font-weight: 600; pointer-events: none; }
.n { margin-left: 6px; color: var(--ink-faint); font-weight: 400; font-variant-numeric: tabular-nums; }
.n[data-tone='near'] { color: var(--gold-ink); }
.n[data-tone='full'] { color: var(--verm-ink); }
@media (prefers-reduced-motion: reduce) { .wb-tabs-ind.sliding { transition: none; } }
button:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
</style>
