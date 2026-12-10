<script setup lang="ts">
// 插槽 agentKey.fill 的核心默认：没有版本给填写框时（例如个人版），DeepSeek 密钥在云鸢自带的输入框里填。
// embedded：「等你决定」填写卡里的那一份，只放表单；否则是机器设置等处打开的弹框。
// 弹框外观与密钥页的填写框（KeyEditDialog）一样：原生 <dialog>，自带焦点圈定、背后页面不可点，关掉后焦点还给打开它的按钮；
// 正在保存时 Esc、点遮罩、×、「取消」一律不理，免得请求发到一半把框拆掉。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { t } from '../../i18n'
import { useAgentKeyWords } from '../../composables/useAgentKeyWords'
import type { AgentKeyVersion } from '../../wire/events'
import AgentKeyFillForm from './AgentKeyFillForm.vue'

const props = defineProps<{ agent: string; embedded?: boolean; replace?: boolean; decisionId?: string; expected?: AgentKeyVersion | null; silent?: boolean }>()
const emit = defineEmits<{ done: [saved: boolean]; close: [] }>()

const words = useAgentKeyWords(() => props.agent)
const intent = computed(() => (props.replace ? 'replace' : 'setup'))
const title = computed(() => (props.replace ? words.value.dialogReplace : words.value.dialogSetup))

const dialog = ref<HTMLDialogElement>()
const form = ref<InstanceType<typeof AgentKeyFillForm>>()
const busy = ref(false)

function close() {
  if (!busy.value) emit('close')
}
// 点在 <dialog> 自身（= 卡片外的遮罩区）才算点遮罩。
function onBackdrop(e: MouseEvent) {
  if (e.target === e.currentTarget) close()
}
// 浏览器在连按 Esc 时可能不再派发 cancel、直接关掉 <dialog>：忙就重新打开，不忙就当成用户关了。
let leaving = false
function onNativeClose() {
  if (leaving) return
  if (busy.value) dialog.value?.showModal?.()
  else emit('close')
}

let opener: HTMLElement | null = null
onMounted(() => {
  if (props.embedded) return
  opener = document.activeElement instanceof HTMLElement ? document.activeElement : null
  dialog.value?.showModal?.()
  form.value?.focus()
})
onBeforeUnmount(() => {
  if (props.embedded) return
  leaving = true
  if (dialog.value?.open) dialog.value.close?.()
  if (opener?.isConnected) opener.focus()
})
</script>

<template>
  <AgentKeyFillForm v-if="embedded" embedded :agent="agent" :intent="intent" :decision-id="decisionId" :expected="expected" @done="emit('done', $event)" />
  <Teleport v-else to="body">
    <dialog
      ref="dialog"
      class="akd"
      aria-labelledby="akd-t"
      data-testid="agent-key-fill-dialog"
      @cancel.prevent="close"
      @close="onNativeClose"
      @click="onBackdrop"
    >
      <div class="akd-card">
        <header class="akd-head">
          <h2 id="akd-t">{{ title }}</h2>
          <button type="button" class="akd-x" :aria-label="t('common.close')" :disabled="busy" data-testid="agent-key-fill-close" @click="close">
            <i class="wb-ico" style="--src: url(/icons/wb/close.svg)" aria-hidden="true"></i>
          </button>
        </header>
        <AgentKeyFillForm ref="form" :agent="agent" :intent="intent" :decision-id="decisionId" :expected="expected" :silent="silent" @busy="busy = $event" @cancel="close" @done="emit('done', $event)" />
      </div>
    </dialog>
  </Teleport>
</template>

<style scoped>
/* 与 KeyEditDialog 同一个遮罩与卡片。 */
.akd { position: fixed; inset: 0; width: 100vw; height: 100vh; max-width: none; max-height: none; margin: 0; padding: 0; border: 0; background: transparent; color: var(--ink); display: grid; place-items: center; }
.akd:not([open]) { display: none; }
.akd:focus { outline: none; }
.akd::backdrop { background: rgba(var(--mask-rgb), .32); backdrop-filter: blur(2px); animation: akd-fade .2s both; }
.akd-card { box-sizing: border-box; width: min(440px, calc(100vw - 32px)); max-height: calc(100vh - 48px); overflow: auto; padding: 18px 22px 16px; border-radius: 14px; background: var(--paper-2); box-shadow: 0 24px 64px rgba(var(--shadow-rgb), .22); animation: akd-pop .38s cubic-bezier(.34, 1.56, .64, 1) both; }
@keyframes akd-fade { from { opacity: 0; } }
@keyframes akd-pop { from { opacity: 0; transform: translateY(8px) scale(.96); } }
.akd-head { display: flex; align-items: center; gap: 8px; margin: 0 0 12px; }
h2 { flex: 1; min-width: 0; margin: 0; font-size: 16px; font-weight: 600; overflow-wrap: anywhere; }
.akd-x { display: grid; place-items: center; width: 28px; height: 28px; border: 0; border-radius: 7px; background: none; color: var(--ink-faint); cursor: pointer; }
.akd-x:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.akd-x:disabled { opacity: .4; cursor: not-allowed; }
.akd-x .wb-ico { width: 14px; height: 14px; }
@media (prefers-reduced-motion: reduce) { .akd-card, .akd::backdrop { animation: none; } }
</style>
