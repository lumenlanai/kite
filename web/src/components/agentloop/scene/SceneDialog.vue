<script setup lang="ts">
// 场景里三个弹框（目标与达成条件 / 交付 / 已下班）共用的外壳：像素便签纸外观由 scene.css 给；
// 用 <dialog> 打开，不进文档流；表头吸顶，只在正文里滚动（不出现双滚动条）；Esc 或点背景关闭，焦点回到被点的东西。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { t } from '../../../i18n'
import { useThemeStore } from '../../../stores/theme'
import { sceneCssVars } from './sceneSprites'

defineProps<{ title: string; testid: string }>()
const emit = defineEmits<{ close: [] }>()
const el = ref<HTMLDialogElement>()
const theme = useThemeStore()
const vars = computed(() => sceneCssVars(theme.resolved === 'dark' ? 'dark' : 'light', typeof window === 'undefined' ? 1 : window.devicePixelRatio || 1))
// 正文滚离顶部时，顶端加一道渐隐：被截的半行淡出，不硬切在标题下面。
const scrolled = ref(false)
const opener = typeof document === 'undefined' ? null : (document.activeElement as HTMLElement | null)

onMounted(() => {
  const d = el.value
  if (!d) return
  // happy-dom / 老浏览器没有 showModal：退回 open 属性，至少内容可见、可关。
  if (typeof d.showModal === 'function') {
    if (!d.open) d.showModal()
  } else d.setAttribute('open', '')
  d.querySelector<HTMLElement>('[data-autofocus]')?.focus()
})
onBeforeUnmount(() => {
  if (el.value?.open && typeof el.value.close === 'function') el.value.close()
  opener?.focus?.()
})
</script>

<template>
  <Teleport to="body">
    <dialog ref="el" class="scene-dialog scene-frame" :style="vars" :data-testid="testid" :aria-label="title" @cancel.prevent="emit('close')" @click.self="emit('close')">
      <header class="scene-dialog-head">
        <h2>{{ title }}</h2>
        <button type="button" class="scene-dialog-x" data-autofocus :aria-label="t('actionCodename.scene.close')" @click="emit('close')">×</button>
      </header>
      <div class="scene-dialog-body" :data-scrolled="scrolled ? '1' : undefined" @scroll="scrolled = ($event.target as HTMLElement).scrollTop > 0"><slot /></div>
    </dialog>
  </Teleport>
</template>
