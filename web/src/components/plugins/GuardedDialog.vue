<script setup lang="ts">
// 应用能请云鸢弹出来的权限弹框共用的外框：标题由云鸢写，应用带不进来；Esc 与点遮罩都是关闭。
// 弹出后 500 毫秒内点选正文无效：应用不能趁用户正要点那个位置时把它弹出来。
import { onBeforeUnmount, onMounted, ref } from 'vue'

defineOptions({ inheritAttrs: false })
defineProps<{ title: string }>()
const emit = defineEmits<{ close: [] }>()
const armed = ref(false)
let timer: ReturnType<typeof setTimeout> | undefined
function guard(e: Event) {
  if (armed.value) return
  e.stopPropagation()
  e.preventDefault()
}
const onKey = (e: KeyboardEvent) => { if (e.key === 'Escape') emit('close') }
onMounted(() => {
  timer = setTimeout(() => { armed.value = true }, 500)
  window.addEventListener('keydown', onKey)
})
onBeforeUnmount(() => { clearTimeout(timer); window.removeEventListener('keydown', onKey) })
</script>

<template>
  <Teleport to="body">
    <div v-bind="$attrs" class="apd-mask" @click.self="emit('close')">
      <div class="apd-box" role="dialog" aria-modal="true" :aria-label="title" :data-armed="armed">
        <h2 class="apd-title">{{ title }}</h2>
        <div @click.capture="guard"><slot></slot></div>
        <div class="apd-acts"><slot name="acts"></slot></div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.apd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.apd-box { box-sizing: border-box; width: min(560px, 94vw); max-height: calc(100dvh - 40px); overflow-y: auto; padding: 22px 24px; border: 1px solid var(--line); border-radius: 14px; background: var(--paper-2); box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.apd-title { margin: 0 0 14px; color: var(--ink); font-size: 16px; font-weight: 600; overflow-wrap: anywhere; }
.apd-acts { display: flex; align-items: center; justify-content: flex-end; gap: 8px; margin-top: 18px; }
:slotted(.apd-note) { flex: 1 1 auto; min-width: 0; color: var(--ink-faint); font-size: 12px; }
</style>
