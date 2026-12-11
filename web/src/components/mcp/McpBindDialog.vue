<script setup lang="ts">
// 「绑定账号」弹框：访问令牌类填一个令牌；网页登录授权类打开登录页，在新页面完成登录后回到这里。
// 令牌被服务拒绝时说明贴在输入框下面预留好的位置，保留输入；授权状态行固定占位：（空）→「等待你完成登录…」→「已授权」，
// 弹框高度全程不变。结果另走顶部浮层。令牌只在这个输入框里存在，保存后即清空，不进地址栏、不进存储。
import { computed, onBeforeUnmount, ref } from 'vue'
import { t } from '../../i18n'
import { toast, toastError } from '../../composables/useToast'
import { McpApiError, mcpApi, mcpErrorText } from '../../api/mcpServicesApi'
import type { MCPServiceView } from '../../api/mcpServices'
import PhraseText from '../PhraseText.vue'

const props = defineProps<{ service: MCPServiceView }>()
const emit = defineEmits<{ close: []; bound: [] }>()

const token = ref('')
const busy = ref(false)
const rejected = ref(false)
const phase = ref<'idle' | 'waiting' | 'done'>('idle')
let poll: ReturnType<typeof setInterval> | undefined
const isOAuth = computed(() => props.service.authKind === 'oauth')
const status = computed(() => (phase.value === 'waiting' ? t('mcp.bind.waiting') : phase.value === 'done' ? t('mcp.bind.done') : ''))

function connected() {
  clearInterval(poll)
  phase.value = 'done'
  toast(t('mcp.toast.connected', { name: props.service.displayName }))
  emit('bound')
}

async function saveToken() {
  if (busy.value || !token.value.trim()) return
  busy.value = true
  rejected.value = false
  try {
    await mcpApi.bindToken(props.service.id, token.value.trim())
    token.value = ''
    // 绑定前读不到工具列表的服务：绑定好就顺手把清单读上来。
    if (props.service.setup === 'catalog_needs_binding') await mcpApi.refresh(props.service.id).catch(() => undefined)
    connected()
    emit('close')
  } catch (e) {
    if (e instanceof McpApiError && e.code === 'mcp_binding_invalid') rejected.value = true
    else toastError(mcpErrorText(e))
  } finally {
    busy.value = false
  }
}

async function openSignIn() {
  if (busy.value) return
  busy.value = true
  try {
    const { authorizeUrl } = await mcpApi.bindStart(props.service.id)
    // 交给浏览器打开的链接只收 http(s)。
    if (!/^https?:\/\//i.test(authorizeUrl)) throw new McpApiError('mcp_auth_url_invalid', 422)
    window.open(authorizeUrl, '_blank', 'noopener')
    phase.value = 'waiting'
    clearInterval(poll)
    poll = setInterval(async () => {
      try {
        if ((await mcpApi.binding(props.service.id)).access === 'authorized') connected()
      } catch { /* 读不到就下一轮再读 */ }
    }, 2000)
  } catch (e) {
    toastError(mcpErrorText(e))
  } finally {
    busy.value = false
  }
}
onBeforeUnmount(() => { clearInterval(poll); token.value = '' })
</script>

<template>
  <div class="mbd-mask" data-testid="mcp-bind-mask" @click.self="emit('close')" @keydown.esc="emit('close')">
    <form class="mbd" role="dialog" aria-modal="true" aria-labelledby="mbd-title" :aria-busy="busy" data-testid="mcp-bind-dialog" @submit.prevent="isOAuth ? openSignIn() : saveToken()">
      <header class="mbd-head">
        <h2 id="mbd-title">{{ t('mcp.bind.title') }}</h2>
        <button type="button" class="mbd-x" :aria-label="t('mcp.dlg.close')" data-testid="mcp-bind-close" @click="emit('close')">✕</button>
      </header>
      <p class="mbd-name">{{ service.displayName }}</p>
      <div class="mbd-body">
        <template v-if="isOAuth">
          <p class="mbd-lead"><PhraseText :text="t('mcp.bind.oauthLead')" /></p>
          <p class="mbd-status" role="status" data-testid="mcp-bind-status" :data-phase="phase">{{ status }}</p>
        </template>
        <p v-if="!isOAuth" class="mbd-lead mbd-gap" data-testid="mcp-bind-lead"><PhraseText :text="t('mcp.bind.tokenLead')" /></p>
        <label v-if="!isOAuth" class="mbd-field">
          <span class="mbd-label">{{ t('mcp.bind.token') }}</span>
          <input v-model="token" class="mbd-input" type="password" autocomplete="new-password" spellcheck="false" :readonly="busy" data-testid="mcp-bind-token" @input="rejected = false" />
          <span class="mbd-err" role="alert" data-testid="mcp-bind-error">{{ rejected ? t('mcp.bind.tokenRejected') : '' }}</span>
        </label>
      </div>
      <div class="mbd-acts">
        <button type="button" class="mbd-btn" data-testid="mcp-bind-cancel" @click="emit('close')">{{ t('common.cancel') }}</button>
        <button v-if="isOAuth" type="submit" class="mbd-btn primary" :disabled="busy" data-testid="mcp-bind-open">{{ t('mcp.bind.open') }}</button>
        <button v-else type="submit" class="mbd-btn primary" :disabled="busy || !token.trim()" data-testid="mcp-bind-save">{{ t('mcp.bind.save') }}</button>
      </div>
    </form>
  </div>
</template>

<style scoped>
.mbd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.mbd { display: flex; flex-direction: column; box-sizing: border-box; width: min(440px, 100%); height: 300px; padding: 22px 24px 20px; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 16px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.mbd-head { flex: none; display: flex; align-items: center; gap: 10px; }
.mbd-head h2 { flex: 1; min-width: 0; margin: 0; font-size: 18px; font-weight: 600; }
.mbd-x { flex: none; width: 28px; height: 28px; font: inherit; font-size: 14px; color: var(--ink-2); background: transparent; border: 0; border-radius: 8px; cursor: pointer; }
.mbd-x:hover { background: var(--paper-3); }
.mbd-name { flex: none; margin: 4px 0 0; font-size: 13px; color: var(--ink-2); overflow-wrap: anywhere; }
.mbd-body { flex: 1 1 auto; min-height: 0; margin-top: 12px; }
.mbd-lead { margin: 0; font-size: 13.5px; line-height: 1.7; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
/* 状态行固定占位：从空到「等待…」到「已授权」，弹框高度不变。 */
.mbd-status { min-height: 22px; margin: 10px 0 0; font-size: 13px; line-height: 22px; color: var(--ink-2); }
.mbd-status[data-phase='done'] { color: var(--teal-ink); }
.mbd-field { display: grid; gap: 4px; }
.mbd-label { font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.mbd-input { display: block; width: 100%; box-sizing: border-box; padding: 9px 12px; font: inherit; font-size: 14px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; }
.mbd-input:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.mbd-err { min-height: 18px; font-size: 12px; line-height: 18px; color: var(--vermilion); }
.mbd-gap { margin-bottom: 12px; }
.mbd-acts { flex: none; display: flex; justify-content: flex-end; gap: 10px; }
.mbd-btn { min-width: 76px; padding: 9px 16px; font: inherit; font-size: 13px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.mbd-btn:disabled { opacity: .6; cursor: default; }
.mbd-btn.primary { color: var(--on-accent); background: var(--azure); border-color: var(--azure); }
.mbd :focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.mbd .mbd-input:focus-visible { outline: none; }
@media (max-width: 640px) {
  .mbd-mask { align-items: flex-end; padding: 0; }
  .mbd { width: 100vw; border-radius: 16px 16px 0 0; padding: 18px 16px calc(16px + env(safe-area-inset-bottom, 0px)); }
}
</style>
