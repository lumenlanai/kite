<script setup lang="ts">
// 设置 · 智能体接入：让自己的编程智能体接入云鸢（钥匙、邀请句）与生态入口。
// 智能体能用的能力与说明（原「MCP 服务」「Skills」两个页签）已并进设置 · 插件，这里页首一句话指过去。
import { computed, nextTick, onMounted, onUnmounted, ref } from 'vue'
import { t } from '../i18n'
import { agentText, CONNECT_CLIENTS, buildAgentConnectCommand, maskAgentToken } from '../util/agentAuthText'
import { config } from '../api/config'
import { AgentAuthError, agentAPI, grantableScopes, type AgentCredential } from '../api/agentAuth'
import { releasesHook } from '@lumenlanai/kite-web/hooks'
import { SURFACE, surfaceVisible } from '@lumenlanai/kite-web/surface'
import ReloginButton from '../components/ReloginButton.vue'
import { toastError } from '../composables/useToast'
import { useAuthStore } from '../stores/auth'
import AgentGrantFields from '../components/AgentGrantFields.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import CopyButton from '../components/CopyButton.vue'
import SettingsDialogShell from '../components/settings/SettingsDialogShell.vue'
import { toastError, toastSuccess } from '../composables/useToast'
import { useSettingsUiStore } from '../stores/settingsUi'
import '../components/mcp/mcpSurface.css'
const auth = useAuthStore()
const list = ref<AgentCredential[]>([]), loading = ref(false), error = ref(false), busy = ref(false)
const creating = ref(false), name = ref(''), scopes = ref<string[]>(['machines.read']), machines = ref<string[]>([]), days = ref(90), limited = ref(false)
// 密钥只在内存里：关掉结果弹框或离开页面就清掉。
const token = ref(''), tokenRevealed = ref(false), tokenCopied = ref(false), confirmClose = ref(false)
const client = ref(0) // 第几个客户端页签；最后一个是「其它」
const resultEl = ref<HTMLElement>(), keyEl = ref<HTMLElement>()
const revoking = ref<AgentCredential | null>(null), renaming = ref<AgentCredential | null>(null), newName = ref('')
const sentenceInput = ref<HTMLInputElement>(), copied = ref(false)
// 能力与说明在设置 ·「插件」：直接切过去。
const settingsUi = useSettingsUiStore()
function goPlugins() { settingsUi.openAt('plugins') }
// 生态 MCP 入口：地址与说明页都来自配置层（运行时注入 > 部署参数 > 构建期 env），组件不写域名；这个部署没配地址就整块不渲染。
const ECO_LOCAL_COMMAND = 'lumenlan mcp'
const ecoCopied = ref<'' | 'remote' | 'local'>('')
const ecoSkillUrl = computed(() => `${config.ecosystemMcpGuideUrl}#skill`)
let ecoTimer: ReturnType<typeof setTimeout> | undefined
async function copyEco(kind: 'remote' | 'local') {
 try { await navigator.clipboard.writeText(kind === 'remote' ? config.ecosystemMcpUrl : ECO_LOCAL_COMMAND); ecoCopied.value = kind; clearTimeout(ecoTimer); ecoTimer = setTimeout(() => ecoCopied.value = '', 1600) } catch { /* 复制被拒时地址仍在页面上可选中 */ }
}
const sentence = computed(() => t('agentAuth.sentence', { url: `${config.siteUrl}/skill.md` }))
const endpoint = computed(() => `${new URL(config.apiBase, location.origin).href.replace(/\/$/, '')}/mcp`)
const connectCommands = computed(() => CONNECT_CLIENTS.map((entry) => buildAgentConnectCommand(entry, endpoint.value)))
const clientTabs = computed(() => [...CONNECT_CLIENTS.map((entry) => entry.label), t('agentAuth.otherClient')])
const needsMachines = computed(() => scopes.value.includes('remote.exec') || scopes.value.includes('sessions.write'))
const incomplete = computed(() => !name.value.trim() || !scopes.value.length || (limited.value && needsMachines.value && !machines.value.length))
// 接入发布的产品数由版本给；没有就不能授予发布的权限。
const releases = releasesHook()
const grantable = computed(() => grantableScopes((releases?.available() ?? 0) > 0))
let copyTimer: ReturnType<typeof setTimeout> | undefined
let alive = true
function forgetToken() { token.value = ''; tokenRevealed.value = false; tokenCopied.value = false; confirmClose.value = false; client.value = 0 }
onUnmounted(() => { alive = false; forgetToken(); clearTimeout(copyTimer); clearTimeout(ecoTimer) })
async function copy() { try { await navigator.clipboard.writeText(sentence.value); copied.value = true; clearTimeout(copyTimer); copyTimer = setTimeout(() => copied.value = false, 1600) } catch { sentenceInput.value?.select() } }
async function load() {
 loading.value = !list.value.length; error.value = false // 已有列表时静默刷新，不把整列换成读取中
 try { if (config.mock) { list.value = new URLSearchParams(location.search).get('state') === 'filled' ? [
 { id: 'layout-agent', name: 'Claude Code', source: 'agent_device', scopes: grantableScopes(false), machines: null, createdAt: new Date().toISOString(), expiresAt: new Date(Date.now()+86400000).toISOString(), lastUsedAt: null, revoked: false },
 { id: 'layout-manual', name: 'Codex', source: 'manual', scopes: ['machines.read'], machines: ['PC-B'], createdAt: new Date().toISOString(), expiresAt: new Date(Date.now()+30*86400000).toISOString(), lastUsedAt: new Date().toISOString(), revoked: false },
 ] : []; return }; list.value = (await agentAPI<{ credentials: AgentCredential[] }>('/credentials')).credentials } catch { error.value = true } finally { loading.value = false }
}
function openCreate() { forgetToken(); name.value = ''; scopes.value = ['machines.read']; machines.value = []; days.value = 90; limited.value = false; creating.value = true }
/** 同一个弹框里从表单换成结果：内容滚回顶部。 */
function showToken(value: string) {
 if (!alive) return
 token.value = value; creating.value = false
 void nextTick(() => { const body = resultEl.value?.parentElement; if (body) body.scrollTop = 0 })
}
async function create() {
 if (busy.value || incomplete.value) return
 busy.value = true
 try { if (config.mock) { showToken('example-for-layout-only'); return }; const result = await agentAPI<{access_token: string}>('/credentials', 'POST', { name: name.value, scopes: scopes.value, machines: limited.value && needsMachines.value ? machines.value : [], days: days.value }); showToken(result.access_token); await load() } catch (e) { toastError(t(e instanceof AgentAuthError && e.state === 'restricted' ? 'error.webEntryRestricted' : 'agentAuth.errorBody')) } finally { busy.value = false }
}
// 取消、×、Esc、底部按钮都走这里：密钥还没复制过就先问一句；问的时候再按 Esc 是「返回复制」。
function requestClose() {
 if (!token.value) { if (!busy.value) creating.value = false; return }
 if (confirmClose.value) confirmClose.value = false
 else if (!tokenCopied.value) confirmClose.value = true
 else forgetToken()
}
function onKeyCopied(ok: boolean) {
 if (ok) { tokenCopied.value = true; toastSuccess(t('common.copied')); return }
 // 复制不了：原地展开完整密钥并选中，让人手动复制。
 tokenRevealed.value = true
 void nextTick(() => { if (!keyEl.value) return; const range = document.createRange(); range.selectNodeContents(keyEl.value); const selection = window.getSelection(); selection?.removeAllRanges(); selection?.addRange(range) })
}
function onTextCopied(ok: boolean) { if (ok) toastSuccess(t('common.copied')) }
function stepClient(step: number, event: KeyboardEvent) {
 client.value = (client.value + step + clientTabs.value.length) % clientTabs.value.length
 ;(event.currentTarget as HTMLElement).parentElement?.querySelector<HTMLElement>(`[data-client="${client.value}"]`)?.focus()
}
async function revoke() {
 if (!revoking.value || busy.value) return
 busy.value = true
 try {
  if (config.mock) revoking.value.revoked = true
  else await agentAPI(`/credentials/${encodeURIComponent(revoking.value.id)}`, 'DELETE')
  revoking.value = null; toastSuccess(t('agentAuth.revoked'))
  if (!config.mock) await load()
 } catch { toastError(t('agentAuth.errorBody')) } finally { busy.value = false }
}
function openRename(item: AgentCredential) { renaming.value = item; newName.value = item.name }
async function rename() {
 if (!renaming.value || busy.value || !newName.value.trim()) return
 busy.value = true
 try {
  if (config.mock) renaming.value.name = newName.value
  else await agentAPI(`/credentials/${encodeURIComponent(renaming.value.id)}`, 'PATCH', { name: newName.value })
  renaming.value = null; toastSuccess(t('agentAuth.saved'))
  if (!config.mock) await load()
 } catch { toastError(t('agentAuth.errorBody')) } finally { busy.value = false }
}
function soon(date: string) { return Date.parse(date) - Date.now() < 7 * 86400000 }
onMounted(() => { void load(); void releases?.probe() })
</script>
<template>
 <main class="agent-access">
  <p class="aa-plugins" data-testid="agent-access-plugins">{{ t('agentAccess.pluginsLink') }}<button type="button" class="aa-link" @click="goPlugins">{{ t('agentAccess.pluginsGo') }}</button></p>
  <section class="aa-agent" :aria-label="t('agentAuth.intro')" data-testid="agent-auth">
  <header class="mcs-head"><p class="mcs-desc">{{ t('agentAuth.introBody') }}</p><ReloginButton v-if="auth.webEntry" class="mcs-primary" /><button v-else type="button" class="mcs-primary" data-testid="agent-create" @click="openCreate">{{ t('agentAuth.create') }}</button></header>
  <div class="invite" data-testid="agent-invite"><input ref="sentenceInput" :value="sentence" readonly :aria-label="t('agentAuth.intro')"><button @click="copy">{{ t(copied ? 'common.copied' : 'common.copy') }}</button></div>
  <p v-if="error" role="alert">{{ t('agentAuth.errorBody') }} <button @click="load">{{ t('agentAuth.retry') }}</button></p>
  <p v-if="loading">{{ t('agentAuth.loading') }}</p>
  <template v-else><div v-if="!list.length && !error" class="mcs-card" data-testid="agent-empty"><p class="aa-empty">{{ t('agentAuth.empty') }}</p></div>
   <div v-else-if="list.length" class="mcs-card aa-list" data-testid="agent-list">
   <article v-for="item in list" :key="item.id" class="aa-item">
    <div class="aa-info">
    <strong>{{ item.name }}</strong> <span>{{ t(item.source === 'agent_device' ? 'agentAuth.agent_device' : 'agentAuth.manual') }}</span>
    <p><span v-for="scope in item.scopes.slice(0, 3)" :key="scope" class="chip">{{ agentText(`scope.${scope}`) }}</span><span v-if="item.scopes.length > 3">{{ t('agentAuth.more', { n: item.scopes.length - 3 }) }}</span></p>
    <p>{{ item.machines?.length ? t('agentAuth.range', { n: item.machines.length }) : t('agentAuth.all') }}</p>
    <p>{{ t('agentAuth.used') }}: {{ item.lastUsedAt ? t('agentAuth.ago', { n: Math.max(0, Math.floor((Date.now() - Date.parse(item.lastUsedAt)) / 60000)) }) : t('agentAuth.never') }}</p>
    <p :class="{ urgent: soon(item.expiresAt) }">{{ t('agentAuth.expires') }}: {{ new Date(item.expiresAt).toLocaleDateString() }}</p>
    </div>
    <div class="aa-acts">
    <span v-if="item.revoked">{{ t('agentAuth.revoked') }}</span><template v-else><button @click="openRename(item)">{{ t('agentAuth.rename') }}</button><button @click="revoking = item">{{ t('agentAuth.revoke') }}</button></template>
    </div>
   </article>
   </div>
  </template>
  <SettingsDialogShell v-if="creating || token" :title="t(token ? 'agentAuth.createdTitle' : 'agentAuth.newTitle')" :wide="!!token" :busy="busy && !token" testid="agent-dialog" @close="requestClose">
   <template v-if="!token">
    <label class="rds-f"><span>{{ t('agentAuth.name') }}</span><input v-model="name" class="rds-input" data-testid="agent-name" maxlength="64" @keydown.enter="!$event.isComposing && create()"></label>
    <div><AgentGrantFields v-model:scopes="scopes" v-model:machines="machines" v-model:days="days" v-model:limited="limited" :requested="grantable" /></div>
   </template>
   <div v-else ref="resultEl" class="aa-result">
    <section class="aa-step">
     <h3><i aria-hidden="true">1</i>{{ t('agentAuth.step1') }}</h3>
     <div class="aa-box">
      <code v-if="tokenRevealed" ref="keyEl" class="full" data-testid="agent-key" @copy="tokenCopied = true">{{ token }}</code>
      <code v-else data-testid="agent-key">{{ maskAgentToken(token) }}</code>
      <CopyButton :text="token" :label="t('agentAuth.copyKey')" @copied="onKeyCopied" />
     </div>
     <p class="aa-once" data-testid="agent-once">{{ t('agentAuth.once') }}</p>
    </section>
    <section class="aa-step">
     <h3><i aria-hidden="true">2</i>{{ t('agentAuth.step2') }}</h3>
     <div class="aa-tabs" role="tablist" :aria-label="t('agentAuth.step2')">
      <button v-for="(label, i) in clientTabs" :key="i" type="button" class="aa-tab" role="tab" :data-client="i" :aria-selected="client === i" :tabindex="client === i ? 0 : -1" @click="client = i" @keydown.left.prevent="stepClient(-1, $event)" @keydown.right.prevent="stepClient(1, $event)">{{ label }}</button>
     </div>
     <div class="aa-panels">
      <div v-for="(label, i) in clientTabs" :key="i" class="aa-panel" :class="{ off: client !== i }" role="tabpanel" :aria-label="label" :data-testid="`agent-panel-${i}`">
       <template v-if="i === connectCommands.length">
        <p>{{ t('agentAuth.other') }}</p>
        <div class="aa-box"><code>{{ endpoint }}</code><CopyButton :text="endpoint" :label="t('agentAuth.copyUrl')" @copied="onTextCopied" /></div>
       </template>
       <div v-else class="aa-box cmd"><pre>{{ connectCommands[i] }}</pre><CopyButton :text="connectCommands[i]!" :label="t('agentAuth.copyCmd')" @copied="onTextCopied" /></div>
      </div>
     </div>
    </section>
    <ConfirmDialog :open="confirmClose" in-dialog danger data-testid="agent-lose-key" :title="t('agentAuth.notCopied')" :message="t('agentAuth.lostKey')" :cancel-label="t('agentAuth.backCopy')" :confirm-label="t('agentAuth.closeAnyway')" @cancel="confirmClose = false" @confirm="forgetToken" />
   </div>
   <template #foot>
    <button v-if="token" type="button" class="rds-btn" :class="{ primary: tokenCopied }" data-testid="agent-done" @click="requestClose">{{ t(tokenCopied ? 'agentAuth.done' : 'common.close') }}</button>
    <template v-else>
     <button type="button" class="rds-btn" :disabled="busy" @click="requestClose">{{ t('common.cancel') }}</button>
     <button type="button" class="rds-btn primary" data-testid="agent-generate" :disabled="busy || incomplete" @click="create">{{ t('agentAuth.generate') }}</button>
    </template>
   </template>
  </SettingsDialogShell>
  <SettingsDialogShell v-if="renaming" :title="t('agentAuth.rename')" :busy="busy" testid="agent-rename" @close="busy || (renaming = null)">
   <label class="rds-f"><span>{{ t('agentAuth.name') }}</span><input v-model="newName" class="rds-input" maxlength="64" @keydown.enter="!$event.isComposing && rename()"></label>
   <template #foot>
    <button type="button" class="rds-btn" :disabled="busy" @click="renaming = null">{{ t('common.cancel') }}</button>
    <button type="button" class="rds-btn primary" data-testid="agent-rename-save" :disabled="busy || !newName.trim()" @click="rename">{{ t('common.save') }}</button>
   </template>
  </SettingsDialogShell>
  <ConfirmDialog :open="!!revoking" danger :busy="busy" data-testid="agent-revoke" :title="t('agentAuth.revokeTitle', { name: revoking?.name ?? '' })" :message="t('agentAuth.revokeConfirm')" :confirm-label="t('agentAuth.revoke')" @cancel="revoking = null" @confirm="revoke" />
  </section>
  <section v-if="surfaceVisible(SURFACE.agentAccessEco) && config.ecosystemMcpUrl" class="eco" data-testid="eco-mcp">
   <p class="eco-intro">{{ t('agentAccess.eco.intro') }}</p>
   <dl class="eco-rows">
    <div class="eco-row"><dt>{{ t('agentAccess.eco.remote') }}</dt><dd><code data-testid="eco-remote">{{ config.ecosystemMcpUrl }}</code><button type="button" data-testid="eco-copy-remote" @click="copyEco('remote')">{{ t(ecoCopied === 'remote' ? 'common.copied' : 'common.copy') }}</button></dd></div>
    <div class="eco-row"><dt>{{ t('agentAccess.eco.local') }}</dt><dd><code data-testid="eco-local">{{ ECO_LOCAL_COMMAND }}</code><button type="button" data-testid="eco-copy-local" @click="copyEco('local')">{{ t(ecoCopied === 'local' ? 'common.copied' : 'common.copy') }}</button></dd></div>
    <div class="eco-row"><dt>{{ t('agentAccess.eco.skill') }}</dt><dd><span>{{ t('agentAccess.eco.skillName') }}</span><a class="eco-btn" data-testid="eco-skill" :href="ecoSkillUrl" target="_blank" rel="noopener">{{ t('agentAccess.eco.download') }}</a></dd></div>
    <div class="eco-row"><dt>{{ t('agentAccess.eco.guides') }}</dt><dd><span>{{ t('agentAccess.eco.guideNames') }}</span><a class="eco-btn" data-testid="eco-guides" :href="config.ecosystemMcpGuideUrl" target="_blank" rel="noopener">{{ t('agentAccess.eco.guideLink') }}</a></dd></div>
   </dl>
  </section>
 </main>
</template>
<style scoped>
/* 版面与设置里「守则」页同款：没有单独的页标题，页签条就是最上面一行；内容铺满右侧面板，左右内边距由设置弹框的内容区给（整页形态自带同样的 16px）。 */
.agent-access{padding:14px 16px 24px;box-sizing:border-box;width:100%;overflow:auto}
.aa-plugins{display:flex;flex-wrap:wrap;align-items:center;gap:4px 8px;margin:0 0 14px;color:var(--ink-2);font-size:13px;line-height:1.6}
.agent-access .aa-link{height:auto;margin:0;padding:0;border:0;background:none;color:var(--azure-ink);font:inherit;font-size:13px;cursor:pointer}
.agent-access .aa-link:hover:not(:disabled){text-decoration:underline;text-underline-offset:3px}
.aa-agent{margin:0 0 24px}
.aa-agent p{margin:0;font-size:13px;line-height:20px}
.invite{display:flex;gap:8px;margin-top:12px}
.invite input{flex:1;min-width:0}
.aa-agent .invite button:not(.mcs-primary){margin:0}
.aa-agent .aa-empty{margin:0;padding:18px 14px;text-align:center;color:var(--ink-2);text-wrap:pretty;line-break:strict}
.aa-item{display:grid;grid-template-columns:minmax(0,1fr) auto;align-items:center;gap:8px 12px;padding:10px 10px 10px 14px}
.aa-info{min-width:0}
.aa-acts{display:flex;align-items:center;gap:6px;min-height:40px}
.aa-acts button{margin:0}
@media(max-width:640px){.aa-item{grid-template-columns:minmax(0,1fr)}}
.aa-item p{color:var(--ink-2)}
.chip{display:inline-block;padding:2px 8px;margin:2px 4px 2px 0;background:var(--paper-2);border-radius:8px}
/* 只管页面里的按钮与输入框；弹框挂在 body 上，用弹框那套样式。 */
:where(.agent-access) button:not(.mcs-primary),:where(.agent-access) input{box-sizing:border-box;height:32px;padding:0 14px;font:inherit;font-size:13px;color:var(--ink);background:var(--paper);border:1px solid var(--line);border-radius:8px;max-width:100%}
:where(.agent-access) input{padding:0 10px}
:where(.agent-access) button:not(.mcs-primary){cursor:pointer;margin:4px 8px 4px 0;white-space:nowrap}
:where(.agent-access) button:not(.mcs-primary):hover:not(:disabled){border-color:var(--ink-faint)}
:where(.agent-access) button:disabled{opacity:.5}
.urgent{color:var(--danger,#b84838)}

.aa-result{display:grid;gap:18px;min-width:0}
.aa-step{display:grid;gap:8px;min-width:0}
.aa-step h3{display:flex;align-items:center;gap:8px;margin:0;font-size:14px;font-weight:600}
.aa-step h3 i{display:grid;place-items:center;width:20px;height:20px;border-radius:50%;background:var(--paper-3);color:var(--ink-2);font-size:12px;font-style:normal}
.aa-box{display:flex;align-items:center;gap:10px;min-width:0;padding:8px 10px 8px 12px;border:1px solid var(--line);border-radius:8px;background:var(--paper-2)}
.aa-box.cmd{align-items:flex-start}
.aa-box code,.aa-box pre{flex:1;min-width:0;margin:0;font-size:12.5px;line-height:1.6;overflow-wrap:anywhere}
.aa-box pre{white-space:pre-wrap}
.aa-box code.full{user-select:all}
.aa-box .copy-btn{flex:none}
.aa-once{margin:0;font-size:12.5px;line-height:1.55;color:var(--gold-ink)}
.aa-tabs{display:flex;gap:4px;padding:3px;border-radius:10px;background:var(--paper-3);justify-self:start;max-width:100%}
.aa-tab{padding:5px 12px;border:0;border-radius:8px;background:none;color:var(--ink-2);font:inherit;font-size:13px;white-space:nowrap;cursor:pointer}
.aa-tab[aria-selected="true"]{background:var(--paper);color:var(--ink);font-weight:600}
.aa-tab:focus-visible{outline:2px solid var(--azure);outline-offset:1px}
.aa-panels{display:grid;grid-template-columns:minmax(0,1fr)}
.aa-panel{grid-area:1/1;display:grid;align-content:start;gap:8px;min-width:0}
.aa-panel.off{visibility:hidden}
.aa-panel p{margin:0;font-size:13px;line-height:20px;color:var(--ink-2)}

.eco{margin:0 0 16px;padding:14px;border:1px solid var(--line);border-radius:10px}
.eco-intro{margin:0 0 12px;font-size:13px;line-height:1.7}
.eco-rows{margin:0;display:grid;gap:10px}
.eco-row{display:grid;grid-template-columns:88px minmax(0,1fr);gap:8px;align-items:center}
.eco-row dt{color:var(--ink-2);font-size:13px}
.eco-row dd{margin:0;display:flex;flex-wrap:wrap;align-items:center;gap:4px 8px;min-width:0}
.eco-row code{min-width:0;overflow-wrap:anywhere;padding:6px 8px;background:var(--paper-2);border-radius:8px}
.eco-btn{display:inline-flex;align-items:center;height:32px;padding:0 14px;font-size:13px;border:1px solid var(--line);border-radius:8px;color:inherit;text-decoration:none;box-sizing:border-box;max-width:100%}
@media(max-width:600px){.eco-row{grid-template-columns:minmax(0,1fr)}}
</style>
<style>
/* 在设置弹框里：左右内边距由弹框内容区给，与其它设置页（如「守则」）一致。 */
.sd-pane .agent-access{padding:0 0 4px}
</style>
