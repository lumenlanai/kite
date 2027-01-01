<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { useRoute } from 'vue-router'
import { t } from '../i18n'
import { agentText } from '../util/agentAuthText'
import { config } from '../api/config'
import { AgentAuthError, agentAPI, grantableScopes, normalizePairingCode, type AgentRequest } from '../api/agentAuth'
import ReloginButton from '../components/ReloginButton.vue'
import { toastError } from '../composables/useToast'
import { useAuthStore } from '../stores/auth'
import AgentGrantFields from '../components/AgentGrantFields.vue'
const route = useRoute()
const auth = useAuthStore()
const code = ref(normalizePairingCode(String(route.query.code || '')))
const state = ref('input'), busy = ref(false), framed = ref(false)
const request = ref<AgentRequest | null>(null)
const scopes = ref<string[]>([]), machines = ref<string[]>([]), days = ref(90), limited = ref(false)
const needsMachines = computed(() => scopes.value.includes('remote.exec') || scopes.value.includes('sessions.write'))
const now = ref(Date.now())
const remaining = computed(() => Math.max(0, Math.ceil((Date.parse(request.value?.expiresAt || '') - now.value) / 1000)))
const time = computed(() => `${Math.floor(remaining.value / 60)}:${String(remaining.value % 60).padStart(2, '0')}`)
const minutes = computed(() => Math.max(0, Math.floor((now.value - Date.parse(request.value?.createdAt || '')) / 60000)))
const timer = setInterval(() => { now.value = Date.now(); if (state.value === 'pending' && remaining.value === 0) state.value = 'expired' }, 1000)
onUnmounted(() => clearInterval(timer))
function fail(e: unknown) { if (e instanceof AgentAuthError && e.state === 'restricted') { toastError(t('error.webEntryRestricted')); return }; state.value = e instanceof AgentAuthError ? e.state : 'error' }
async function lookup() {
  if (busy.value || framed.value) return
  if (!/^[A-Z2-9]{4}-[A-Z2-9]{4}$/.test(code.value)) { state.value = 'input'; return }
  busy.value = true; state.value = 'loading'
  try { request.value = await agentAPI<AgentRequest>('/lookup', 'POST', { code: code.value }); scopes.value = [...request.value.scopes]; state.value = 'pending' } catch (e) { fail(e) } finally { busy.value = false }
}
async function decide(decision: string) {
  if (busy.value || framed.value || state.value !== 'pending') return
  busy.value = true
  try { await agentAPI('/decision', 'POST', { code: code.value, decision, scopes: scopes.value, machines: limited.value && needsMachines.value ? machines.value : [], days: days.value }); state.value = decision === 'allow' ? 'allowed' : 'denied' } catch (e) { fail(e) } finally { busy.value = false }
}
onMounted(() => {
  try { framed.value = window.top !== window.self } catch { framed.value = true }
  if (framed.value) { state.value = 'error'; return }
  if (config.mock) {
    state.value = String(route.query.state || 'pending')
    request.value = { name: 'Claude Code', scopes: grantableScopes(false), createdAt: new Date(Date.now() - 120000).toISOString(), expiresAt: new Date(Date.now() + 480000).toISOString() }
    code.value ||= 'K7QM-4TXR'; scopes.value = grantableScopes(false); return
  }
  if (code.value) void lookup()
})
</script>
<template>
  <main class="agent-auth"><article class="agent-card" aria-live="polite">
    <template v-if="state === 'pending' && request && !framed">
      <h1><img class="product-mark" src="/favicon.svg" alt="">{{ t('agentAuth.title') }}</h1>
      <div class="pairing" tabindex="0">{{ code }}</div><p>{{ t('agentAuth.verify') }}</p>
      <p>{{ t('agentAuth.applicant') }}　<strong>{{ request.name }}</strong> <span :title="t('agentAuth.claimHint')">{{ t('agentAuth.claim') }}</span></p>
      <p :class="{ urgent: remaining < 60 }">{{ t('agentAuth.time') }}　{{ t('agentAuth.remaining', { minutes, time }) }}</p>
      <AgentGrantFields v-model:scopes="scopes" v-model:machines="machines" v-model:days="days" v-model:limited="limited" :requested="request.scopes" />
      <p class="warning">{{ t('agentAuth.warning') }}</p>
      <p v-if="!scopes.length">{{ t('agentAuth.minimum') }}</p><p v-if="limited && needsMachines && !machines.length">{{ t('agentAuth.selectMachine') }}</p>
      <div class="decisions"><button :disabled="busy" @click="decide('deny')">{{ t('agentAuth.deny') }}</button><ReloginButton v-if="auth.webEntry" class="primary" /><button v-else class="primary" :disabled="busy || !scopes.length || (limited && needsMachines && !machines.length)" @click="decide('allow')">{{ busy ? t('agentAuth.loading') : t('agentAuth.allow') }}</button></div>
      <p>{{ t('agentAuth.delivery') }}</p><RouterLink to="/settings/agents">{{ t('agentAuth.revokeHint') }}</RouterLink>
    </template>
    <template v-else-if="state === 'input' && !framed"><h1>{{ t('agentAuth.input') }}</h1><p>{{ t('agentAuth.inputBody') }}</p><form @submit.prevent="lookup"><input :value="code" :aria-label="t('agentAuth.input')" autocomplete="off" @input="code = normalizePairingCode(($event.target as HTMLInputElement).value)"><button>{{ t('agentAuth.continue') }}</button></form></template>
    <template v-else-if="state === 'loading'"><p>{{ t('agentAuth.loading') }}</p></template>
    <template v-else><h1>{{ agentText(state) }}</h1><p>{{ agentText(`${state}Body`) }}</p>
      <RouterLink v-if="state === 'allowed'" to="/settings/agents">{{ t('agentAuth.view') }}</RouterLink>
      <RouterLink v-if="state === 'denied'" to="/">{{ t('agentAuth.back') }}</RouterLink>
      <button v-if="state === 'missing'" @click="state = 'input'">{{ t('agentAuth.reset') }}</button>
      <button v-if="state === 'error' && !framed" @click="lookup">{{ t('agentAuth.retry') }}</button>
    </template>
  </article></main>
</template>
<style scoped>
.agent-auth{padding:32px 16px;overflow:auto;height:100dvh;box-sizing:border-box}.agent-card{max-width:520px;margin:auto;padding:28px;box-sizing:border-box;border:1px solid var(--line);border-radius:16px;background:var(--paper)}.product-mark{width:28px;height:28px;margin-right:10px;vertical-align:middle}h1{font-size:24px;margin:0 0 24px}.pairing{font:700 32px monospace;letter-spacing:.15em;text-align:center;padding:20px;background:var(--paper-2);border-radius:12px}p{line-height:1.65;overflow-wrap:anywhere}.warning,.urgent{color:var(--warning,#a46b18)}.decisions{display:flex;justify-content:space-between;gap:12px}button,input{padding:10px 16px;border:1px solid var(--line);border-radius:8px;max-width:100%;box-sizing:border-box}button{cursor:pointer;color:inherit;background:var(--paper-2)}button:disabled{opacity:.5;cursor:default}.primary{background:var(--accent,#167e91);color:white}form{display:flex;gap:8px;flex-wrap:wrap}@media(max-width:600px){.agent-auth{padding:16px 12px}.agent-card{padding:20px}.decisions{position:sticky;bottom:-16px;background:var(--paper);padding:8px 0 max(16px,env(safe-area-inset-bottom));flex-direction:column-reverse}.decisions button{width:100%}}
</style>
