<script setup lang="ts">
// 设备页「文件管理」弹框：同一份 MachineFilesPanel 放进居中弹框，没有会话也能浏览这台机器的文件。
// 会话页右栏的「文件夹」与它共用面板，不另起一套文件界面。
// 遮罩、进出场与焦点进出交给通用弹框壳 DialogMotion；Esc 只在没有二次确认框时才关整个弹框，Tab 在弹框内循环。
// 评审稿（主持转用户 v5 评审 A）：原先的窄长一条改成宽弹框——桌面占主区约三分之二（最小 760），左栏列表、
// 右栏预览选中的文件；上传 / 新建目录 / 刷新放标题行，工作区下拉与面包屑同一行；窄屏铺满整屏。
// 弹框挂到 body：行动「设备」页签里开时，详情区是 fixed 的包含块，遮罩只盖住右半区、弹框被压成窄条（用户看到的「又窄又瘦」）。
import { onBeforeUnmount, onMounted, ref } from 'vue'
import DialogMotion from './DialogMotion.vue'
import MachineFilesPanel from './MachineFilesPanel.vue'
import { t } from '../i18n'

const props = defineProps<{ machineId: string; label: string }>()
// 标题行里给文件面板放工具按钮的那一格（同页可能先后开过几次，按机器区分）。
const toolsId = `mfd-tools-${props.machineId.replace(/[^\w-]/g, '_')}`
const emit = defineEmits<{ close: [] }>()

// 先收回再卸：close() 只翻 open，等壳播完离场（closed）再通知上层摘掉。
const open = ref(true)
const dialog = ref<HTMLElement | null>(null)
function close() {
  open.value = false
}

// 里面有二次确认框（删除等）时，Esc 归它：只关确认框，不连带关掉整个文件弹框。
// 只看本弹框里面的：页面别处恰好开着的确认框，不该让这里的 Esc 失灵。
function innerConfirmOpen(): boolean {
  return !!dialog.value?.querySelector('[role="alertdialog"]')
}
function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape' && !e.defaultPrevented && !innerConfirmOpen()) close()
}
function onTab(e: KeyboardEvent) {
  if (e.key !== 'Tab' || innerConfirmOpen()) return
  const root = dialog.value
  if (!root) return
  const items = [...root.querySelectorAll<HTMLElement>('a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])')].filter((el) => !el.closest('[hidden]'))
  if (!items.length) return
  const first = items[0]
  const last = items[items.length - 1]
  const active = document.activeElement
  if (e.shiftKey && (active === first || active === root)) {
    e.preventDefault()
    last.focus()
  } else if (!e.shiftKey && active === last) {
    e.preventDefault()
    first.focus()
  }
}
onMounted(() => window.addEventListener('keydown', onKey))
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
</script>

<template>
  <Teleport to="body">
  <DialogMotion :open="open" class="mfd-host" data-testid="machine-files-dialog" @click.self="close" @closed="emit('close')">
    <section ref="dialog" class="mfd" role="dialog" aria-modal="true" :aria-label="t('machineFiles.menuItem')" @keydown="onTab">
      <header class="mfd-head">
        <h2>{{ t('machineFiles.menuItem') }}</h2>
        <span class="mfd-for">{{ label }}</span>
        <div :id="toolsId" class="mfd-tools"></div>
        <button type="button" class="mfd-x" data-testid="machine-files-close" @click="close">{{ t('common.close') }}</button>
      </header>
      <div class="mfd-body">
        <MachineFilesPanel :machine-id="machineId" :session-root="null" :active="true" wide :tools-to="`#${toolsId}`" />
      </div>
    </section>
  </DialogMotion>
  </Teleport>
</template>

<style scoped>
.mfd-host { --kd-z: var(--z-confirm); padding: 20px; }
.mfd { display: flex; flex-direction: column; width: min(max(760px, 66vw), 1280px, calc(100vw - 40px)); height: min(780px, calc(100dvh - 48px)); box-sizing: border-box; padding: 20px 20px 12px; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 16px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.mfd-head { display: flex; align-items: center; gap: 10px; min-width: 0; }
.mfd-tools { flex: none; display: flex; }
.mfd-head h2 { margin: 0; font-size: 18px; font-weight: 600; }
.mfd-for { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 12.5px; color: var(--ink-2); }
.mfd-x { padding: 6px 12px; font: inherit; font-size: 13px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.mfd-x:hover { border-color: var(--azure-soft, var(--line)); }
.mfd-body { display: flex; flex-direction: column; flex: 1; min-height: 0; margin-top: 14px; }
.mfd :focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
/* 窄屏铺满整屏：只留列表，点文件弹预览框；工具按钮收成图标。 */
@media (max-width: 800px) {
  .mfd-host { padding: 0; }
  .mfd { width: 100vw; height: 100dvh; padding: 14px 14px calc(12px + env(safe-area-inset-bottom, 0px)); border: 0; border-radius: 0; }
  .mfd-head { flex-wrap: wrap; row-gap: 8px; }
  .mfd-tools { order: 3; flex: 1 1 100%; }
  .mfd-tools :deep(.fd-tool-l) { display: none; }
}
</style>
