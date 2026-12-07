<script setup lang="ts">
// 「服务器」几个弹框共用的外壳：遮罩 + 表单卡片 + 标题 + 正文槽 + 按钮槽。尺度与设备基本信息弹框一致；窄屏改成底部抽屉。
// 挂到 body：设备页主区有入场动画（transform），fixed 的参照会被它困住。
// 外壳类名用 srv-dlg：团队版会加载 team.css，其中全局 `.sd` 是 8px 状态圆点，同名会把弹框压扁。
import { nextTick, onBeforeUnmount, onMounted, ref } from 'vue'

const props = defineProps<{ title: string; busy?: boolean; testid?: string }>()
const emit = defineEmits<{ close: []; submit: [] }>()
const card = ref<HTMLElement | null>(null)

function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape' && !props.busy) emit('close')
}
onMounted(() => {
  window.addEventListener('keydown', onKey)
  void nextTick(() => {
    const first = card.value?.querySelector<HTMLElement>('input:not([type=radio]):not([type=hidden]), textarea') ?? card.value?.querySelector<HTMLElement>('button')
    first?.focus()
  })
})
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
</script>

<template>
  <Teleport to="body">
    <div class="sd-mask" @click.self="!busy && emit('close')">
      <form ref="card" class="srv-dlg" role="dialog" aria-modal="true" :aria-label="title" :aria-busy="busy" :data-testid="testid" @submit.prevent="emit('submit')">
        <header class="sd-head"><h2>{{ title }}</h2><slot name="head" /></header>
        <div class="sd-body"><slot /></div>
        <div class="sd-acts"><slot name="actions" /></div>
      </form>
    </div>
  </Teleport>
</template>

<style scoped>
.sd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.srv-dlg { display: flex; flex-direction: column; width: min(460px, 100%); max-height: calc(100dvh - 40px); box-sizing: border-box; padding: 24px; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 16px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.sd-head { display: grid; gap: 6px; }
.sd-head h2 { margin: 0; font-size: 18px; font-weight: 600; line-height: 1.35; overflow-wrap: anywhere; }
.sd-body { display: flex; flex-direction: column; gap: 12px; min-height: 0; margin-top: 16px; overflow-y: auto; overscroll-behavior: contain; }
.sd-acts { display: flex; justify-content: flex-end; gap: 10px; margin-top: 22px; }
.srv-dlg :focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
@media (max-width: 600px) {
  .sd-mask { align-items: flex-end; padding: 0; }
  .srv-dlg { width: 100%; max-height: 92dvh; padding: 22px 18px calc(18px + env(safe-area-inset-bottom, 0px)); border-radius: 18px 18px 0 0; }
}
</style>
<style src="./serverDialog.css"></style>
