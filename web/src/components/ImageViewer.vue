<script setup lang="ts">
// 看大图：对话气泡里的图片、展开的「已查看 n 张图片」里的图片，点开都进这里。
// 滚轮缩放（以光标为中心）、放大后拖动、手机上两指捏合；一组里不止一张时左右方向键切换，不放切换按钮。
// 关：点图片四周的空白、右上角关闭按钮、Esc（ViewerOverlay 那一份）。图片没到之前先给一块占位。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import ViewerOverlay from './ViewerOverlay.vue'
import { useImageZoom } from '../composables/useImageZoom'
import type { DialogAnchor } from '../lib/dialogMotion'
import { t } from '../i18n'

export interface ViewerImage {
  url: string
  name: string
}
const props = defineProps<{ open: boolean; images: ViewerImage[]; index: number; anchor?: DialogAnchor | null }>()
const emit = defineEmits<{ close: []; 'update:index': [number] }>()

const stage = ref<HTMLElement | null>(null)
const z = useImageZoom(stage)
const cur = computed(() => props.images[Math.min(Math.max(props.index, 0), props.images.length - 1)])
const many = computed(() => props.images.length > 1)
const state = ref<'loading' | 'ready' | 'failed'>('loading')

watch(
  () => [props.open, cur.value?.url] as const,
  () => {
    state.value = 'loading'
    z.reset()
  },
)

function go(d: number) {
  const n = props.images.length
  const next = props.index + d
  if (next >= 0 && next < n) emit('update:index', next)
}
function onKey(e: KeyboardEvent) {
  if (!many.value) return
  if (e.key === 'ArrowLeft') go(-1)
  else if (e.key === 'ArrowRight') go(1)
  else return
  e.preventDefault()
}
watch(
  () => props.open,
  (v) => (v ? window.addEventListener('keydown', onKey) : window.removeEventListener('keydown', onKey)),
  { immediate: true },
)
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
</script>

<template>
  <ViewerOverlay :open="open" :anchor="anchor" :label="cur?.name ?? ''" tone="dark" testid="image-viewer" @close="emit('close')">
    <div
      ref="stage"
      class="iv-stage"
      :class="{ zoomed: z.scale.value > 1, dragging: z.dragging.value }"
      data-viewer-backdrop
      data-testid="image-viewer-stage"
      :data-scale="z.scale.value"
      @wheel="z.onWheel"
      @pointerdown="z.onPointerDown"
      @pointermove="z.onPointerMove"
      @pointerup="z.onPointerUp"
      @pointercancel="z.onPointerUp"
    >
      <div v-if="state === 'loading'" class="iv-ph" role="status" data-testid="image-viewer-loading">
        <i class="iv-spin" aria-hidden="true"></i><span>{{ t('viewer.imageLoading') }}</span>
      </div>
      <p v-else-if="state === 'failed'" class="iv-fail" role="alert">{{ t('viewer.imageFailed') }}</p>
      <img
        v-if="cur"
        v-show="state === 'ready'"
        :key="cur.url"
        class="iv-img"
        :src="cur.url"
        :alt="cur.name"
        draggable="false"
        data-testid="image-viewer-img"
        :style="{ transform: z.transform.value }"
        @load="state = 'ready'"
        @error="state = 'failed'"
      />
    </div>
    <p v-if="many" class="iv-pos" aria-live="polite" data-testid="image-viewer-position">{{ t('viewer.position', { i: index + 1, n: images.length }) }}</p>
  </ViewerOverlay>
</template>

<style scoped>
.iv-stage {
  position: absolute;
  inset: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  overflow: hidden;
  touch-action: none;
  user-select: none;
}
.iv-stage.zoomed {
  cursor: grab;
}
.iv-stage.dragging {
  cursor: grabbing;
}
.iv-img {
  max-width: min(92vw, 1600px);
  max-height: 86vh;
  object-fit: contain;
  border-radius: 6px;
  box-shadow: 0 18px 48px rgba(0, 0, 0, 0.45);
  transform-origin: center;
  will-change: transform;
  animation: iv-in 0.18s ease-out both;
}
.iv-stage.dragging .iv-img {
  transition: none;
}
.iv-stage:not(.dragging) .iv-img {
  transition: transform 0.08s ease-out;
}
@keyframes iv-in {
  from {
    opacity: 0;
  }
}
.iv-ph {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 12px;
  width: min(420px, 70vw);
  aspect-ratio: 4 / 3;
  border-radius: 10px;
  background: rgba(255, 255, 255, 0.06);
  color: rgba(255, 255, 255, 0.78);
  font-size: 13px;
}
.iv-spin {
  width: 22px;
  height: 22px;
  border-radius: 50%;
  border: 2px solid rgba(255, 255, 255, 0.22);
  border-top-color: rgba(255, 255, 255, 0.9);
  animation: iv-spin 0.9s linear infinite;
}
@keyframes iv-spin {
  to {
    transform: rotate(360deg);
  }
}
.iv-fail {
  margin: 0;
  color: rgba(255, 255, 255, 0.85);
  font-size: 14px;
}
.iv-pos {
  position: absolute;
  bottom: 18px;
  left: 50%;
  transform: translateX(-50%);
  margin: 0;
  padding: 3px 12px;
  border-radius: 999px;
  background: rgba(20, 26, 34, 0.62);
  color: rgba(255, 255, 255, 0.88);
  font-size: 12px;
  pointer-events: none;
}
@media (prefers-reduced-motion: reduce) {
  .iv-img,
  .iv-spin {
    animation: none;
  }
}
</style>
