<script setup lang="ts">
// 登录自建服务：设置 · 插件页签右栏里的视图，不另开弹框。
// 插件声明了「填密钥」的连接方式时，录入整块交给保险箱区块（VaultConnect）。
// 每人用自己账号的服务：点「去登录」在新窗口打开对方的登录页，回来后这里显示已登录；填令牌的服务：在这里填好保存。
import { computed, ref } from 'vue'
import { PluginApiError, pluginsApi, type PluginView } from '../../api/plugins'
import { toastError } from '../../composables/useToast'
import VaultConnect from '../vault/VaultConnect.vue'
import PluginFoot from './PluginFoot.vue'
import PluginPaneHead from './PluginPaneHead.vue'
import { pname, pt } from './pluginText'

const props = defineProps<{ plugin: PluginView }>()
const emit = defineEmits<{ back: []; done: [plugin: PluginView] }>()
const oauth = computed(() => props.plugin.custom?.authKind === 'oauth')
const secret = computed(() => props.plugin.permissions.connect?.find((m) => m.kind === 'secret' && !m.unavailable))
const vault = ref<InstanceType<typeof VaultConnect> | null>(null)
const token = ref('')
const busy = ref(false)
const err = ref('')
const waiting = ref(false)

async function connect() {
  const v = vault.value
  if (busy.value || !secret.value || !v?.ready) return
  busy.value = true
  try {
    emit('done', await pluginsApi.connectSecret(props.plugin, secret.value.id, v.value()))
  } catch (e) {
    if (!v.fail(e instanceof PluginApiError ? e.code : '')) toastError(pt('plugins.toast.failed'))
  } finally {
    busy.value = false
  }
}
async function go() {
  if (secret.value) return connect()
  if (busy.value) return
  busy.value = true
  err.value = ''
  try {
    const r = await pluginsApi.signIn(props.plugin, oauth.value ? undefined : token.value)
    if (r.authorizeUrl && /^https?:\/\//i.test(r.authorizeUrl)) {
      window.open(r.authorizeUrl, '_blank', 'noopener')
      waiting.value = true
    }
    token.value = ''
    if (r.plugin) emit('done', r.plugin)
  } catch {
    err.value = pt(oauth.value ? 'plugins.toast.failed' : 'plugins.signin.badToken')
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <PluginPaneHead :title="pt('plugins.signin.title', { name: pname(plugin) })" back @back="emit('back')" />
  <div class="psi" :class="{ wide: secret }" data-testid="plugin-signin" :data-auth="plugin.custom?.authKind">
    <VaultConnect v-if="secret" ref="vault" :plugin="plugin" :method="secret" :busy="busy" @submit="go" />
    <template v-else-if="oauth">
      <p class="psi-p">{{ pt('plugins.signin.oauthLine', { host: plugin.custom?.endpointHost ?? '' }) }}</p>
      <p class="psi-p psi-faint">{{ pt(waiting ? 'plugins.signin.waiting' : 'plugins.signin.oauthHint') }}</p>
    </template>
    <label v-else class="psi-f">
      <span class="psi-l">{{ pt('plugins.form.token') }}</span>
      <input v-model="token" class="psi-in" type="password" autocomplete="off" :aria-invalid="!!err" data-testid="plugin-signin-token" @input="err = ''" @keydown.enter.prevent="go" />
      <span class="psi-h" :class="{ bad: err }">{{ err || pt('plugins.form.tokenHint') }}</span>
    </label>
  </div>
  <PluginFoot>
    <span v-if="err && oauth" class="pf-msg bad" role="alert">{{ err }}</span>
    <button type="button" class="primary" :disabled="busy || (secret ? !vault?.ready : !oauth && !token.trim())" data-testid="plugin-signin-go" @click="go">{{ pt(secret ? (vault?.saving ? 'vault.pick.save' : 'vault.pick.go') : oauth ? 'plugins.signin.go' : 'plugins.form.save') }}</button>
  </PluginFoot>
</template>

<style scoped>
.psi { display: grid; gap: 8px; max-width: 560px; padding: 16px 18px 20px; }
.psi.wide { max-width: none; }
.psi-p { margin: 0; font-size: 13.5px; line-height: 1.7; color: var(--ink); text-wrap: pretty; line-break: strict; }
.psi-faint { color: var(--ink-2); font-size: 12.5px; }
.psi-f { display: grid; gap: 6px; }
.psi-l { font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.psi-in { display: block; width: 100%; box-sizing: border-box; padding: 8px 12px; font: inherit; font-size: 13.5px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; }
.psi-in:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.psi-in[aria-invalid='true'] { border-color: var(--vermilion); }
.psi-h { min-height: 1.6em; font-size: 12px; line-height: 1.6; color: var(--ink-faint); }
.psi-h.bad { color: var(--verm-ink); }
</style>
