<script setup lang="ts">
// 插件详情（插件包与自建 · 服务），按参考图的节奏从上到下：
// 头部（图标、名称、已下载标记、「更多」）→ 一句描述 → 提示条（有事要你做才有）→ 账号卡（插件包的凭据 / 自建服务的地址与登录）
// →「概览 | 能做什么」两个页签 → 版本与运行信息。
// 概览：插件自带的卡片、能做几件事、最近使用；能做什么：插件包按风险档位设定（与运维连接同一套），自建服务逐项列出。
// 那件要你做的事只在提示条上有按钮，「更多」里不重复；提示一律浮层，提示前后任何一节的位置与高度不变。
import { computed, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PhraseText from '../PhraseText.vue'
import { formatDate } from '../../util/datetime'
import { lt, RISK_KEY } from '../../util/opsFormat'
import type { OpsPolicy } from '../../wire/events'
import type { PluginView } from '../../api/plugins'
import type { PluginAffectedApp, PluginDependency } from '../../wire/plugins'
import OpsTierPicker from '../ops/OpsTierPicker.vue'
import WbTabs from '../WbTabs.vue'
import AppPermissionsLive from './AppPermissionsLive.vue'
import { withInstalledState, type DepAct } from './dependency'
import PluginCards from './PluginCards.vue'
import PluginDependencyRows from './PluginDependencyRows.vue'
import PluginDetailHead from './PluginDetailHead.vue'
import { audienceText, authText, awayFromFolder, canMoveRun, connectMethodOf, countText, holderLines, linked, pt, runOnText, siteText, sourceText, targetText, unreadable, usesKey } from './pluginText'
import { t, type MessageKey } from '../../i18n'
import { useAppsStore } from '../../stores/apps'
import { useSettingsUiStore } from '../../stores/settingsUi'
import { keeperName } from '../settings/vaultText'
import AppNavDialog from '../AppNavDialog.vue'
import { appsLink } from './pluginsLink'

const props = defineProps<{ plugin: PluginView; /** 已下载的插件列表，用来认出安装失败的依赖。 */ installed?: Pick<PluginView, 'installId' | 'state'>[]; /** 由保管应用保管时，那一把的名称（后台取到才有）。 */ keyName?: string; /** 正在找它用的那一把，「更换密钥」先转圈。 */ keyBusy?: boolean }>()
export type PluginAct = 'upgrade' | 'enable' | 'disable' | 'uninstall' | 'signin' | 'refresh' | 'edit' | 'checkUpdate' | 'records' | 'changeRunOn' | 'ops' | 'retry' | 'moveRun' | 'updateHost' | 'disconnect' | 'replaceKey'
const emit = defineEmits<{ act: [act: PluginAct]; policy: [policy: OpsPolicy]; peekKey: [plugin: PluginView]; dep: [dep: PluginDependency, act: DepAct]; changed: [plugin: PluginView] }>()

const p = computed(() => props.plugin)
const deps = computed(() => withInstalledState(p.value.dependencies ?? [], props.installed))
const tools = computed(() => p.value.permissions.tools)
const custom = computed(() => p.value.kind === 'custom_tools')
// 连着哪个账号。对方没给账号名时写网站名；已失效的也留着，好断开或重新连接。
const method = computed(() => connectMethodOf(p.value))
const live = computed(() => linked(p.value))
const account = computed(() => p.value.connection?.account || (live.value || p.value.connection?.status === 'expired' ? siteText('plugins.connect.newName', p.value, { type: '' }).trim() : ''))
const keyed = computed(() => usesKey(p.value))
/** 用的是哪一把：名称没取到时先写保管处，行高固定，取到后只换字。 */
const keyLine = computed(() => { const name = p.value.connection?.vaultItem?.name || props.keyName; return pt(name ? 'plugins.conn.key' : 'plugins.conn.keyWait', { name: name ?? '', keeper: keeperName() }) })
onMounted(() => emit('peekKey', p.value))
const installPage = computed(() => { const x = p.value.connection?.installPage; return live.value && x && /^https:\/\//i.test(x.url) ? x : undefined })
const tab = ref<'overview' | 'abilities'>('overview')
const tabs = computed(() => [
  { key: 'overview', label: pt('plugins.detail.overview') },
  { key: 'abilities', label: pt('plugins.detail.abilities'), count: tools.value.length || undefined },
])

const riskText = (r: string) => t((RISK_KEY as Record<string, MessageKey>)[r] ?? RISK_KEY.unrated)
const policy = computed({ get: () => p.value.policy!, set: (v: OpsPolicy) => emit('policy', v) })
const desc = computed(() => lt(p.value.description) || (custom.value ? sourceText(p.value) : ''))
const info = computed(() => (p.value.kind === 'package' && p.value.source === 'third_party' ? pt(`plugins.note.thirdParty.${p.value.runOn.kind === 'machine' ? 'machine' : 'cloud'}`) : ''))
/** 概览里「能做什么」的一行：按风险档位数一数。 */
const abilityLine = computed(() => {
  const n: Record<string, number> = {}
  for (const x of tools.value) n[x.risk] = (n[x.risk] ?? 0) + 1
  return ['read', 'write', 'cost', 'delete', 'unrated'].filter((r) => n[r]).map((r) => `${riskText(r)} ${n[r]}`).join(' · ')
})
const signedIn = computed(() => p.value.credentialState === 'ready')
// 应用：概览里多一块「在顶栏」——显示与否、是否首页、调整顺序（弹框）；状态变化只改这一行自己的字，不挤动别的行。
const apps = useAppsStore()
const settingsUi = useSettingsUiStore()
const router = useRouter()
const route = useRoute()
const app = computed(() => apps.byInstall(p.value.installId))
function openUsedBy(a: PluginAffectedApp) {
  // 在 /apps 上盖着设置弹框点「用到它的应用」：先关弹框，让全页应用视图直接接住 item。
  const query = { ...route.query }
  if (route.path === '/apps') {
    delete query.settings
    if (settingsUi.open) settingsUi.close()
  }
  void router.push(appsLink({ item: a.installId }, { path: route.path, query }))
}
const shown = computed(() => !!app.value && apps.isShown(app.value))
const isHome = computed(() => !!app.value && apps.prefs.home === app.value.name)
const adjustOpen = ref(false)
function setShown(v: boolean) { if (app.value) void apps.saveNav(apps.navWithShown(app.value.name, v)) }
function setHome() { if (app.value) void apps.saveNav(apps.navWithHome(app.value.name)) }
/** 最近使用一行：哪个能力、什么时候；没有就是「还没用过」。 */
const recent = computed(() => { const u = p.value.lastUse; return u ? `${lt(u.tool)} · ${formatDate(u.at)}` : '' })
</script>

<template>
  <div class="pd" data-testid="plugin-detail" :data-kind="p.kind">
    <PluginDetailHead :plugin="p" :key-busy="keyBusy" :desc="desc" :info="info" @act="(a) => emit('act', a)" />

    <!-- 账号卡：插件包的凭据；自建服务的地址与登录。插件包不需要凭据时没有这张卡 -->
    <section v-if="custom || p.connection" class="pd-card wb-card" data-testid="plugin-account">
      <p class="pd-card-t">{{ pt(custom ? 'plugins.sec.connection' : 'plugins.sec.account') }}</p>
      <template v-if="custom">
        <div class="pd-acc"><span class="k">{{ pt('plugins.row.endpoint') }}</span><code class="pd-host">{{ p.custom?.endpointHost }}</code><span></span></div>
        <div class="pd-acc">
          <span class="k">{{ pt('plugins.row.auth') }}</span>
          <span class="v">
            <span v-if="p.custom?.authKind !== 'none'" class="wb-ico pd-ok" :class="{ no: !signedIn }" :style="{ '--src': `url(/icons/wb/${signedIn ? 'check' : 'waiting'}.svg)` }" aria-hidden="true"></span>
            {{ authText(p.custom?.authKind) }}<small v-if="p.credentialState === 'needs_binding'">{{ pt('plugins.row.authNotYet') }}</small><small v-else-if="signedIn && p.custom?.authKind !== 'none'">{{ pt('plugins.row.authDone') }}</small>
          </span>
          <button v-if="p.custom?.authKind === 'token' && p.credentialState !== 'needs_binding' && p.editable" type="button" class="wb-btn" @click="emit('act', 'edit')">{{ pt('plugins.row.replace') }}</button><span v-else></span>
        </div>
      </template>
      <!-- 连接了哪个账号、谁会拿到；换账号与断开也在这里。没连接时只写「还没连接」，那件事的按钮在上面的提示条 -->
      <div v-else-if="p.connection" class="pd-acc pd-conn" data-testid="plugin-connection" :data-status="p.connection.status">
        <span class="wb-ico pd-ok" :class="{ no: p.connection.status !== 'connected' }" :style="{ '--src': `url(/icons/wb/${live ? 'check' : 'waiting'}.svg)` }" aria-hidden="true"></span>
        <span class="v">
          <b>{{ account || siteText('plugins.conn.none', p) }}</b>
          <!-- 只写你同意过的去处：更新后还没重新连接时，新版本要交给谁不算数 -->
          <template v-if="method && account && linked(p)"><small v-for="(x, i) in holderLines(p, method)" :key="i">{{ x }}</small></template>
          <small v-if="keyed" class="pd-key" :title="keyLine" data-testid="plugin-conn-key">{{ keyLine }}</small>
          <small v-if="installPage" class="pd-page" data-testid="plugin-conn-page">{{ lt(installPage.label) }}<a class="pd-link" :href="installPage.url" target="_blank" rel="noopener noreferrer">{{ pt('plugins.conn.choose') }}</a></small>
        </span>
        <span v-if="p.editable && account" class="pd-acts">
          <button v-if="keyed" type="button" class="pd-link wb-wait" :aria-busy="keyBusy || undefined" data-testid="plugin-conn-replace" @click="emit('act', 'replaceKey')">{{ pt('plugins.act.replaceKey') }}</button>
          <button v-if="keyed || p.connection.status === 'connected'" type="button" class="pd-link" data-testid="plugin-conn-switch" @click="emit('act', 'signin')">{{ pt(p.connection.status === 'expired' ? 'plugins.act.reconnect' : 'plugins.conn.switch') }}</button>
          <button type="button" class="pd-link" data-testid="plugin-conn-off" @click="emit('act', 'disconnect')">{{ pt('plugins.conn.off') }}</button>
        </span><span v-else></span>
      </div>
    </section>

    <div class="pd-tabs"><WbTabs v-model="tab" :items="tabs" data-testid="plugin-tabs" /></div>

    <!-- 概览 -->
    <div v-if="tab === 'overview'" class="pd-pane" data-testid="plugin-overview">
      <PluginCards :plugin="p" position="plugin_detail" />
      <div v-if="app" class="wb-card pd-rows" data-testid="plugin-app-nav">
        <div class="wb-row pd-row">
          <span class="k">{{ t('apps.detail.sec') }}</span>
          <span class="v">{{ shown ? t('apps.detail.shown') : t('apps.detail.hidden') }}<small v-if="isHome">{{ t('apps.detail.isHome') }}</small></span>
          <span class="pd-acts">
            <button type="button" class="pd-link" data-testid="plugin-nav-toggle" @click="setShown(!shown)">{{ shown ? t('apps.detail.hide') : t('apps.detail.show') }}</button>
            <button v-if="shown && !isHome" type="button" class="pd-link" data-testid="plugin-nav-home" @click="setHome">{{ t('apps.detail.setHome') }}</button>
            <button type="button" class="pd-link" data-testid="plugin-nav-adjust" @click="adjustOpen = true">{{ t('apps.detail.adjust') }}</button>
          </span>
        </div>
      </div>
      <section v-if="p.dependencies?.length" data-testid="plugin-detail-uses">
        <p class="pd-card-t">{{ t('apps.dep.sec') }}</p>
        <PluginDependencyRows :items="deps" @go="(d, a) => emit('dep', d, a)" />
      </section>
      <section v-if="p.permissions.app?.length" data-testid="plugin-detail-sees">
        <p class="pd-card-t">{{ t('apps.perm.see') }}</p>
        <AppPermissionsLive :plugin="p" @changed="(x) => emit('changed', x)" />
      </section>
      <AppNavDialog v-if="adjustOpen" @close="adjustOpen = false" />
      <div class="wb-card pd-rows">
        <div class="wb-row pd-row">
          <span class="k">{{ pt('plugins.sec.abilities') }}</span>
          <span class="v">{{ tools.length ? countText('plugins.abilities.count', tools.length) : pt(unreadable(p) ? 'plugins.abilities.unreachable' : 'plugins.abilities.none') }}<small v-if="abilityLine"><PhraseText :text="abilityLine" /></small></span>
          <button v-if="tools.length" type="button" class="pd-link" @click="tab = 'abilities'">{{ pt('plugins.detail.seeAbilities') }}</button><span v-else></span>
        </div>
        <div class="wb-row pd-row">
          <span class="k">{{ pt('plugins.sec.recent') }}</span>
          <span class="v">{{ recent || pt('plugins.recent.none') }}</span>
          <button type="button" class="pd-link" @click="emit('act', 'records')">{{ pt('plugins.act.records') }}</button>
        </div>
        <div v-if="p.usedBy?.length" class="wb-row pd-row" data-testid="plugin-used-by">
          <span class="k">{{ t('apps.dep.usedBy') }}</span>
          <span class="v">
            <button v-for="a in p.usedBy" :key="a.installId" type="button" class="pd-link" :title="t('plugins.usedBy.open')" :aria-label="`${t('plugins.usedBy.open')} ${lt(a.name)}`" :data-testid="`plugin-used-by-${a.installId}`" @click="openUsedBy(a)">{{ lt(a.name) }}</button>
          </span>
          <span></span>
        </div>
        <!-- 运维类插件：日常的费用、资源、操作记录与卡片按钮在运维页；这里只管装、卸、授权与版本（分工见运维页） -->
        <div v-if="p.category === 'ops' && p.serviceId && p.state !== 'installing'" class="wb-row pd-row" data-testid="plugin-ops-row">
          <span class="k">{{ pt('plugins.sec.ops') }}</span>
          <span class="v">{{ t('apps.ops.line') }}</span>
          <button type="button" class="pd-link" data-testid="plugin-go-ops" @click="emit('act', 'ops')">{{ t('apps.ops.go') }}</button>
        </div>
      </div>
    </div>

    <!-- 能做什么：插件包按风险档位设定（与运维连接同一套）；自建服务逐项列出，沿用它现有的设置，在「编辑」里改 -->
    <div v-else class="pd-pane" data-testid="plugin-abilities">
      <OpsTierPicker v-if="!custom && tools.length && p.policy" v-model="policy" :tools="tools" :readonly="p.state === 'revoked' || !p.editable" />
      <ul v-else-if="tools.length" class="wb-card pd-tools" data-testid="plugin-tool-list">
        <li v-for="x in tools" :key="x.name" class="pd-tool"><span>{{ lt(x.label) }}</span><span class="risk-pill" :data-r="x.risk">{{ riskText(x.risk) }}</span></li>
      </ul>
      <div v-else class="pd-none" data-testid="plugin-no-tools">
        <span>{{ pt(unreadable(p) ? 'plugins.abilities.unreachable' : 'plugins.abilities.none') }}</span>
        <button v-if="unreadable(p) && p.editable" type="button" class="pd-link" @click="emit('act', 'refresh')">{{ pt('plugins.act.refresh') }}</button>
      </div>
    </div>

    <!-- 版本与运行：参考图最下面的「版本」一块，我们把运行位置、会访问的地址也放在这里 -->
    <dl class="pd-about" data-testid="plugin-rows">
      <template v-if="custom">
        <div><dt>{{ pt('plugins.row.source') }}</dt><dd>{{ sourceText(p) }}</dd></div>
        <div><dt>{{ pt('plugins.row.egress') }}</dt><dd>{{ runOnText(p) }}<small>{{ pt('plugins.row.egressHint') }}</small></dd><button v-if="p.editable" type="button" class="pd-link" @click="emit('act', 'edit')">{{ pt('plugins.row.change') }}</button></div>
        <div><dt>{{ pt('plugins.row.audience') }}</dt><dd>{{ audienceText(p) }}<small v-if="p.custom?.audience.members">{{ countText('plugins.row.members', p.custom.audience.members) }}</small></dd></div>
      </template>
      <template v-else>
        <div><dt>{{ pt('plugins.row.version') }}</dt><dd>{{ p.version }}<small v-if="p.source === 'third_party' && p.publisher">{{ pt('plugins.from', { who: p.publisher }) }}</small></dd></div>
        <div><dt>{{ pt('plugins.row.source') }}</dt><dd>{{ sourceText(p) }}</dd></div>
        <div>
          <dt>{{ pt('plugins.row.runOn') }}</dt><dd>{{ runOnText(p) }}<small v-if="p.runOn.kind === 'machine'">{{ pt('plugins.row.runOnMachineHint') }}</small></dd>
          <button v-if="(p.source !== 'third_party' || awayFromFolder(p) || (p.permissions.multiMachine && !p.fromMachineId)) && canMoveRun(p) && p.state !== 'revoked' && p.editable" type="button" class="pd-link" data-testid="plugin-change-run" @click="emit('act', 'changeRunOn')">{{ pt('plugins.row.change') }}</button>
          <ul v-if="p.runOn.targets?.length" class="pd-targets" data-testid="plugin-targets">
            <li v-for="x in p.runOn.targets" :key="x.machineId" :data-state="x.state"><span>{{ x.machineName || pt('plugins.target.unnamed') }}</span><span>{{ targetText(x) }}</span></li>
          </ul>
        </div>
        <div v-if="p.permissions.hosts.length"><dt>{{ pt('plugins.row.hosts') }}</dt><dd class="pd-hosts"><code v-for="h in p.permissions.hosts" :key="h" class="pd-host">{{ h }}</code></dd></div>
      </template>
    </dl>
  </div>
</template>

<style scoped>
.pd { display: flex; flex-direction: column; padding: 26px 0 28px; }
.pd-targets { grid-column: 1 / -1; margin: 6px 0 0; padding: 0; max-height: 180px; overflow-y: auto; list-style: none; }
.pd-targets li { display: flex; justify-content: space-between; gap: 12px; padding: 3px 0; font-size: 12.5px; color: var(--ink-2); }
.pd-card { margin-top: 18px; padding: 12px 14px; background: var(--paper); }
.pd-card-t { margin: 0 0 8px; color: var(--ink); font-size: 13px; font-weight: 600; }
.pd-card-t small { margin-left: 8px; color: var(--ink-faint); font-size: 12px; font-weight: 400; }
.pd-acc { display: grid; grid-template-columns: auto minmax(0, 1fr) auto; align-items: center; gap: 10px; min-height: 40px; padding: 6px 10px; border-radius: 8px; background: var(--paper-2); }
.pd-acc + .pd-acc { margin-top: 6px; }
.pd-acc .k { color: var(--ink-2); font-size: 12.5px; min-width: 5em; }
.pd-acc .v { display: flex; align-items: center; flex-wrap: wrap; gap: 2px 8px; min-width: 0; font-size: 13px; color: var(--ink); }
.pd-acc .v small { color: var(--ink-faint); font-size: 12px; }
.pd-key { flex-basis: 100%; overflow: hidden; line-height: 1.6; text-overflow: ellipsis; white-space: nowrap; }
.pd-page { flex-basis: 100%; line-height: 1.6; }
.pd-page a { text-decoration: none; }
.pd-ok { color: var(--teal-ink, var(--azure-ink)); }
.pd-ok.no { color: var(--gold-ink); }

.pd-tabs { margin-top: 22px; }
.pd-pane { display: flex; flex-direction: column; gap: 12px; margin-top: 14px; }
.pd-rows { background: var(--paper); }
.pd-row { grid-template-columns: 96px minmax(0, 1fr) auto; min-height: 48px; padding-top: 9px; padding-bottom: 9px; }
.pd-row:hover { background: transparent; }
.pd-row .k { color: var(--ink-2); font-size: 12.5px; }
.pd-row .v { display: flex; flex-direction: column; align-items: flex-start; gap: 2px; min-width: 0; font-size: 13px; }
.pd-acts { display: inline-flex; gap: 2px; }
.pd-row .v small { color: var(--ink-faint); font-size: 12px; }
.pd-tools { margin: 0; padding: 0; list-style: none; background: var(--paper); }
.pd-tool { display: flex; align-items: center; justify-content: space-between; gap: 12px; min-height: 40px; padding: 6px 14px; border-top: 1px solid var(--line-2); font-size: 13px; color: var(--ink); }
.pd-tool:first-child { border-top: 0; }
.pd-none { display: flex; align-items: center; gap: 10px; min-height: 48px; padding: 6px 12px; border: 1px dashed var(--line); border-radius: 10px; color: var(--ink-2); font-size: 13px; }

/* 版本与运行：分隔线下一组键值，灰字小号，和参考图最下面的「版本」同一种分量 */
.pd-about { margin: 26px 0 0; padding-top: 16px; border-top: 1px solid var(--line-2); display: flex; flex-direction: column; gap: 12px; }
.pd-about > div { display: grid; grid-template-columns: 96px minmax(0, 1fr) auto; align-items: start; gap: 10px; }
.pd-about dt { color: var(--ink-faint); font-size: 12px; padding-top: 1px; }
.pd-about dd { margin: 0; display: flex; flex-direction: column; gap: 2px; min-width: 0; color: var(--ink); font-size: 13px; }
.pd-about dd small { color: var(--ink-faint); font-size: 12px; }
.pd-hosts { flex-direction: row !important; flex-wrap: wrap; gap: 6px !important; }
.pd-host { display: inline-block; max-width: 100%; padding: 1px 8px; border-radius: 6px; background: var(--paper-3); font-size: 12px; overflow-wrap: anywhere; }
.pd-link { border: 0; background: none; padding: 2px 4px; color: var(--azure-ink); font: inherit; font-size: 12.5px; cursor: pointer; white-space: nowrap; border-radius: 6px; }
.pd-link:hover { background: var(--azure-wash); }
@media (max-width: 680px) {
  .pd-row, .pd-about > div { grid-template-columns: 1fr auto; }
  .pd-row .k, .pd-about dt { grid-column: 1 / -1; }
  .pd-conn { grid-template-columns: auto minmax(0, 1fr); }
  .pd-conn .pd-acts { grid-column: 2; margin-left: -4px; }
}
</style>
