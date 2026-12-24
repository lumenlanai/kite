<script setup lang="ts">
// 连接账号：安装的一步，也是之后随时能回来的一步（插件详情的提示条、账号卡、列表菜单都到这里）。
// 方式由插件给：授权登录、填密钥，或两种都给让人选。每种都写明能做什么、谁会拿到。
// 密钥的选用与录入整块交给保险箱区块（VaultConnect）；主按钮、教程入口与「谁会拿到」属于连接这件事，留在外面。
// 授权页在新窗口打开；结果只换这里已有的那一行状态文字，不插提示条，前后各块的位置与高度不变。
// 授权地址只交给那个窗口，不进界面状态、本地存储和日志。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { lt } from '../../util/opsFormat'
import { PluginApiError, pluginsApi, type PluginView } from '../../api/plugins'
import type { PluginConnectMethod } from '../../wire/plugins'
import PhraseText from '../PhraseText.vue'
import GuideDialog from '../vault/GuideDialog.vue'
import VaultBlock from '../vault/VaultBlock.vue'
import VaultConnect from '../vault/VaultConnect.vue'
import VaultFields from '../vault/VaultFields.vue'
import { toastError, toastSuccess } from '../../composables/useToast'
import { canAuthorize, dropConnectWindow, firstMethod, openWaiting, takeConnectWindow } from './connectWindow'
import PluginFoot from './PluginFoot.vue'
import PluginPaneHead from './PluginPaneHead.vue'
import { linked, pt, recipientLines, siteText } from './pluginText'

/** auto：刚装好过来的，等待窗口已经开着，直接去授权。 */
const props = defineProps<{ plugin: PluginView; auto?: boolean; /** 换过值、要再允许一次的那一把。 */ again?: string; /** 连接卡点名的方式。 */ method?: string }>()
const emit = defineEmits<{ back: []; done: [plugin: PluginView]; changed: [plugin: PluginView]; updateHost: [] }>()

const methods = computed<PluginConnectMethod[]>(() => props.plugin.permissions.connect ?? [])
const c = computed(() => props.plugin.connection)
/** 先选正连着的那种；还没连着、上一次授权又没成的，接着选授权登录，状态行才说得出原因。 */
const usable = (ok: (x: PluginConnectMethod) => boolean) => methods.value.find((x) => !x.unavailable && ok(x))
const picked = ref((usable((x) => x.id === props.method) ?? usable((x) => x.id === c.value?.methodId) ?? (c.value?.lastOutcome ? usable((x) => x.kind === 'oauth') : undefined) ?? firstMethod(methods.value))?.id ?? '')
const m = computed(() => methods.value.find((x) => x.id === picked.value) ?? firstMethod(methods.value))
const waiting = computed(() => c.value?.status === 'authorizing')
const revoked = computed(() => c.value?.status === 'revoked')

// ── 自己登记的应用（自己部署时，先让对方网站认识这个云鸢）──
const app = computed(() => (m.value?.kind === 'oauth' ? m.value.app : undefined))
const changing = ref(false)
const needApp = computed(() => !!app.value?.canManage && (!app.value.ready || changing.value))
const askAdmin = computed(() => !!app.value && !app.value.ready && !app.value.canManage)
/** 换掉正有人用着的应用：先说影响几个人，再点一次才换。 */
const inUse = ref(0)
const plain = (text: string) => ({ zh: text, en: text })
const appFields = computed(() => [
  { key: 'id', label: plain(pt('plugins.connect.appId')), secret: false },
  { key: 'secret', label: plain(pt('plugins.connect.appSecret')), secret: true },
  ...(app.value?.installPage ? [{ key: 'install', label: plain(pt('plugins.connect.appInstall')), secret: false }] : []),
])
const https = (url?: string) => (url && /^https:\/\//i.test(url) ? url : undefined)

const busy = ref(false)
const err = ref('')
const guiding = ref(false)
const vault = ref<InstanceType<typeof VaultConnect> | null>(null)
const appKeys = ref<InstanceType<typeof VaultFields> | null>(null)
watch([picked, () => props.plugin.installId, changing], () => { err.value = ''; inUse.value = 0 })

// 教程标题里的叫法：只有一格就用那一格的，有几格的统称「密钥」；英文放在句子中间，首字母小写。
const keyWord = computed(() => {
  const f = m.value?.fields ?? []
  return (f.length === 1 ? lt(f[0]!.label) : pt('vault.new.keyWord')).replace(/^[A-Z](?=[a-z]+( |$))/, (x) => x.toLowerCase())
})

/** 状态行：固定占一行的位置，内容随进展更换。 */
const status = computed<{ text: string; tone: '' | 'az' | 'bad' }>(() => {
  const p = props.plugin
  if (revoked.value) return { text: pt('mcp.err.revoked'), tone: 'bad' }
  if (err.value) return { text: err.value, tone: 'bad' }
  if (m.value?.unavailable) return { text: siteText(m.value.unavailable === 'connect_host_update_required' ? 'plugins.need.hostUpdate' : 'plugins.connect.unavailable', p), tone: '' }
  if (askAdmin.value) return { text: siteText('plugins.connect.askAdmin', p), tone: '' }
  if (needApp.value) return { text: siteText('plugins.connect.appLine', p), tone: '' }
  if (m.value?.kind === 'secret') return { text: pt('plugins.connect.secretHint'), tone: '' }
  if (waiting.value) return { text: siteText('plugins.connect.waiting', p), tone: 'az' }
  const o = c.value?.lastOutcome
  if (o) return { text: siteText(`plugins.connect.outcome.${o}`, p), tone: o === 'canceled' ? '' : 'bad' }
  return { text: siteText('plugins.connect.oauthHint', p), tone: '' }
})

/** 服务端说这种方式现在走不通：写在状态行里；认不得的照旧说没办成。 */
function explain(e: unknown) {
  const code = e instanceof PluginApiError ? e.code : ''
  if (code === 'connect_method_unavailable') err.value = pt('plugins.connect.unavailable')
  else if (code === 'connect_host_update_required') err.value = siteText('plugins.need.hostUpdate', props.plugin)
  else if (code === 'connect_app_required' || code === 'connect_app_forbidden') err.value = siteText('plugins.connect.askAdmin', props.plugin)
  else if (code === 'mcp_access_revoked') err.value = pt('mcp.err.revoked')
  else if (code === 'connect_app_in_use' && e instanceof PluginApiError) { inUse.value = e.affected; err.value = pt('plugins.connect.appInUse', { n: e.affected }) }
  else if (!vault.value?.fail(code)) toastError(pt('plugins.toast.failed'))
}
async function run(job: () => Promise<PluginView | void>) {
  if (busy.value) return
  busy.value = true
  err.value = ''
  try { const p = await job(); if (p) emit('changed', p) } catch (e) { explain(e) } finally { busy.value = false }
}
/** w：在点击当下已经打开的窗口；被浏览器拦下时是 null，流程照开，由主按钮再打开一次。 */
function authorize(w: Window | null) {
  if (busy.value) { w?.close(); return }
  void run(async () => {
    try {
      const r = await pluginsApi.connectStart(props.plugin, m.value!.id)
      if (!/^https?:\/\//i.test(r.authorizeUrl)) throw new PluginApiError('')
      if (w) { w.opener = null; w.location.replace(r.authorizeUrl) } else err.value = pt('plugins.connect.blocked')
      return r.plugin
    } catch (e) { w?.close(); throw e }
  })
}
function saveApp() {
  const f = appKeys.value!.value().fields
  const installUrl = f.install?.trim()
  if (installUrl && !https(installUrl)) { err.value = pt('plugins.connect.appInstallBad'); return }
  const confirm = inUse.value > 0
  void run(async () => {
    const p = await pluginsApi.saveConnectApp(props.plugin, { methodId: m.value!.id, clientId: f.id!.trim(), clientSecret: f.secret!, ...(installUrl ? { installUrl } : {}), ...(confirm ? { confirm } : {}) })
    changing.value = false
    inUse.value = 0
    return p
  })
}
const ready = computed(() => {
  if (revoked.value || askAdmin.value || m.value?.unavailable === 'connect_method_unavailable') return false
  if (m.value?.unavailable) return true
  if (needApp.value) return !!appKeys.value?.ready
  return m.value?.kind === 'secret' ? !!vault.value?.ready : true
})
function submit() {
  if (!ready.value || busy.value) return
  if (m.value?.unavailable) emit('updateHost')
  else if (needApp.value) saveApp()
  else if (m.value?.kind === 'secret') void run(async () => { emit('done', await pluginsApi.connectSecret(props.plugin, m.value!.id, vault.value!.value())) })
  else authorize(openWaiting())
}
const primary = computed(() => {
  if (m.value?.unavailable === 'connect_host_update_required') return pt('plugins.act.updateHost')
  if (needApp.value) return pt(inUse.value ? 'plugins.connect.appReplace' : 'plugins.connect.appSave')
  if (m.value?.kind === 'secret') return pt(vault.value?.saving ? 'vault.pick.save' : 'vault.pick.go')
  return pt(waiting.value ? 'plugins.connect.reopen' : 'plugins.connect.go')
})
const cancel = () => void run(() => pluginsApi.connectCancel(props.plugin))
async function copy(text: string) {
  try { await navigator.clipboard.writeText(text); toastSuccess(pt('plugins.connect.copied')) } catch { toastError(pt('plugins.toast.failed')) }
}

// ── 等授权：人回到这一页时立刻看一次，开着时每隔几秒看一次；结果只认正在等的这一次 ──
const POLL_MS = 3000
let looking = false
let gone = false
async function look() {
  if (!waiting.value || looking || busy.value || document.visibilityState === 'hidden') return
  looking = true
  const flow = c.value?.flowId
  try {
    const p = await pluginsApi.get(props.plugin.installId)
    if (gone || busy.value || !waiting.value || c.value?.flowId !== flow || p.connection?.status === 'authorizing') return
    err.value = ''
    if (linked(p) && !p.connection?.lastOutcome) emit('done', p)
    else emit('changed', p)
  } catch { /* 这次没读到，下次再看 */ } finally { looking = false }
}
let timer: ReturnType<typeof setInterval> | undefined
onMounted(() => {
  timer = setInterval(look, POLL_MS)
  window.addEventListener('focus', look)
  document.addEventListener('visibilitychange', look)
  if (props.auto && canAuthorize(m.value)) authorize(takeConnectWindow())
  else dropConnectWindow()
})
onBeforeUnmount(() => {
  gone = true
  clearInterval(timer)
  window.removeEventListener('focus', look)
  document.removeEventListener('visibilitychange', look)
})
</script>

<template>
  <PluginPaneHead :title="siteText('plugins.connect.title', plugin)" back @back="changing ? (changing = false) : emit('back')" />
  <div v-if="m" class="pcn" data-testid="plugin-connect" :data-method="m.kind" :data-status="c?.status">
    <p class="pcn-for" data-testid="plugin-connect-for"><PhraseText :text="siteText('plugins.connect.for', plugin)" /></p>
    <p class="pcn-status" :data-tone="status.tone" role="status" data-testid="plugin-connect-status">{{ status.text }}</p>
    <div v-if="methods.length > 1" class="pcn-opts" role="radiogroup" :aria-label="pt('plugins.connect.how')">
      <label v-for="(x, i) in methods" :key="x.id" class="pcn-opt" :class="{ on: x.id === m.id, off: x.unavailable === 'connect_method_unavailable' }">
        <input v-model="picked" type="radio" name="connect-method" :value="x.id" :disabled="waiting || busy || x.unavailable === 'connect_method_unavailable'" :data-testid="`connect-method-${x.id}`" />
        <span><b>{{ lt(x.label) }}</b><small v-if="x.unavailable === 'connect_method_unavailable'">{{ pt('plugins.connect.unavailable') }}</small><small v-else-if="i === 0">{{ pt('plugins.connect.recommended') }}</small></span>
      </label>
    </div>

    <!-- 自己部署时：先在对方网站登记一次自己的应用 -->
    <section v-if="needApp && app" class="pcn-sec" data-testid="plugin-connect-app">
      <p class="wb-sec">{{ pt('plugins.connect.appTitle') }}</p>
      <ol class="pcn-steps">
        <li><span>{{ siteText('plugins.connect.appStep1', plugin) }}</span><a v-if="https(app.consoleUrl)" class="pcn-link" :href="https(app.consoleUrl)" target="_blank" rel="noopener noreferrer">{{ pt('plugins.connect.appOpen') }}</a></li>
        <li v-if="app.redirectUri"><span>{{ pt('plugins.connect.appStep2') }}</span><span class="pcn-copy"><code data-testid="connect-redirect">{{ app.redirectUri }}</code><button type="button" class="wb-btn" @click="copy(app.redirectUri)">{{ pt('plugins.connect.copy') }}</button></span></li>
        <li v-for="(s, i) in app.steps ?? []" :key="i"><span>{{ lt(s) }}</span></li>
        <!-- 永远是最后一步：下面紧接着就是要填的几格（有的应用还要填安装页地址，格数不固定） -->
        <li><span>{{ pt('plugins.connect.appStep3') }}</span></li>
      </ol>
      <!-- 应用密钥也由云鸢加密保管，但大家共用，不属于某一个人，所以没有「选已存的」 -->
      <VaultBlock :title="pt('vault.nav')" :sub="pt('vault.block.appSub')" :note="pt('vault.block.appWhen')">
        <VaultFields ref="appKeys" :fields="appFields" :dated="false" :disabled="busy" @submit="submit" />
      </VaultBlock>
    </section>

    <template v-else>
      <p v-if="m.help || m.guide" class="pcn-help" data-testid="connect-help"><PhraseText v-if="m.help" :text="lt(m.help)" /><button v-if="m.guide" type="button" data-testid="connect-guide-open" @click="guiding = true">{{ pt('vault.guide.open') }}</button></p>
      <VaultConnect v-if="m.kind === 'secret'" ref="vault" class="pcn-vault" :plugin="plugin" :method="m" :busy="busy" :preselect="again" @submit="submit" />
      <section v-else-if="m.scopes?.length" class="pcn-sec">
        <p class="wb-sec">{{ siteText('plugins.connect.scopes', plugin) }}</p>
        <ul class="wb-card pcn-list"><li v-for="(s, i) in m.scopes" :key="i"><span class="wb-ico" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></span><span>{{ lt(s.label) }}</span></li></ul>
      </section>
      <section class="pcn-sec">
        <p class="wb-sec">{{ pt('plugins.connect.who') }}</p>
        <div v-for="(r, i) in recipientLines(plugin, m)" :key="i" class="pcn-who" :data-kind="r.kind" data-testid="plugin-connect-who"><span class="wb-ico" style="--src: url(/icons/wb/shield.svg)" aria-hidden="true"></span><span><PhraseText :text="r.text" /></span></div>
        <button v-if="app?.ready && app.canManage && !waiting" type="button" class="pcn-change" data-testid="connect-app-change" @click="changing = true">{{ pt('plugins.connect.appChange') }}</button>
      </section>
      <GuideDialog v-if="guiding && m.guide" :title="siteText('vault.guide.title', plugin, { type: keyWord })" :guide="m.guide" :third-party="plugin.source === 'third_party'" @close="guiding = false" />
    </template>
  </div>
  <PluginFoot>
    <!-- 离开用标题行的返回或底栏固定的「关闭」；这里只在等授权时给一个「先不授权」 -->
    <button v-if="waiting" type="button" :disabled="busy" data-testid="plugin-connect-cancel" @click="cancel">{{ pt('plugins.connect.cancel') }}</button>
    <button type="button" class="primary" :disabled="busy || !ready" data-testid="plugin-connect-go" @click="submit">{{ primary }}</button>
  </PluginFoot>
</template>

<style scoped>
.pcn { padding: 16px 18px 20px; }
.pcn-for { max-width: 56em; margin: 0 0 6px; font-size: 13px; line-height: 1.7; color: var(--ink); }
.pcn-sec { margin-top: 18px; }
.pcn-status + .pcn-sec { margin-top: 0; }
.pcn-copy .wb-btn { flex: none; white-space: nowrap; }
.pcn-opts { display: grid; grid-template-columns: repeat(auto-fit, minmax(210px, 1fr)); gap: 10px; }
.pcn-opt { display: flex; align-items: flex-start; gap: 10px; padding: 11px 14px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); cursor: pointer; }
.pcn-opt.on { border-color: var(--azure); background: var(--azure-wash); }
.pcn-opt input { margin: 3px 0 0; accent-color: var(--azure); }
/* 单选圆点由浏览器画：深色主题下跟着变暗，否则没选中的也是一块白。 */
:root[data-theme='dark'] .pcn-opt input { color-scheme: dark; }
.pcn-opt b { display: block; font-size: 13px; font-weight: 600; color: var(--ink); }
.pcn-opt small { font-size: 12px; color: var(--ink-2); }
.pcn-list { margin: 0; padding: 4px 14px; list-style: none; background: var(--paper); }
.pcn-list li { display: flex; align-items: center; gap: 8px; min-height: 34px; font-size: 13px; color: var(--ink); }
.pcn-list .wb-ico { flex: none; width: 13px; height: 13px; color: var(--teal-ink); }
.pcn-who + .pcn-who { margin-top: 8px; }
.pcn-who { display: flex; align-items: flex-start; gap: 10px; padding: 10px 14px; border: 1px solid var(--line); border-radius: 10px; background: var(--teal-wash); color: var(--ink); font-size: 13px; line-height: 1.65; }
.pcn-who .wb-ico { flex: none; margin-top: 4px; width: 14px; height: 14px; color: var(--teal-ink); }
.pcn-who[data-kind='service'], .pcn-who[data-kind='plugin_per_call'] { border-color: var(--gold-line); background: var(--gold-wash); }
.pcn-who[data-kind='service'] .wb-ico, .pcn-who[data-kind='plugin_per_call'] .wb-ico { color: var(--gold-ink); }
.pcn-opt.off { cursor: default; }
.pcn-opts + .pcn-help { margin-top: 14px; }
.pcn-opts + .pcn-vault { margin-top: 14px; }
/* 说明与教程在保险箱区块外面：谁来保管密钥，都在同一个位置。 */
.pcn-help { max-width: 60em; margin: 0 0 10px; font-size: 13px; line-height: 1.7; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.pcn-help button { margin-left: 8px; padding: 2px 10px; border: 1px solid var(--line); border-radius: 7px; background: var(--paper); color: var(--azure-ink); font: inherit; font-size: 12.5px; white-space: nowrap; cursor: pointer; }
.pcn-help button:hover { border-color: var(--azure); }
.pcn-help button:focus-visible, .pcn-change:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; border-radius: 4px; }
.pcn-change { margin-top: 10px; padding: 0; border: 0; background: none; color: var(--azure-ink); font: inherit; font-size: 12.5px; cursor: pointer; }
.pcn-change:hover { text-decoration: underline; }
.pcn-steps { margin: 0 0 14px; padding-left: 20px; font-size: 13px; color: var(--ink); line-height: 1.7; }
.pcn-steps li { margin-top: 12px; }
.pcn-copy { max-width: 640px; display: flex; align-items: center; gap: 8px; margin-top: 6px; }
.pcn-copy code { flex: 1 1 auto; min-width: 0; padding: 6px 10px; border-radius: 8px; background: var(--paper-3); font-size: 12px; overflow-wrap: anywhere; }
.pcn-link { color: var(--azure-ink); font-size: 12.5px; white-space: nowrap; text-decoration: none; }
.pcn-steps .pcn-link { margin-left: 8px; }
.pcn-link:hover { text-decoration: underline; }
/* 状态行在最上面、高度固定（宽屏两行、窄屏三行）：授权中、取消、出错都只换这里的字，下面不动 */
.pcn-status { box-sizing: border-box; max-width: 60em; margin: 0 0 14px; height: 3.4em; overflow: hidden; font-size: 12.5px; line-height: 1.7; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
@media (max-width: 720px) { .pcn-status { height: 5.1em; } }
.pcn-status[data-tone='az'] { color: var(--azure-ink); }
.pcn-status[data-tone='bad'] { color: var(--verm-ink); }
</style>
