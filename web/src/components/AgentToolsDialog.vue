<script setup lang="ts">
// 「编码工具」弹框：正文就是设备页原来放在右栏里的那张列表（AgentInstallList），状态、按钮、乐观「正在安装」、确认框原样复用。
// 宽屏居中；窄屏是贴底抽屉。列表区自己滚动，标题与关闭钮固定。
// 挂到 body：右栏在窄屏是带位移的抽屉，固定定位的弹框会被它框住。
import { computed, onBeforeUnmount, onMounted } from 'vue'
import AgentInstallList from './AgentInstallList.vue'
import DialogMotion from './DialogMotion.vue'
import { t } from '../i18n'
import type { Machine } from '../wire/view'

const props = defineProps<{ machine: Machine; open: boolean }>()
const emit = defineEmits<{ close: []; closed: []; upgrade: [] }>()

const title = computed(() => t('install.dialog.title', { name: props.machine.displayName || props.machine.hostname || props.machine.id }))

// Esc 不论焦点在哪都关弹框（确认框先收时 Esc 归它，不连带关掉这里）。
function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape' && props.open && !e.defaultPrevented && !document.querySelector('[role="alertdialog"]')) emit('close')
}
onMounted(() => window.addEventListener('keydown', onKey))
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
</script>

<template>
  <Teleport to="body">
    <DialogMotion :open="open" class="atd-host" data-testid="agent-tools-dialog" @click.self="emit('close')" @closed="emit('closed')">
      <section class="atd" role="dialog" aria-modal="true" :aria-label="title">
        <header class="atd-head">
          <h2 class="atd-title" data-testid="agent-tools-title">{{ title }}</h2>
          <button type="button" class="atd-x" data-testid="agent-tools-close" @click="emit('close')">{{ t('common.close') }}</button>
        </header>
        <div class="atd-body" data-testid="agent-tools-body">
          <AgentInstallList :machine="machine" :heading="false" @upgrade="emit('upgrade')" />
        </div>
      </section>
    </DialogMotion>
  </Teleport>
</template>

<style scoped>
.atd-host { --kd-z: var(--z-confirm); padding: 20px; }
.atd { display: flex; flex-direction: column; box-sizing: border-box; width: min(560px, calc(100vw - 40px)); max-height: min(80dvh, calc(100dvh - 40px)); color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 14px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); overflow: hidden; outline: 0; }
.atd-head { flex: none; display: flex; align-items: baseline; gap: 10px; padding: 18px 22px 6px; min-width: 0; }
.atd-title { flex: 1 1 auto; min-width: 0; margin: 0; font-size: 16px; font-weight: 600; overflow-wrap: anywhere; }
.atd-x { flex: none; padding: 3px 12px; font: inherit; font-size: 12px; color: var(--ink-2); background: transparent; border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.atd-x:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.atd-body { flex: 1 1 auto; min-height: 0; padding: 0 22px 18px; overflow-y: auto; overscroll-behavior: contain; }
.atd-body :deep(.ail) { margin-top: 4px; }
@media (max-width: 640px) {
  .atd-host { align-items: flex-end; padding: 0; }
  .atd { width: 100vw; max-height: 85dvh; border-radius: 16px 16px 0 0; }
  .atd-head { padding: 16px 16px 4px; }
  .atd-body { padding: 0 16px calc(14px + env(safe-area-inset-bottom, 0px)); }
}
</style>
