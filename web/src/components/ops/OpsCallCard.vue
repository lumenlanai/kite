<script setup lang="ts">
// 「等你决定」里运维相关的卡（kind=ops_call，卡号前缀 mx_）：
//   call = 智能体（或团队成员）发起、会花钱 / 删除 / 没标级别的一件事，卡上给冻结的预览，你同意才执行一次；
//   connect = 智能体请你连接一家服务，卡上只有「去连接」，表单在弹框里；
//   app_permission = 应用想看哪些内容，逐项选（AppPermissionCard.vue），不走同意 / 不同意；
//   checkin_failed = 一键开出的服务器长时间没接入，选释放或再等。
// 卡面结构照平台报价卡：来源行、问题、正文、底部有效期 + 按钮；结果用浮层说，不在卡下插提示。
// 同意只点一次：凭据这会儿取不到时卡原位说差什么，回到页面用同一份同意自动继续。
import { computed, inject, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { locale, t, type TParams } from '../../i18n'
import { toast, toastError } from '../../composables/useToast'
import { useDecisionsStore } from '../../stores/decisions'
import { useAuthStore } from '../../stores/auth'
import { useRouteDialogsStore } from '../../stores/routeDialogs'
import { useViewport } from '../../composables/useViewport'
import { handsOffToApp, isMobileKeptRoute } from '../../util/mobileHandoff'
import { OpsApiError, opsApi, opsErrorText, startUnpriced } from '../../api/ops'
import { APP_TELLS, lt, opsMoney, opsNeedsYouReason, vaultParams } from '../../util/opsFormat'
import { ecoProductUrl } from '../../api/config'
import { botAt } from '../bots/botTime'
import type { MessageKey } from '../../i18n/messages'
import type { DecisionView, OpsCallView, OpsPreviewItem } from '../../wire/events'
import { OPS_PATH } from './opsEntry'
import { pluginsLink } from '../plugins/pluginsLink'
import { tight } from '../plugins/pluginText'
import AppPermissionCard from './AppPermissionCard.vue'
import ReloginButton from '../ReloginButton.vue'
import ServerReleaseDialog from './ServerReleaseDialog.vue'

const props = defineProps<{ decision: DecisionView }>()
const decisions = useDecisionsStore()
const auth = useAuthStore()
const routeDialogs = useRouteDialogsStore()
const router = useRouter()
const c = computed(() => props.decision.opsCall!)
const appTells = inject(APP_TELLS, null)
const busy = ref(false)
const releaseOpen = ref(false)

const variant = computed(() => c.value.kind)
/** 请你连接插件账号的卡：与「连接一家运维服务」同一张卡面，去的地方不同。 */
const pluginConnect = computed(() => variant.value === 'connect' && !!c.value.installId)
const isTeam = computed(() => c.value.who.kind === 'member')
// 自动化在你不在时想做的事：来源行写自动化与那一次运行，卡上多一句说明和「看这次运行」。
const isAutomation = computed(() => c.value.who.kind === 'automation')
// 自动化已被删除：服务端不再带那次运行的编号，来源行只写「已删除的自动化」、没有「看这次运行」，卡照常由你处理。
const deleted = computed(() => isAutomation.value && !c.value.who.runId)
// 手机上打不开自动化页时不给这个去处。
const { narrow } = useViewport()
const runOpens = computed(() => !narrow.value || !handsOffToApp() || isMobileKeptRoute('automations'))
const ab = (key: string, p?: TParams) => t(key as MessageKey, p)
const preview = computed(() => c.value.preview)
const asker = computed(() => {
  const w = c.value.who
  if (w.kind === 'kite') return t('decision.ops.fromKite')
  if (w.kind === 'member') return t('decision.ops.fromMember', { name: w.name, service: c.value.serviceName })
  if (w.kind === 'me') return t('decision.ops.fromMe')
  if (w.kind === 'app') return t('decision.ops.fromApp', { app: w.appName || w.name })
  if (w.kind === 'automation') return deleted.value ? ab('automations.decide.deleted') : ab('automations.decide.from', { name: w.name, time: w.runAt ? botAt(w.runAt, locale.value) : '' })
  return w.actionName ? `${w.name} · ${w.actionName}` : w.name
})
const title = computed(() => lt(preview.value?.summary) || c.value.toolLabel)
const tag = computed<[string, string]>(() => {
  if (variant.value === 'connect') return ['write', t(pluginConnect.value ? 'decision.plugin.connect.tag' : 'decision.ops.tag.connect')]
  if (variant.value === 'checkin_failed') return ['cost', t('decision.ops.tag.billing')]
  return [c.value.risk, t(`ops.risk.${c.value.risk}`)]
})
const itemLine = (i: OpsPreviewItem) => [i.name, lt(i.detail), i.cost ? opsMoney(i.cost, i.costPer) : ''].filter(Boolean).join(' · ')
const lines = computed(() => (preview.value?.lines ?? []).map(lt))
const settled = computed(() => !!c.value.settledBy)
const yesLabel = computed(() => {
  if (isTeam.value) return t('decision.ops.approveTeam')
  if (preview.value?.quote) return t('decision.ops.approveCreate')
  return c.value.risk === 'delete' ? t('decision.ops.approveDelete') : t('decision.ops.approve')
})
const noLabel = computed(() => (isTeam.value ? t('decision.ops.declineTeam') : variant.value === 'connect' ? t('decision.ops.notNow') : t('decision.ops.decline')))
const foot = computed(() => {
  if (pluginConnect.value) return t('decision.plugin.connect.foot')
  if (isTeam.value) return t('decision.ops.foot.team')
  if (preview.value?.quote) return t('decision.ops.foot.quote')
  return t('decision.ops.foot.default')
})

function settle(msg: string, kind: 'info' | 'error' = 'info') {
  if (kind === 'error') toastError(msg)
  else toast(msg)
  decisions.forget(props.decision.id)
}
// 已经同意、还差一步：needs = 要你去保管应用处理（reason 说差哪一步），unreachable = 保管应用暂时没响应。
const waiting = ref<{ kind: 'needs' | 'unreachable'; reason: string } | null>(null)
const root = ref<HTMLElement>()
// 换说明与按钮时卡高不动：按换之前的高度定住，多出来的字由正文区让出。
const heldHeight = ref(0)
const waitingText = computed(() => {
  const w = waiting.value
  if (!w) return ''
  if (w.kind === 'unreachable') return t('decision.ops.waiting.unreachable', vaultParams())
  return t(`decision.ops.waiting.${opsNeedsYouReason(w.reason) || 'confirm'}` as MessageKey, vaultParams())
})
function wait(e: OpsApiError) {
  if (!waiting.value) heldHeight.value = root.value?.offsetHeight ?? 0
  waiting.value = { kind: e.code === 'mcp_vault_unreachable' ? 'unreachable' : 'needs', reason: e.reason }
}
// 收回「已同意、还差一步」：改点拒绝，或继续时遇到别的问题，卡回到最初的样子，不再自己提交。
function withdraw() {
  waiting.value = null
  heldHeight.value = 0
}
function openVault() {
  window.open(ecoProductUrl('keytail'), '_blank', 'noopener')
}
// 离开过页面再回来才接着办，每回来一次最多试一次（focus 与 visibilitychange 会一起到）。
let away = false
function leave() { away = true }
function back() {
  if (document.visibilityState === 'hidden') return leave()
  if (!away || !waiting.value || busy.value || settled.value) return
  away = false
  void answer(true)
}
onMounted(() => {
  window.addEventListener('blur', leave)
  window.addEventListener('focus', back)
  document.addEventListener('visibilitychange', back)
})
onBeforeUnmount(() => {
  window.removeEventListener('blur', leave)
  window.removeEventListener('focus', back)
  document.removeEventListener('visibilitychange', back)
})
// 这次调用的真实结局，一句话。
function outcomeText(call: OpsCallView): { text: string; ok: boolean } {
  switch (call.status) {
    case 'succeeded': return { text: t('decision.ops.outcome.succeeded'), ok: true }
    case 'confirmed':
    case 'running': return { text: t('decision.ops.outcome.running'), ok: true }
    case 'unknown': return { text: t(call.code === 'connect_outcome_unknown' ? 'ops.err.mayHaveRun' : 'ops.err.outcomeUnknown'), ok: false }
    case 'rejected': return { text: call.code === 'ops_call_withdrawn' ? t('ops.err.withdrawn') : t('decision.ops.outcome.rejected'), ok: false }
    case 'expired': return { text: t('decision.ops.outcome.expired'), ok: false }
    case 'stale': return { text: t('decision.ops.outcome.stale'), ok: false }
    case 'failed': {
      if (['mcp_credential_gone', 'ops_credential_unusable', 'mcp_binding_expired'].includes(call.code ?? '')) return { text: t('decision.ops.outcome.credential'), ok: false }
      if (startUnpriced(call.code, call.tool)) return { text: t('ops.err.startBillingUnknown'), ok: false }
      const why = opsErrorText(new OpsApiError(call.code ?? ''))
      return { text: why === t('ops.err.generic') ? t('decision.ops.outcome.failed') : t('decision.ops.outcome.failedWhy', { why }), ok: false }
    }
    default: return { text: t('ops.err.settled'), ok: false }
  }
}
// 仍未就绪（含回到页面后的自动继续）就停在原位，不弹提示；别的问题一律收回同意并说明原因。
async function answer(yes: boolean) {
  if (busy.value) return
  busy.value = true
  if (!yes) withdraw()
  try {
    if (yes) {
      await opsApi.confirm(c.value.callId, preview.value?.previewHash ?? '')
      settle(preview.value?.quote ? t('decision.ops.done.create') : isTeam.value ? t('decision.ops.done.team', { name: c.value.who.name }) : t('decision.ops.done.approve'))
    } else {
      await opsApi.reject(c.value.callId)
      settle(isTeam.value ? t('decision.ops.done.declineTeam', { name: c.value.who.name }) : t('decision.ops.done.decline'))
    }
  } catch (e) {
    busy.value = false
    const err = e instanceof OpsApiError ? e : null
    const ended = err?.call && err.call.status !== 'awaiting_confirmation' ? err.call : null
    // 已有结局（执行过了、别的管理员处理了、已过期、内容变了）：这张卡的使命结束，用一句浮层照实说。
    if (err && ['ops_preview_stale', 'ops_call_expired'].includes(err.code)) settle(opsErrorText(err), 'error')
    else if (ended && startUnpriced(ended.code, ended.tool) && appTells?.(c.value.callId)) decisions.forget(props.decision.id)
    else if (ended) {
      const outcome = outcomeText(ended)
      settle(outcome.text, outcome.ok ? 'info' : 'error')
    } else if (err?.code === 'ops_call_settled') settle(opsErrorText(err), 'error')
    else if (yes && err && ['ops_needs_you', 'ops_needs_presence', 'mcp_vault_unreachable'].includes(err.code)) wait(err)
    else {
      withdraw()
      toastError(opsErrorText(e, '', c.value.tool))
    }
  }
}
// 「去连接」：把人带到运维页、打开已选好这家的添加服务弹框；卡本身不放表单。地址里只带卡号（建议的凭据由运维页从卡的内容里取）。连接成功后服务端把这张卡结清。
function goConnect() {
  routeDialogs.close()
  // 插件的账号：到设置 · 插件。没连的进「连接账号」；密钥快到期或对方不认的，进详情原地换。
  if (pluginConnect.value) {
    const cred = c.value.credential?.id
    const method = c.value.connectMethod
    return void router.push(pluginsLink({ plugin: c.value.installId, open: 'connect', ...(cred ? { cred } : {}), ...(method ? { method } : {}) }))
  }
  void router.push({ path: OPS_PATH, query: { connect: c.value.catalogId ?? '', card: props.decision.id } })
}
async function keepWaiting() {
  if (busy.value || !c.value.serverId) return
  busy.value = true
  try {
    await opsApi.keepWaiting(c.value.serverId)
    settle(t('decision.ops.done.wait'))
  } catch (e) {
    busy.value = false
    toastError(opsErrorText(e))
  }
}
function openRun() {
  const w = c.value.who
  routeDialogs.close()
  void router.push({ path: '/automations', query: { automation: w.botId ?? '', run: w.runId ?? '' } })
}
function released() {
  settle(t('decision.ops.done.release', { name: c.value.serviceName }))
}
</script>

<template>
  <AppPermissionCard v-if="variant === 'app_permission'" :decision="decision" :asker="asker" />
  <article v-else ref="root" class="dc" data-testid="decision-card" data-kind="ops_call" :data-variant="variant" :style="heldHeight ? { height: `${heldHeight}px` } : undefined">
    <div class="dc-meta"><span class="dc-asker">{{ asker }}</span><span class="risk-pill" :data-r="tag[0]">{{ tag[1] }}</span></div>
    <p class="dc-question">{{ title }}</p>
    <div class="oc-body">
      <template v-if="variant === 'connect'">
        <p class="oc-txt" data-testid="ops-call-connect-body">{{ pluginConnect ? tight(t('decision.plugin.connect.body', { name: c.serviceName, site: lt(c.connectSite) || c.serviceName })) : t('decision.ops.connect.body', { name: c.serviceName }) }}</p>
        <p v-if="c.credential" class="oc-why" data-testid="ops-call-suggest">{{ t(c.credential.fit === 'untagged' ? 'decision.ops.connect.suggestUntagged' : 'decision.ops.connect.suggest', { name: c.credential.name }) }}</p>
      </template>
      <template v-else-if="variant === 'checkin_failed'">
        <ul><li v-for="(l, i) in lines" :key="i" :class="{ keep: i === 0 }">{{ l }}</li></ul>
        <p class="oc-why">{{ t('decision.ops.checkin.note') }}</p>
      </template>
      <template v-else>
        <div v-if="preview?.quote" class="oc-price">
          <b>{{ opsMoney(preview.quote.unit) }}</b><span>{{ t(`ops.per.${preview.quote.per}`) }}</span>
          <small v-if="preview.quote.monthlyEstimate">{{ t('decision.ops.monthly', { amount: opsMoney(preview.quote.monthlyEstimate) }) }}</small>
          <small v-if="preview.quote.bandwidth && preview.quote.bandwidthPer === 'GB'" data-testid="ops-quote-traffic">{{ t('ops.quote.traffic', { price: opsMoney(preview.quote.bandwidth) }) }}</small>
        </div>
        <ul v-if="lines.length || preview?.deletes?.length || preview?.keepsBilled?.length">
          <li v-for="(l, i) in lines" :key="`l${i}`">{{ l }}</li>
          <li v-for="i in preview?.deletes ?? []" :key="`d${i.kind}${i.name}`" class="del">{{ t('decision.ops.deletes', { item: itemLine(i) }) }}</li>
          <li v-for="i in preview?.keepsBilled ?? []" :key="`k${i.kind}${i.name}`" class="keep">{{ t('decision.ops.keeps', { item: itemLine(i) }) }}</li>
        </ul>
        <p v-if="c.priorUnknown" class="oc-warn" data-testid="ops-call-prior-unknown">{{ t('decision.ops.priorUnknown') }}</p>
        <p v-if="preview?.reason" class="oc-why">{{ t('decision.ops.reason', { reason: preview.reason }) }}</p>
        <p v-if="isTeam" class="oc-why">{{ t('decision.ops.teamNote', { name: c.who.name }) }}</p>
        <p v-if="isAutomation" class="oc-why" data-testid="ops-call-automation-note">{{ ab('automations.decide.note') }}</p>
      </template>
    </div>
    <div class="oc-foot">
      <button v-if="isAutomation && !deleted && c.who.runId && runOpens" type="button" class="oc-link" data-testid="ops-call-open-run" @click="openRun">{{ ab('automations.decide.open') }}</button>
      <span class="oc-faint" data-testid="ops-call-foot">{{ settled ? t('decision.ops.settledBy', { name: c.settledBy ?? '' }) : waitingText || foot }}</span>
      <div v-if="!settled" class="oc-btns">
        <template v-if="variant === 'connect'">
          <button type="button" class="dc-opt" :disabled="busy" data-testid="ops-call-reject" @click="answer(false)">{{ noLabel }}</button>
          <ReloginButton v-if="auth.cardNeedsRelogin(decision)" class="dc-opt dc-yes" :card="decision.id" />
          <button v-else type="button" class="dc-opt dc-yes" data-testid="ops-call-connect" @click="goConnect">{{ t('decision.ops.goConnect') }}</button>
        </template>
        <template v-else-if="variant === 'checkin_failed'">
          <button type="button" class="dc-opt" :disabled="busy" data-testid="ops-call-wait" @click="keepWaiting">{{ t('decision.ops.wait') }}</button>
          <button type="button" class="dc-opt dc-yes danger" :disabled="busy" data-testid="ops-call-release" @click="releaseOpen = true">{{ t('decision.ops.release') }}</button>
        </template>
        <template v-else>
          <button type="button" class="dc-opt" :disabled="busy" data-testid="ops-call-reject" @click="answer(false)">{{ noLabel }}</button>
          <button v-if="waiting?.kind === 'needs'" type="button" class="dc-opt dc-yes" data-testid="ops-call-vault" @click="openVault">{{ t('ops.add.goToVault', vaultParams()) }}</button>
          <button v-else type="button" class="dc-opt dc-yes" :class="{ danger: c.risk === 'delete' }" :disabled="busy" data-testid="ops-call-approve" @click="answer(true)">{{ waiting ? t('ops.add.retry') : yesLabel }}</button>
        </template>
      </div>
    </div>
    <ServerReleaseDialog v-if="releaseOpen && c.serverId" :server-id="c.serverId" :name="c.serviceName" @close="releaseOpen = false" @released="released" />
  </article>
</template>

<style scoped>
.dc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; height: 100%; max-height: 100%; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); min-width: 0; }
.dc-meta { display: flex; align-items: baseline; gap: 6px; min-width: 0; font-size: 11px; color: var(--ink-faint); }
.dc-asker { flex: 1 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; color: var(--ask-accent); font-weight: 600; }
.dc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.dc-question { flex: none; margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); }
.oc-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; display: flex; flex-direction: column; gap: 6px; }
.oc-price { display: flex; align-items: baseline; gap: 4px; font-size: 13px; color: var(--ink-2); }
.oc-price b { font-size: 22px; color: var(--ink); }
.oc-price small { margin-left: 10px; color: var(--ink-faint); }
.oc-body ul { margin: 0; padding-left: 16px; font-size: 13px; color: var(--ink-2); line-height: 1.7; overflow-wrap: anywhere; }
.oc-body li.del { color: var(--verm-ink); }
.oc-body li.keep { color: var(--gold-ink); }
.oc-txt { margin: 0; font-size: 13px; color: var(--ink-2); line-height: 1.7; }
.oc-warn { margin: 0; font-size: 12px; color: var(--gold-ink); }
.oc-why { margin: 0; font-size: 12px; color: var(--ink-faint); }
.oc-foot { flex: none; display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.oc-faint { color: var(--ink-faint); font-size: 12px; }
.oc-btns { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; margin-left: auto; }
.oc-link { border: 0; background: none; padding: 0; color: var(--azure-strong); font: inherit; font-size: 12px; cursor: pointer; }
.oc-link:hover { text-decoration: underline; }
.dc-opt { font: inherit; font-size: 12.5px; line-height: 1.4; color: var(--azure-strong); background: var(--azure-wash); border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; padding: 7px 14px; cursor: pointer; white-space: nowrap; }
.dc-opt:disabled { opacity: 0.5; cursor: not-allowed; }
.dc-yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
.dc-yes.danger { background: var(--vermilion); border-color: var(--vermilion); }
</style>
