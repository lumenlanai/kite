<script setup lang="ts">
// 设置 · 智能体接入：让自己的编程智能体接入云鸢（钥匙、邀请句）与生态入口。
// 智能体能用的能力与说明（原「MCP 服务」「Skills」两个页签）已并进设置 · 插件，这里页首一句话指过去。
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { t } from '../i18n'
import { agentText } from '../util/agentAuthText'
import { config } from '../api/config'
import { agentAPI, grantableScopes, type AgentCredential } from '../api/agentAuth'
import { releasesHook } from '@lumenlanai/kite-web/hooks'
import { SURFACE, surfaceVisible } from '@lumenlanai/kite-web/surface'
import AgentGrantFields from '../components/AgentGrantFields.vue'
import { useSettingsUiStore } from '../stores/settingsUi'
import { pluginsEntry, pluginsLink } from '../components/plugins/pluginsEntry'
import '../components/mcp/mcpSurface.css'
const list = ref<AgentCredential[]>([]), loading = ref(false), error = ref(false), busy = ref(false)
const creating = ref(false), name = ref(''), scopes = ref<string[]>(['machines.read']), machines = ref<string[]>([]), days = ref(90), limited = ref(false)
const token = ref(''), revoking = ref<AgentCredential | null>(null), renaming = ref<AgentCredential | null>(null), newName = ref('')
const sentenceInput = ref<HTMLInputElement>(), copied = ref(false)
// 能力与说明在「插件」：入口在顶栏时关掉设置弹框去插件页；入口在设置里时直接切页签。
const settingsUi = useSettingsUiStore()
const router = useRouter()
function goPlugins() {
  if (pluginsEntry() === 'settings' && settingsUi.open) { settingsUi.switchTab('plugins'); return }
  settingsUi.close()
  router.push(pluginsLink()).catch(() => {})
}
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
const commands = computed(() => `read -rs KITE_AGENT_TOKEN && export KITE_AGENT_TOKEN && claude mcp add --transport http kite ${endpoint.value} --header "Authorization: Bearer $KITE_AGENT_TOKEN"\nread -rs KITE_AGENT_TOKEN && export KITE_AGENT_TOKEN && codex mcp add kite --url ${endpoint.value} --bearer-token-env-var KITE_AGENT_TOKEN`)
// 接入发布的产品数由版本给；没有就不能授予发布的权限。
const releases = releasesHook()
const grantable = computed(() => grantableScopes((releases?.available() ?? 0) > 0))
let copyTimer: ReturnType<typeof setTimeout> | undefined
onUnmounted(() => { token.value = ''; clearTimeout(copyTimer); clearTimeout(ecoTimer) })
async function copy() { try { await navigator.clipboard.writeText(sentence.value); copied.value = true; clearTimeout(copyTimer); copyTimer = setTimeout(() => copied.value = false, 1600) } catch { sentenceInput.value?.select() } }
async function load() {
 loading.value = true; error.value = false
 try { if (config.mock) { list.value = new URLSearchParams(location.search).get('state') === 'filled' ? [
 { id: 'layout-agent', name: 'Claude Code', source: 'agent_device', scopes: grantableScopes(false), machines: null, createdAt: new Date().toISOString(), expiresAt: new Date(Date.now()+86400000).toISOString(), lastUsedAt: null, revoked: false },
 { id: 'layout-manual', name: 'Codex', source: 'manual', scopes: ['machines.read'], machines: ['PC-B'], createdAt: new Date().toISOString(), expiresAt: new Date(Date.now()+30*86400000).toISOString(), lastUsedAt: new Date().toISOString(), revoked: false },
 ] : []; return }; list.value = (await agentAPI<{ credentials: AgentCredential[] }>('/credentials')).credentials } catch { error.value = true } finally { loading.value = false }
}
async function create() {
 if (busy.value) return
 busy.value = true; error.value = false
 try { if (config.mock) { token.value = 'example-for-layout-only'; creating.value = false; return }; const result = await agentAPI<{access_token: string}>('/credentials', 'POST', { name: name.value, scopes: scopes.value, machines: limited.value ? machines.value : [], days: days.value }); token.value = result.access_token; creating.value = false; await load() } catch { error.value = true } finally { busy.value = false }
}
async function revoke() {
 if (!revoking.value || busy.value) return
 busy.value = true
 try { if (config.mock) { revoking.value.revoked = true; revoking.value = null; return }; await agentAPI(`/credentials/${encodeURIComponent(revoking.value.id)}`, 'DELETE'); revoking.value = null; await load() } catch { error.value = true } finally { busy.value = false }
}
async function rename() {
 if (!renaming.value || busy.value) return
 busy.value = true
 try { await agentAPI(`/credentials/${encodeURIComponent(renaming.value.id)}`, 'PATCH', { name: newName.value }); renaming.value = null; await load() } catch { error.value = true } finally { busy.value = false }
}
function soon(date: string) { return Date.parse(date) - Date.now() < 7 * 86400000 }
onMounted(() => { void load(); void releases?.probe() })
</script>
<template>
 <main class="agent-access">
  <p class="aa-plugins" data-testid="agent-access-plugins">{{ t('agentAccess.pluginsLink') }}<button type="button" class="aa-link" @click="goPlugins">{{ t('agentAccess.pluginsGo') }}</button></p>
  <section class="aa-agent" :aria-label="t('agentAuth.intro')" data-testid="agent-auth">
  <header class="mcs-head"><p class="mcs-desc">{{ t('agentAuth.introBody') }}</p><button type="button" class="mcs-primary" data-testid="agent-create" @click="creating = true; token = ''">{{ t('agentAuth.create') }}</button></header>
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
    <span v-if="item.revoked">{{ t('agentAuth.revoked') }}</span><template v-else><button @click="renaming = item; newName = item.name">{{ t('agentAuth.rename') }}</button><button @click="revoking = item">{{ t('agentAuth.revoke') }}</button></template>
    </div>
   </article>
   </div>
  </template>
  <section v-if="creating" class="credential"><h2>{{ t('agentAuth.create') }}</h2><label>{{ t('agentAuth.name') }} <input v-model="name" maxlength="64"></label>
   <AgentGrantFields v-model:scopes="scopes" v-model:machines="machines" v-model:days="days" v-model:limited="limited" :requested="grantable" />
   <button :disabled="busy" @click="creating = false">{{ t('common.cancel') }}</button><button :disabled="busy || !name.trim() || !scopes.length || (limited && !machines.length)" @click="create">{{ t('agentAuth.create') }}</button>
  </section>
  <section v-if="token" class="credential"><p>{{ t('agentAuth.once') }}</p><input :value="token" readonly autocomplete="off" :aria-label="t('agentAuth.once')"><pre>{{ commands }}</pre><p>{{ t('agentAuth.other') }}</p><code>{{ endpoint }}</code><button @click="token = ''">{{ t('common.close') }}</button></section>
  <section v-if="revoking" role="alertdialog" :aria-label="t('agentAuth.revoke')" class="credential"><p>{{ t('agentAuth.revokeConfirm') }}</p><button :disabled="busy" @click="revoking = null">{{ t('common.cancel') }}</button><button class="danger" :disabled="busy" @click="revoke">{{ t('agentAuth.revoke') }}</button></section>
  <section v-if="renaming" class="credential"><label>{{ t('agentAuth.name') }}<input v-model="newName" maxlength="64"></label><button :disabled="busy" @click="renaming = null">{{ t('common.cancel') }}</button><button :disabled="busy || !newName.trim()" @click="rename">{{ t('common.save') }}</button></section>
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
h2{margin:0 0 8px;font-size:15px;font-weight:600}
.aa-agent{margin:0 0 24px}
.aa-agent p{margin:0;font-size:13px;line-height:20px}
.invite{display:flex;gap:8px;margin-top:12px}
.invite input{flex:1;min-width:0}
.aa-agent .invite button:not(.mcs-primary){margin:0}
.aa-agent .aa-empty{margin:0;padding:18px 14px;text-align:center;color:var(--ink-2);text-wrap:pretty;line-break:strict}
.aa-item{display:grid;grid-template-columns:minmax(0,1fr) auto;align-items:center;gap:8px 12px;padding:10px 10px 10px 14px}
.aa-info{min-width:0}
.aa-acts{display:flex;align-items:center;gap:6px}
.aa-acts button{margin:0}
@media(max-width:640px){.aa-item{grid-template-columns:minmax(0,1fr)}}
.aa-item p{color:var(--ink-2)}
.credential{margin:12px 0 0;padding:14px;border:1px solid var(--line);border-radius:10px;overflow-wrap:anywhere}
.chip{display:inline-block;padding:2px 8px;margin:2px 4px 2px 0;background:var(--paper-2);border-radius:8px}
button:not(.mcs-primary),input{box-sizing:border-box;height:32px;padding:0 14px;font:inherit;font-size:13px;color:var(--ink);background:var(--paper);border:1px solid var(--line);border-radius:8px;max-width:100%}
input{padding:0 10px}
button:not(.mcs-primary){cursor:pointer;margin:4px 8px 4px 0;white-space:nowrap}
button:not(.mcs-primary):hover:not(:disabled){border-color:var(--ink-faint)}
button:disabled{opacity:.5}
.urgent,.danger{color:var(--danger,#b84838)}
pre{white-space:pre-wrap;overflow-wrap:anywhere;font-size:12px}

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
