<script setup lang="ts">
// 新建、编辑、更换密钥和响应智能体的粘贴请求共用同一弹框。
// 云鸢只画遮罩、外壳与标题；表单、值的输入框和底栏都在密钥保管应用的嵌入框里——值不经过云鸢。删除也在框里（二次确认）。
// 原生 <dialog>（同 ActionRenameDialog）：showModal 自带焦点进入与圈定、背后的页面不可点；关掉后焦点还给打开它的按钮。
// request 模式：框对着一条智能体的密钥请求（嵌入 /embed/request/:id，打不开时退到密钥保管应用的 /requests/:id），
// 结果里带回的请求号对不上就丢弃（expectId）。牌堆里的卡与推送深链都开这同一个框，见 SecretRequestHost.vue。
// request 模式下框报 gone（这条请求已经被处理或撤回）：不出退路，交给调用方收起（gone 事件）。
// 框里正在提交（busy）时 Esc、点遮罩、×、框自己发来的「关闭」一律不理，免得提交到一半把框拆掉。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { t } from '../../i18n'
import { useAgentKeyWords } from '../../composables/useAgentKeyWords'
import KeytailFrame from './KeytailFrame.vue'
import type { FrameErrorCode, FrameOutcome } from './frameProtocol'

const props = defineProps<{
  mode: 'new' | 'edit' | 'rotate' | 'request' | 'agentKey'
  /** agentKey 模式：这把密钥属于哪一家智能体（标题里的名字取它的显示名）。 */
  agent?: string
  /** agentKey 模式：true = 更换（标题「更换 DeepSeek 密钥」），否则是第一次填写。 */
  replace?: boolean
  credentialId?: string
  name?: string
  /** request 模式：对着哪一条请求（编号 + 种类 + 名称，标题用）。 */
  request?: { id: string; kind: 'provide' | 'rotate' | 'edit' | 'delete'; name: string; usesSaved?: boolean }
}>()
const emit = defineEmits<{ close: []; done: [FrameOutcome]; gone: []; busy: [boolean] }>()

const dialog = ref<HTMLDialogElement>()
const busy = ref(false)
function onBusy(v: boolean) {
  busy.value = v
  emit('busy', v)
}
function onError(code: FrameErrorCode) {
  if (code === 'gone' && props.mode === 'request') emit('gone')
}
const keyWords = useAgentKeyWords(() => props.agent ?? '')
const title = computed(() => {
  if (props.mode === 'agentKey') return props.replace ? keyWords.value.dialogReplace : keyWords.value.dialogSetup
  const r = props.request
  if (props.mode === 'request' && r) {
    if (r.kind === 'rotate') return t('keys.edit.titleRotate', { name: r.name })
    if (r.kind === 'edit') return t('keys.edit.titleRequestEdit', { name: r.name })
    if (r.kind === 'delete') return t('keys.edit.titleRequestDelete', { name: r.name })
    if (r.usesSaved) return t('keys.edit.titleRequestUse', { name: r.name })
    return t('keys.edit.titleRequest', { name: r.name })
  }
  if (props.mode === 'new') return t('keys.edit.titleNew')
  if (props.mode === 'rotate') return t('keys.edit.titleRotate', { name: props.name ?? '' })
  return t('keys.edit.titleEdit', { name: props.name ?? '' })
})
const path = computed(() => {
  // agentKey：账号下 DeepSeek 的运行时密钥，密钥保管应用里同一个框；打不开时退到整页（新标签页，noopener）。
  if (props.mode === 'agentKey') return '/embed/runtime/deepseek'
  if (props.mode === 'request') return `/embed/request/${encodeURIComponent(props.request?.id ?? '')}`
  return props.mode === 'new' ? '/embed/credential/new' : `/embed/credential/${encodeURIComponent(props.credentialId ?? '')}/${props.mode}`
})
const fallbackPath = computed(() => (props.mode === 'request' ? `/requests/${encodeURIComponent(props.request?.id ?? '')}` : props.mode === 'agentKey' ? '/runtime/deepseek' : '/'))
const expectId = computed(() => (props.mode === 'request' ? props.request?.id : props.mode === 'new' || props.mode === 'agentKey' ? undefined : props.credentialId))

function close() {
  if (!busy.value) emit('close')
}
// 点在 <dialog> 自身（= 卡片外的遮罩区）才算点遮罩；卡片里的点击 target 是里面的元素。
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
  opener = document.activeElement instanceof HTMLElement ? document.activeElement : null
  dialog.value?.showModal?.()
})
onBeforeUnmount(() => {
  leaving = true
  if (dialog.value?.open) dialog.value.close?.()
  if (opener?.isConnected) opener.focus()
})
</script>

<template>
  <Teleport to="body">
    <dialog
      ref="dialog"
      class="ke"
      aria-labelledby="ke-t"
      data-testid="key-edit-dialog"
      @cancel.prevent="close"
      @close="onNativeClose"
      @click="onBackdrop"
    >
      <div class="ke-card">
        <header class="ke-head">
          <h2 id="ke-t">{{ title }}</h2>
          <button type="button" class="ke-x" :aria-label="t('common.close')" :disabled="busy" data-testid="key-edit-close" @click="close">
            <i class="wb-ico" style="--src: url(/icons/wb/close.svg)" aria-hidden="true"></i>
          </button>
        </header>
        <KeytailFrame
          :path="path"
          :fallback-path="fallbackPath"
          :expect-id="expectId"
          :fallback-text="t('keys.frame.fallbackEdit')"
          :gone-handled="mode === 'request'"
          @busy="onBusy"
          @error="onError"
          @result="emit('done', $event.outcome)"
          @close="close"
        />
      </div>
    </dialog>
  </Teleport>
</template>

<style scoped>
/* <dialog> 自身铺满视口当遮罩层（点它 = 点遮罩），卡片居中；外观沿用原来的遮罩与卡片。 */
.ke { position: fixed; inset: 0; width: 100vw; height: 100vh; max-width: none; max-height: none; margin: 0; padding: 0; border: 0; background: transparent; color: var(--ink); display: grid; place-items: center; }
.ke:not([open]) { display: none; }
.ke:focus { outline: none; }
.ke::backdrop { background: rgba(var(--mask-rgb), .32); backdrop-filter: blur(2px); animation: ke-fade .2s both; }
.ke-card { width: min(520px, calc(100vw - 32px)); max-height: calc(100vh - 48px); overflow: auto; padding: 18px 22px 16px; border-radius: 14px; background: var(--paper-2); box-shadow: 0 24px 64px rgba(var(--shadow-rgb), .22); animation: ke-pop .38s cubic-bezier(.34, 1.56, .64, 1) both; }
@keyframes ke-fade { from { opacity: 0; } }
@keyframes ke-pop { from { opacity: 0; transform: translateY(8px) scale(.96); } }
.ke-head { display: flex; align-items: center; gap: 8px; margin: 0 0 12px; }
h2 { flex: 1; min-width: 0; margin: 0; font-size: 16px; font-weight: 600; overflow-wrap: anywhere; }
.ke-x { display: grid; place-items: center; width: 28px; height: 28px; border: 0; border-radius: 7px; background: none; color: var(--ink-faint); cursor: pointer; }
.ke-x:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.ke-x:disabled { opacity: .4; cursor: not-allowed; }
.ke-x .wb-ico { width: 14px; height: 14px; }
@media (prefers-reduced-motion: reduce) { .ke-card, .ke::backdrop { animation: none; } }
</style>
