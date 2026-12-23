<script setup lang="ts">
// 登录自建服务：设置 · 插件页签右栏里的视图，不另开弹框。
// 每人用自己账号的服务：点「去登录」在新窗口打开对方的登录页，等着的时候每隔几秒、以及人回到这一页时看一次，登录好了就回到详情；填令牌的服务：在这里填好保存。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { pluginsApi, type PluginView } from '../../api/plugins'
import { openWaiting } from './connectWindow'
import PluginFoot from './PluginFoot.vue'
import PluginPaneHead from './PluginPaneHead.vue'
import { pname, pt } from './pluginText'

const props = defineProps<{ plugin: PluginView }>()
const emit = defineEmits<{ back: []; done: [plugin: PluginView] }>()
const oauth = computed(() => props.plugin.custom?.authKind === 'oauth')
const token = ref('')
const busy = ref(false)
const err = ref('')
const waiting = ref(false)

async function go() {
  if (busy.value) return
  busy.value = true
  err.value = ''
  // 窗口要在点击的当下打开，拿到地址再换过去。
  let w = oauth.value ? openWaiting() : null
  try {
    const r = await pluginsApi.signIn(props.plugin, oauth.value ? undefined : token.value)
    if (r.authorizeUrl && /^https?:\/\//i.test(r.authorizeUrl)) {
      if (w) { w.opener = null; w.location.replace(r.authorizeUrl); w = null } else window.open(r.authorizeUrl, '_blank', 'noopener')
      waiting.value = true
    }
    token.value = ''
    if (r.plugin) emit('done', r.plugin)
  } catch {
    err.value = pt(oauth.value ? 'plugins.toast.failed' : 'plugins.signin.badToken')
  } finally {
    w?.close()
    busy.value = false
  }
}

const POLL_MS = 3000
let looking = false
let gone = false
async function look() {
  if (!waiting.value || looking || document.visibilityState === 'hidden') return
  looking = true
  try {
    const p = await pluginsApi.get(props.plugin.installId)
    if (!gone && waiting.value && p.credentialState === 'ready') { waiting.value = false; emit('done', p) }
  } catch { /* 这次没读到，下次再看 */ } finally { looking = false }
}
let timer: ReturnType<typeof setInterval> | undefined
onMounted(() => {
  timer = setInterval(look, POLL_MS)
  window.addEventListener('focus', look)
  document.addEventListener('visibilitychange', look)
})
onBeforeUnmount(() => {
  gone = true
  clearInterval(timer)
  window.removeEventListener('focus', look)
  document.removeEventListener('visibilitychange', look)
})
</script>

<template>
  <PluginPaneHead :title="pt('plugins.signin.title', { name: pname(plugin) })" back @back="emit('back')" />
  <div class="psi" data-testid="plugin-signin" :data-auth="plugin.custom?.authKind">
    <template v-if="oauth">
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
    <button type="button" class="primary" :disabled="busy || (!oauth && !token.trim())" data-testid="plugin-signin-go" @click="go">{{ pt(oauth ? 'plugins.signin.go' : 'plugins.form.save') }}</button>
  </PluginFoot>
</template>

<style scoped>
.psi { display: grid; gap: 8px; padding: 16px 18px 20px; }
.psi-p { max-width: 56em; margin: 0; font-size: 13.5px; line-height: 1.7; color: var(--ink); text-wrap: pretty; line-break: strict; }
.psi-faint { color: var(--ink-2); font-size: 12.5px; }
.psi-f { display: grid; gap: 6px; }
/* 只有一格：宽的地方占半行，和连接账号页的一格同宽。 */
@container (min-width: 620px) { .psi-f { width: calc(50% - 10px); } }
.psi-l { font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.psi-in { display: block; width: 100%; box-sizing: border-box; padding: 8px 12px; font: inherit; font-size: 13.5px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; }
.psi-in:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.psi-in[aria-invalid='true'] { border-color: var(--vermilion); }
.psi-h { min-height: 1.6em; font-size: 12px; line-height: 1.6; color: var(--ink-faint); }
.psi-h.bad { color: var(--verm-ink); }
</style>
