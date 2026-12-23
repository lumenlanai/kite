<script setup lang="ts">
// 守则页两个弹框（新建 / 编辑、合并）共用的外壳：模态、带标题与底部按钮。
// aria-modal="true"：SettingsDialog 据此让 Esc 只收这个弹框、不连设置一起关。
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { t } from '../../i18n'
import { pushLayer } from '../../util/layerStack'

defineProps<{ title: string; busy?: boolean; /** 内容里有代码或长步骤时放宽。 */ wide?: boolean; testid: string }>()
const emit = defineEmits<{ close: [] }>()

const dialog = ref<HTMLDialogElement>()
// 经共用的层栈收 Esc：弹框里开着下拉或月历时，先收它们，再按一次才关弹框。
let release: (() => void) | undefined
onMounted(() => {
  dialog.value?.showModal()
  release = pushLayer({ inside: () => [dialog.value], close: () => emit('close'), modal: true })
})
onBeforeUnmount(() => release?.())
</script>

<template>
  <Teleport to="body">
    <dialog ref="dialog" class="rds" :class="{ wide }" role="dialog" aria-modal="true" aria-labelledby="rds-title" :data-testid="testid" @cancel.prevent>
      <div class="rds-form">
        <header class="rds-head">
          <h2 id="rds-title">{{ title }}</h2>
          <button type="button" class="rds-x" :aria-label="t('common.close')" :disabled="busy" @click="emit('close')">×</button>
        </header>
        <div class="rds-body"><slot /></div>
        <footer class="rds-foot"><slot name="foot" /></footer>
      </div>
    </dialog>
  </Teleport>
</template>

<style scoped>
.rds {
  margin: auto; box-sizing: border-box; width: min(520px, calc(100vw - 24px)); max-height: calc(100vh - 32px); padding: 0; border: 1px solid var(--line); border-radius: 14px;
  background: var(--paper); color: var(--ink); overflow: hidden; /* 填充只取 backwards：结束后不再有生效的 transform 动画，弹框里 position: fixed 的下拉才不会以弹框为基准错位。 */
  animation: rds-pop .26s cubic-bezier(.22, 1, .36, 1) backwards;
}
.rds.wide { width: min(700px, calc(100vw - 24px)); }
.rds:not([open]) { display: none; }
.rds:focus { outline: none; }
.rds::backdrop { background: rgba(8, 12, 20, .5); animation: rds-fade .2s ease both; }
.rds-form { display: flex; flex-direction: column; max-height: calc(100vh - 34px); }
.rds-head { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 16px 18px 10px 22px; }
.rds-head h2 { margin: 0; font-size: 18px; font-weight: 700; letter-spacing: .01em; }
.rds-x { flex: none; width: 28px; height: 28px; border: 0; border-radius: 8px; background: none; color: var(--ink-faint); font-size: 20px; line-height: 1; cursor: pointer; }
.rds-x:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.rds-body { display: grid; gap: 14px; padding: 4px 22px 14px; overflow-y: auto; min-height: 0; }
.rds-foot { display: flex; justify-content: flex-end; gap: 8px; padding: 12px 22px 16px; border-top: 1px solid var(--line-2); }
@keyframes rds-pop { from { opacity: 0; transform: translateY(8px) scale(.98); } to { opacity: 1; transform: none; } }
@keyframes rds-fade { from { opacity: 0; } to { opacity: 1; } }
@media (prefers-reduced-motion: reduce) { .rds, .rds::backdrop { animation: none; } }
@media (max-width: 640px) {
  .rds, .rds.wide { width: 100vw; max-width: 100vw; margin: auto 0 0; border-radius: 14px 14px 0 0; border-bottom: 0; }
  .rds-foot { padding-bottom: calc(16px + env(safe-area-inset-bottom, 0px)); }
}
</style>

<style>
/* 三个守则弹框共用的表单件（弹框 Teleport 到 body，所以不用 scoped）。 */
.rds-f { display: grid; gap: 6px; min-width: 0; font-size: 12px; color: var(--ink-2); }
.rds-f > span, .rds-f > label { display: flex; align-items: baseline; justify-content: space-between; gap: 8px; }
.rds-input, .rds-area { box-sizing: border-box; width: 100%; padding: 9px 11px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2); color: var(--ink); font: inherit; font-size: 14px; }
.rds-area { resize: vertical; min-height: 64px; line-height: 1.55; }
.rds-input:focus-visible, .rds-area:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.rds-input.bad, .rds-area.bad { border-color: var(--verm-ink); }
.rds-count { color: var(--ink-faint); font-variant-numeric: tabular-nums; }
.rds-count.bad { color: var(--verm-ink); }
.rds-err { margin: 0; color: var(--verm-ink); font-size: 12.5px; line-height: 1.55; text-wrap: pretty; line-break: strict; }
.rds-note { margin: 0; color: var(--ink-2); font-size: 12.5px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.rds-ok { margin: 0; color: var(--teal-ink); font-size: 12.5px; line-height: 1.55; }
.rds-btn { font: inherit; font-size: 13px; padding: 8px 14px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2); color: var(--ink); white-space: nowrap; cursor: pointer; transition: border-color .18s, transform .18s; }
.rds-btn:hover:not(:disabled) { border-color: var(--azure); color: var(--azure); }
.rds-btn:active:not(:disabled) { transform: scale(.97); }
.rds-btn:disabled { opacity: .55; cursor: default; }
.rds-btn.primary { background: var(--azure); border-color: var(--azure); color: var(--on-accent); font-weight: 600; }
.rds-btn.primary:disabled { opacity: 1; background: var(--paper-3); border-color: var(--line); color: var(--ink-faint); }
.rds-btn.primary:hover:not(:disabled) { background: var(--azure-strong); color: var(--on-accent); }
.rds-btn.small { padding: 4px 10px; font-size: 12.5px; }
.rds-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
</style>
