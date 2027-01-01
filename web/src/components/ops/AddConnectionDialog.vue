<script setup lang="ts">
// 「添加服务」弹框：一个弹框走完 选服务 → 凭据与权限 → 试连。
// 云版的凭据只在密钥保管应用里选或新建（叠在上面的嵌入框，页面读不到框里填的内容）：先不带凭据建一条「待绑定」的连接拿到服务号，
// 再在框里选一份已有的（没有就新建）并由本人点「允许」建绑定（云服务器类紧接着准备一份登录密钥对），最后启用；弹框取消就把没启用的连接删掉。
// 凭据一行先显示保管应用里有几份可直接用的（只有数量，不带值），也显示智能体建议的那一份；个人版 / 团队版在共用的「保险箱」区块里填，由云鸢封存。
// 试连结果在固定高度的结果位里替换，弹框尺寸不变；结果另走浮层。
// 「允许智能体做什么」用 OpsTierPicker（与运维页的「权限」同一个选择组件）；凭据一行的各种状态等高（62px），其下各节位置不动。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { t, tn, type MessageKey } from '../../i18n'
import { toast, toastError } from '../../composables/useToast'
import { McpApiError, mcpApi } from '../../api/mcpServicesApi'
import type { MCPEgressMachine, OpsCredentialCounts, OpsCredentialRef } from '../../api/mcpServices'
import { OpsApiError, opsApi, opsErrorText, type OpsBegun } from '../../api/ops'
import { useWebCapsStore } from '../../stores/webCaps'
import { newKey } from '../../util/idempotencyKey'
import { lt, opsConnectionIssue, opsList, vaultParams } from '../../util/opsFormat'
import { ecoProductUrl } from '../../api/config'
import type { OpsCatalogEntry, OpsCatalogItem, OpsConnection, OpsPolicy } from '../../wire/events'
import type { ScopeOption } from '../mcp/McpServiceDialog.vue'
import KeytailFrame from '../keytail/KeytailFrame.vue'
import { FRAME_CAP_OPS_CHOOSE } from '../keytail/frameProtocol'
import VaultBlock from '../vault/VaultBlock.vue'
import VaultFields from '../vault/VaultFields.vue'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import { OPS_DEFAULT_POLICY } from './opsEntry'
import OpsTierPicker from './OpsTierPicker.vue'

const props = defineProps<{ preset?: string; catalog?: OpsCatalogItem[]; scopeOptions?: ScopeOption[]; presetCredential?: OpsCredentialRef; replacement?: OpsConnection }>()
const emit = defineEmits<{ close: []; connected: [catalogId: string]; refresh: []; settings: [serviceId: string, focus?: 'egress'] }>()

const caps = useWebCapsStore()
// 可以连接的服务（名称、简介、来源）：调用方没给、也没指定服务才取；指定了的，返回到选服务那一步再取。
const listed = ref<OpsCatalogItem[]>(props.catalog ?? [])
const listState = ref<'loading' | 'ok' | 'failed'>(props.catalog ? 'ok' : 'loading')
const step = ref<1 | 2 | 3>(props.preset ? 2 : 1)
// 选中的那一项：要填的内容、工具与帮助在选中之后才取。
const chosenId = ref(props.preset ?? '')
const entry = ref<OpsCatalogEntry>()
const entryState = ref<'loading' | 'failed'>('loading')
let entrySeq = 0
const scopeIdx = ref('0')
const policy = ref<OpsPolicy>(props.replacement?.policy ?? OPS_DEFAULT_POLICY())
// 兼容旧服务端：它只认写入方式（直接 / 先问），「不允许」按先问交给它；新服务端以 policy 为准。
const legacyWriteMode = () => (policy.value.write === 'direct' ? 'direct' : 'ask')
const beganPolicy = ref('')
const egress = ref('')
const machines = ref<MCPEgressMachine[]>([])
const entered = ref<InstanceType<typeof VaultFields> | null>(null)
const bindingId = ref('')
const serverKey = ref('')
const pickedName = ref('')
const begun = ref<OpsBegun | null>(null)
const vaultStage = ref<'bind' | 'server'>('bind')
const vaultOpen = ref(false)
const busy = ref(false)
type TestState = 'testing' | 'ok' | 'auth_failed' | 'credentialUnusable' | 'needsYou' | 'vaultUnreachable' | 'egressOffline' | 'noResponse'
const test = ref<TestState>('testing')
const connection = ref<OpsConnection | null>(null)
const replacement = ref(props.replacement)
// 已启用、但权限一档没存上：连接按默认权限保持连着，主按钮换成「再保存一次」（只重试存权限）。
const policyUnsaved = ref(false)

// 保管应用里可用于这项服务的凭据：只有数量（matched 已标为该平台 / untagged 没写平台），没有值。
type CountsState = 'loading' | 'ok' | 'failed' | 'notConnected' | 'unsupported'
const countsState = ref<CountsState>('loading')
const counts = ref<OpsCredentialCounts>({ matched: 0, untagged: 0 })
// 智能体建议的那一份（从连接卡进来时带）；核对后还可用才保留。
const suggest = ref<OpsCredentialRef | null>(props.presetCredential ?? null)
let countsAbort: AbortController | undefined
let countsSeq = 0

const useVault = computed(() => caps.mcpCredentialVault)
const showScope = computed(() => !replacement.value && (props.scopeOptions?.length ?? 0) > 1)
const showEgress = computed(() => !replacement.value && caps.mcpMachineEgress)
const ready = computed(() => {
  const e = entry.value
  if (!e) return false
  return useVault.value ? !!bindingId.value && (!e.cloudServers || !!serverKey.value) : !!entered.value?.ready
})
// 凭据类型：单个令牌是 api_token，访问密钥对（两个字段）是 access_key（密钥保管应用的嵌入页按它出表单）。
const credentialType = computed(() => ((entry.value?.fields.length ?? 0) > 1 ? 'access_key' : 'api_token'))
// 嵌入页地址：查询串里只有服务与类型；能力标记和预选的凭据编号放在 # 片段里（片段不发给服务器，也不进访问日志）。
const embedPath = computed(() => {
  const b = begun.value
  if (vaultStage.value === 'server') return `/embed/server/new?${new URLSearchParams({ target: b?.serverTargetId ?? '', mode: 'create' })}`
  const query = new URLSearchParams({ service: entry.value?.id ?? '', type: credentialType.value, targetId: b?.serviceId ?? '', name: lt(entry.value?.name).slice(0, 64) })
  const hash = new URLSearchParams({ cap: FRAME_CAP_OPS_CHOOSE, ...(suggest.value ? { cred: suggest.value.id } : {}) })
  return `/embed/mcp/bind?${query}#${hash}`
})
// 框打不开时的退路：去保管应用新建（带上类型与服务，保管应用的工作台会弹出预填好的新建框）。
const framePath = computed(() => (vaultStage.value === 'bind' ? `/?${new URLSearchParams({ new: credentialType.value, service: entry.value?.id ?? '' })}` : '/'))
const vaultTitleKey = computed<MessageKey>(() => (vaultStage.value === 'server' ? 'ops.add.vaultServerTitle' : 'ops.add.vaultTitle'))

// 凭据一行的状态（行高固定 62，各状态等高）。
type CredState = 'loading' | 'failed' | 'notConnected' | 'generic' | 'matched' | 'untagged' | 'none' | 'suggested' | 'picked' | 'pickedServer' | 'connected'
const credState = computed<CredState>(() => {
  if (connection.value) return 'connected'
  if (bindingId.value) return entry.value?.cloudServers && !serverKey.value ? 'pickedServer' : 'picked'
  if (countsState.value === 'loading') return 'loading'
  if (countsState.value === 'failed') return 'failed'
  if (countsState.value === 'notConnected') return 'notConnected'
  if (countsState.value === 'unsupported') return 'generic'
  if (suggest.value) return 'suggested'
  if (counts.value.matched > 0) return 'matched'
  if (counts.value.untagged > 0) return 'untagged'
  return 'none'
})
const credHead = computed(() => {
  const s = credState.value
  if (s === 'connected') return t('ops.add.credRow.connected')
  return s === 'picked' || s === 'pickedServer' ? t('ops.add.credRow.picked', { name: pickedName.value || name.value }) : ''
})
const credLine = computed(() => {
  const vault = vaultParams()
  switch (credState.value) {
    case 'connected': return ''
    case 'picked': return t('ops.add.credRow.pickedNote', vault)
    case 'pickedServer': return t('ops.add.credRow.serverStep')
    case 'loading': return t('ops.add.credRow.loading', vault)
    case 'failed': return t('ops.add.credRow.failed', vault)
    case 'notConnected': return t('ops.add.credRow.notConnected', vault)
    case 'generic': return t('ops.add.credRow.generic', vault)
    case 'suggested': return t('ops.add.credRow.suggested', { ...vault, name: suggest.value?.name ?? '' })
    case 'matched': return tn('ops.add.credRow.matched', counts.value.matched, { ...vault, vendor: name.value })
    case 'untagged': return tn('ops.add.credRow.untagged', counts.value.untagged, vault)
    default: return t('ops.add.credRow.none', { ...vault, vendor: name.value })
  }
})
// 说明折成两行时末行不只剩一两个字：英文末尾两个词、中文末尾四个字绑在一起不拆行。
const credLineParts = computed<[string, string]>(() => {
  const s = credLine.value
  if (/\p{Script=Han}/u.test(s)) { const cut = Math.max(0, s.length - 4); return [s.slice(0, cut), s.slice(cut)] }
  const words = s.split(' ')
  return words.length > 3 ? [`${words.slice(0, -2).join(' ')} `, words.slice(-2).join(' ')] : ['', s]
})
// 主按钮的文字与去向：从「继续」进云服务器那一步，其余都进选择那一步。
const credPrimary = computed<{ label: string; stage: 'bind' | 'server'; pri: boolean } | null>(() => {
  const vault = vaultParams()
  switch (credState.value) {
    case 'connected': return null
    case 'picked': return { label: t('ops.add.credRow.btnAgain'), stage: 'bind', pri: false }
    case 'pickedServer': return { label: t('ops.add.credRow.btnContinue'), stage: 'server', pri: true }
    case 'suggested': return { label: t('ops.add.credRow.btnConfirm', vault), stage: 'bind', pri: true }
    case 'none': return { label: t('ops.add.credRow.btnCreateOrPick', vault), stage: 'bind', pri: true }
    default: return { label: t('ops.add.credRow.btnPick', vault), stage: 'bind', pri: credState.value !== 'failed' }
  }
})

// 读保管应用里的凭据数量；选定服务时发一次，切换服务时取消上一次没回来的请求，晚到的结果直接丢弃。
async function loadCounts() {
  const e = entry.value
  countsAbort?.abort()
  if (!e || !useVault.value) return
  const abort = new AbortController()
  countsAbort = abort
  const seq = ++countsSeq
  countsState.value = 'loading'
  try {
    const got = await mcpApi.opsCredentialCounts(e.id, suggest.value?.id, abort.signal, undefined, replacement.value?.serviceId)
    if (seq !== countsSeq) return
    counts.value = got.counts
    if (suggest.value) {
      if (got.item) suggest.value = got.item
      else {
        suggest.value = null
        toastError(t('ops.add.credRow.suggestGone'))
      }
    }
    countsState.value = 'ok'
  } catch (err) {
    if (seq !== countsSeq || (err instanceof McpApiError && err.code === 'aborted')) return
    const code = err instanceof McpApiError ? err.code : ''
    countsState.value = code === 'ops_vault_not_connected' ? 'notConnected' : code === 'ops_credentials_unsupported' ? 'unsupported' : 'failed'
    if (countsState.value === 'failed') toastError(t('ops.add.credRow.failedToast', vaultParams()))
  }
}
// 去保管应用新建回来：行停在读取失败 / 没有可选项时重读一次。
function onWindowFocus() {
  if (!useVault.value || !entry.value || bindingId.value || connection.value || countsState.value === 'loading') return
  if (countsState.value === 'failed' || (countsState.value === 'ok' && !suggest.value && counts.value.matched + counts.value.untagged === 0)) void loadCounts()
}

async function loadList(refresh = false) {
  listState.value = 'loading'
  try {
    listed.value = await opsApi.catalog(refresh)
    listState.value = 'ok'
  } catch {
    listState.value = 'failed'
  }
}
// 取选中的那一项；切走之后才回来的直接丢弃。换凭据带那条连接的编号，按已装的那一份给。
async function loadEntry(refresh = false) {
  const seq = ++entrySeq
  entry.value = undefined
  entryState.value = 'loading'
  try {
    const got = await opsApi.service(chosenId.value, { serviceId: replacement.value?.serviceId, refresh })
    if (seq !== entrySeq) return
    entry.value = got
    void loadCounts()
  } catch {
    if (seq === entrySeq) entryState.value = 'failed'
  }
}
watch(() => props.catalog, (cat) => {
  if (!cat) return
  listed.value = cat
  listState.value = 'ok'
})
// 可选的电脑：选定了服务、又要选从哪里连接时才取，只取一次。
const stopMachines = watch(() => !!entry.value && showEgress.value, (need) => {
  if (!need) return
  stopMachines()
  void mcpApi.egressMachines().then((m) => { machines.value = m }).catch(() => {})
})
onMounted(() => {
  window.addEventListener('keydown', onKey)
  window.addEventListener('focus', onWindowFocus)
  if (chosenId.value) void loadEntry()
  else if (!props.catalog) void loadList()
})
onBeforeUnmount(() => {
  window.removeEventListener('keydown', onKey)
  window.removeEventListener('focus', onWindowFocus)
  countsAbort?.abort()
})
function onKey(e: KeyboardEvent) {
  if (e.key !== 'Escape' || busy.value) return
  if (vaultOpen.value) vaultOpen.value = false
  else closeDialog()
}
// 关弹框：还没启用的「待绑定」连接顺手删掉（尽力而为，删不掉的服务端过一小时自己清）；已启用、只差存权限的，告诉页面刷新。
function closeDialog() {
  const b = begun.value
  if (b && !connection.value && !replacement.value) void opsApi.discard(b.serviceId).catch(() => {})
  if (connection.value && step.value === 2) emit('connected', entry.value?.id ?? '')
  else if (connection.value || replacement.value) emit('refresh')
  emit('close')
}

function choose(e: OpsCatalogItem) {
  chosenId.value = e.id
  entered.value?.clear()
  bindingId.value = ''
  serverKey.value = ''
  pickedName.value = ''
  discardBegun()
  replacement.value = undefined
  // 建议的凭据只对连接卡指的那项服务有效。
  if (e.id !== props.preset) suggest.value = null
  policy.value = OPS_DEFAULT_POLICY()
  step.value = 2
  void loadEntry()
}
function backToList() {
  entrySeq++ // 还没回来的那一项作废
  countsAbort?.abort()
  step.value = 1
  if (listState.value !== 'ok') void loadList()
}

const scopeChoices = computed<KOption[]>(() => (props.scopeOptions ?? []).map((o, i) => ({ value: String(i), label: o.label })))
const egressOptions = computed<KOption[]>(() => [{ value: '', label: t('ops.add.egress.kite') }, ...machines.value.map((m) => ({ value: m.id, label: m.name }))])

function discardBegun() {
  const b = begun.value
  begun.value = null
  if (b && !replacement.value) void opsApi.discard(b.serviceId).catch(() => {})
}
const scopeInput = () => {
  const sc = props.scopeOptions?.[Number(scopeIdx.value)]
  return replacement.value
    ? { scope: 'user' as const, replaceServiceId: replacement.value.serviceId }
    : { scope: sc?.scope === 'team' || sc?.scope === 'org' ? sc.scope : 'user', ...(sc?.scopeId ? { scopeId: sc.scopeId } : {}), version: entry.value?.version, previewHash: entry.value?.previewHash } as const
}
// 打开保管应用：先建「待绑定」的连接（服务号要给保管应用建绑定用）。stage 指定进选择那一步还是云服务器登录密钥那一步。
async function openVault(stage?: 'bind' | 'server') {
  const e = entry.value
  if (!e || busy.value) return
  busy.value = true
  try {
    if (!begun.value) {
      begun.value = await opsApi.begin({ catalogId: e.id, ...scopeInput(), writeMode: legacyWriteMode(), policy: policy.value, ...(egress.value ? { egressMachineId: egress.value } : {}), idempotencyKey: newKey() })
      beganPolicy.value = JSON.stringify(begun.value.policy ?? replacement.value?.policy ?? policy.value)
    }
    vaultStage.value = stage ?? (bindingId.value && e.cloudServers && !serverKey.value ? 'server' : 'bind')
    vaultOpen.value = true
  } catch (err) {
    await onSubmitError(err)
  } finally {
    busy.value = false
  }
}
// 框里选好并允许了一份凭据（bound）：名称只能再问一次（只有名称，拿不到值）；云服务器类要再准备一份登录密钥对，其它服务到这里就绑好了。
function onVaultResult(r: { outcome: string; bindingId?: string; credentialId?: string; publicKey?: string }) {
  if (vaultStage.value === 'bind' && r.outcome === 'bound' && r.bindingId) {
    bindingId.value = r.bindingId
    serverKey.value = '' // 换了一份凭据：之前准备的登录密钥不再对应
    pickedName.value = suggest.value && suggest.value.id === r.credentialId ? suggest.value.name : ''
    if (r.credentialId) void mcpApi.opsCredentialCounts(entry.value?.id ?? '', r.credentialId, undefined, undefined, replacement.value?.serviceId).then((got) => { if (got.item && bindingId.value === r.bindingId) pickedName.value = got.item.name }).catch(() => {})
    vaultOpen.value = false
    toast(t('ops.add.vaultSaved', vaultParams()))
  } else if (vaultStage.value === 'server' && r.publicKey) {
    serverKey.value = r.publicKey
    vaultOpen.value = false
    toast(t('ops.add.vaultSaved', vaultParams()))
  } else if (r.outcome === 'declined') vaultOpen.value = false
}

// 提交后被告知有变化：重取这一项换上；要填的栏目没变，已填的留着（VaultFields 按栏目自己清）。没读到就先留着手里这份。
async function onSubmitError(err: unknown) {
  toastError(opsErrorText(err, name.value))
  if (!(err instanceof OpsApiError) || err.code !== 'plugin_preview_stale') return
  const seq = entrySeq
  const got = await opsApi.service(chosenId.value).catch(() => null)
  if (got && seq === entrySeq) entry.value = got
}

// 启用失败的几种：绑定已失效 / 待接入已过期要重新选；网络、超时、服务暂时不可用可以原样再点一次；其它按码说话。
const BINDING_GONE = ['mcp_credential_gone', 'mcp_credential_not_found', 'mcp_binding_invalid', 'mcp_binding_required', 'mcp_binding_expired', 'mcp_input_invalid']
function onActivateError(err: unknown) {
  const code = err instanceof OpsApiError ? err.code : ''
  if (code === 'mcp_service_not_found') {
    // 待接入的连接超过一小时被清理了：从头再来（下次打开框时重新建）。
    begun.value = null
    bindingId.value = ''
    serverKey.value = ''
    pickedName.value = ''
    toastError(t('ops.add.err.expired'))
    void loadCounts()
  } else if (BINDING_GONE.includes(code)) {
    bindingId.value = ''
    serverKey.value = ''
    pickedName.value = ''
    toastError(t('ops.add.err.bindingGone'))
    void loadCounts()
  } else if (err instanceof OpsApiError && (code === 'network' || err.status >= 500 || code === 'mcp_vault_unreachable')) toastError(t('ops.add.err.retryConnect'))
  else toastError(opsErrorText(err))
}

async function connect() {
  const e = entry.value
  if (!e || !ready.value || busy.value) return
  busy.value = true
  try {
    if (useVault.value) {
      if (!begun.value) return
      // 已启用过（只差存权限）就不再启用，只重试存权限。
      if (!connection.value) {
        try {
          connection.value = await opsApi.activate(begun.value.serviceId, { keytailBindingId: bindingId.value, ...(serverKey.value ? { serverPublicKey: serverKey.value } : {}), ...(replacement.value ? { replaceCredential: true } : {}) })
        } catch (err) {
          onActivateError(err)
          return
        }
      }
      // 打开保管应用之后又改了权限：启用后补一次，保证落库的是最后选的那份。
      if (beganPolicy.value && beganPolicy.value !== JSON.stringify(policy.value)) {
        try {
          connection.value = await opsApi.setPolicy(connection.value.serviceId, policy.value)
          beganPolicy.value = JSON.stringify(policy.value)
        } catch {
          policyUnsaved.value = true
          toastError(t('ops.add.err.policyUnsaved'))
          return
        }
      }
      policyUnsaved.value = false
    } else {
      connection.value = await opsApi.connect({ catalogId: e.id, ...scopeInput(), fields: entered.value?.value().fields ?? {}, writeMode: legacyWriteMode(), policy: policy.value, ...(egress.value ? { egressMachineId: egress.value } : {}), idempotencyKey: newKey() })
    }
    entered.value?.clear()
    await runTest()
  } catch (err) {
    await onSubmitError(err)
  } finally {
    busy.value = false
  }
}
async function runTest() {
  const c = connection.value
  if (!c || step.value === 3 && test.value === 'testing') return
  step.value = 3
  test.value = 'testing'
  try {
    const got = await opsApi.test(c.serviceId)
    connection.value = got
    const issue = opsConnectionIssue(got.health, got.healthCode)
    switch (issue) {
      case 'ok':
      case 'partial':
      case 'credential_expiring':
      case 'balance_low':
        test.value = 'ok'
        break
      case 'auth_failed':
      case 'credentialUnusable':
      case 'needsYou':
      case 'vaultUnreachable':
      case 'egressOffline':
        test.value = issue
        break
      default:
        test.value = 'noResponse'
    }
  } catch (err) {
    const code = err instanceof OpsApiError ? err.code : ''
    if (code === 'mcp_credential_gone' || code === 'mcp_binding_expired') test.value = 'auth_failed'
    else if (code === 'ops_credential_unusable') test.value = 'credentialUnusable'
    else if (code === 'ops_needs_you' || code === 'ops_needs_presence') test.value = 'needsYou'
    else if (code === 'mcp_vault_unreachable') test.value = 'vaultUnreachable'
    else test.value = 'noResponse'
  }
}
function replaceCredential() {
  const current = connection.value
  if (!current) return
  if (current.scope && current.scope !== 'user') {
    emit('settings', current.serviceId)
    emit('close')
    return
  }
  replacement.value = current
  connection.value = null
  bindingId.value = ''
  serverKey.value = ''
  pickedName.value = ''
  suggest.value = null
  step.value = 2
  void loadCounts()
}
function chooseEgress() {
  if (!connection.value) return
  emit('settings', connection.value.serviceId, 'egress')
  emit('close')
}
function finish() {
  toast(t('ops.add.toast.connected', { name: connection.value?.name ?? lt(entry.value?.name) }))
  emit('connected', entry.value?.id ?? '')
  emit('close')
}
const name = computed(() => lt(entry.value?.name ?? listed.value.find((e) => e.id === chosenId.value)?.name) || (replacement.value?.name ?? ''))
const issueCopy: Record<Exclude<TestState, 'testing' | 'ok'>, [MessageKey, MessageKey]> = {
  auth_failed: ['ops.add.rejected', 'ops.add.rejectedNote'],
  credentialUnusable: ['ops.add.credentialUnusable', 'ops.add.credentialUnusableNote'],
  needsYou: ['ops.add.needsYou', 'ops.add.needsYouNote'],
  vaultUnreachable: ['ops.add.vaultUnreachable', 'ops.add.vaultUnreachableNote'],
  egressOffline: ['ops.add.unreachable', 'ops.add.egressOfflineNote'],
  noResponse: ['ops.add.unreachable', 'ops.add.noResponseNote'],
}
const issueParams = computed(() => ({ ...vaultParams(), name: name.value, machine: connection.value?.egress?.machineName ?? '' }))
function goToVault() {
  window.open(ecoProductUrl('keytail'), '_blank', 'noopener')
}
</script>

<template>
  <Teleport to="body">
    <div class="acd-mask" data-testid="ops-add-dialog" @click.self="!busy && closeDialog()">
      <div class="acd" role="dialog" aria-modal="true" :aria-label="t('ops.add')">
        <header class="acd-h">
          <button v-if="step === 2 && !replacement && !connection" type="button" class="acd-x" :aria-label="t('ops.add.back')" data-testid="ops-add-back" :disabled="busy" @click="backToList">‹</button>
          <h2>{{ step === 1 || !name ? t('ops.add') : t('ops.add.connect', { name }) }}</h2>
          <span class="acd-steps">{{ step }} / 3</span>
          <button type="button" class="acd-x" :aria-label="t('ops.add.close')" :disabled="busy" @click="closeDialog">×</button>
        </header>

        <div class="acd-body">
          <!-- 1 选服务 -->
          <template v-if="step === 1">
            <div v-if="listState !== 'ok'" class="acd-test" data-testid="ops-add-list" :data-state="listState">
              <template v-if="listState === 'loading'"><span class="acd-spin"></span><p>{{ t('ops.add.reading') }}</p></template>
              <template v-else>
                <p>{{ t('ops.add.readFailed') }}</p>
                <button type="button" class="acd-btn" data-testid="ops-add-list-retry" @click="loadList(true)">{{ t('ops.add.retry') }}</button>
              </template>
            </div>
            <div v-else-if="!listed.length" class="acd-test" data-testid="ops-add-none"><p>{{ t('ops.add.none') }}</p></div>
            <div v-else class="acd-grid">
              <button v-for="e in listed" :key="e.id" type="button" class="acd-cat" data-testid="ops-cat-option" @click="choose(e)">
                <b>{{ lt(e.name) }}</b><span>{{ lt(e.blurb) }}</span>
                <small>{{ e.source ? t(`ops.add.source.${e.source}`) : '' }}</small>
              </button>
            </div>
          </template>

          <!-- 2 凭据与权限 -->
          <div v-else-if="step === 2 && entry" class="acd-form">
            <section v-if="showScope">
              <h3>{{ t('ops.add.who') }}</h3>
              <KSelect v-model="scopeIdx" :options="scopeChoices" :label="t('ops.add.who')" />
              <p class="acd-note">{{ t('ops.add.whoNote') }}</p>
            </section>
            <section>
              <h3>{{ t('ops.add.credential') }}</h3>
              <p v-if="lt(entry.help)" class="acd-note">{{ lt(entry.help) }}</p>
              <template v-if="useVault">
                <p class="acd-note">{{ t('ops.add.credVault', { fields: opsList(entry.fields.map((f) => lt(f.label))), ...vaultParams() }) }}</p>
                <div class="acd-credrow" data-testid="ops-add-cred" :data-state="credState">
                  <div class="acd-credtxt">
                    <template v-if="credHead"><b>{{ credHead }}</b><span v-if="credLine">{{ credLine }}</span></template>
                    <span v-else>{{ credLineParts[0] }}<span class="acd-keep">{{ credLineParts[1] }}</span></span>
                  </div>
                  <div v-if="credPrimary" class="acd-credbtns">
                    <button v-if="credState === 'failed'" type="button" class="acd-btn sm" data-testid="ops-add-cred-retry" :disabled="busy" @click="loadCounts">{{ t('ops.add.credRow.retry') }}</button>
                    <button type="button" class="acd-btn sm" :class="{ pri: credPrimary.pri }" data-testid="ops-add-vault" :disabled="busy" @click="openVault(credPrimary.stage)">{{ credPrimary.label }}</button>
                    <button v-if="credState === 'pickedServer'" type="button" class="acd-btn sm" data-testid="ops-add-vault-again" :disabled="busy" @click="openVault('bind')">{{ t('ops.add.credRow.btnAgain') }}</button>
                  </div>
                </div>
              </template>
              <VaultBlock v-else :title="t('vault.nav')" :sub="t('vault.block.sub')" :note="t('ops.add.vaultWhen')">
                <VaultFields :key="entry.id" ref="entered" :fields="entry.fields" :dated="false" :disabled="busy" @submit="connect" />
              </VaultBlock>
            </section>
            <section v-if="!replacement">
              <h3>{{ t('ops.add.allow') }}</h3>
              <OpsTierPicker v-model="policy" :tools="entry.tools" />
            </section>
            <section v-if="showEgress">
              <h3>{{ t('ops.add.egress') }}</h3>
              <KSelect v-model="egress" :options="egressOptions" :label="t('ops.add.egress')" />
              <p class="acd-note">{{ t('ops.add.egressNote') }}</p>
            </section>
          </div>

          <!-- 选中的那一项还没读到 -->
          <div v-else-if="step === 2" class="acd-test" data-testid="ops-add-entry" :data-state="entryState">
            <template v-if="entryState === 'failed'">
              <p>{{ t('ops.add.readFailed') }}</p>
              <button type="button" class="acd-btn" data-testid="ops-add-entry-retry" @click="loadEntry(true)">{{ t('ops.add.retry') }}</button>
            </template>
            <template v-else><span class="acd-spin"></span><p>{{ t('ops.add.reading') }}</p></template>
          </div>

          <!-- 3 试连：结果在同一位置替换 -->
          <div v-else class="acd-test" data-testid="ops-add-test" :data-state="test">
            <template v-if="test === 'testing'"><span class="acd-spin"></span><p>{{ t('ops.add.testing', { name }) }}</p></template>
            <template v-else-if="test === 'ok'">
              <span class="acd-okmark">✓</span>
              <p><b>{{ t('ops.add.ok') }}</b></p>
              <p v-if="connection?.account" class="acd-note">{{ t('ops.add.account', { account: connection.account }) }}</p>
            </template>
            <template v-else>
              <span class="acd-errmark">!</span>
              <p><b>{{ t(issueCopy[test][0], issueParams) }}</b></p>
              <p class="acd-note">{{ t(issueCopy[test][1], issueParams) }}</p>
            </template>
          </div>
        </div>

        <footer v-if="step !== 1" class="acd-f">
          <template v-if="step === 2">
            <button type="button" class="acd-btn" @click="closeDialog">{{ t('common.cancel') }}</button>
            <button type="button" class="acd-btn pri" :disabled="!ready || busy" data-testid="ops-add-connect" @click="connect">{{ policyUnsaved ? t('ops.add.err.btnSavePolicy') : t('ops.add.go') }}</button>
          </template>
          <template v-else-if="test === 'ok'">
            <button type="button" class="acd-btn pri" data-testid="ops-add-done" @click="finish">{{ t('ops.add.done') }}</button>
          </template>
          <template v-else-if="test !== 'testing'">
            <button type="button" class="acd-btn" @click="closeDialog">{{ t('ops.add.close') }}</button>
            <button v-if="test === 'auth_failed' || test === 'credentialUnusable'" type="button" class="acd-btn pri" @click="replaceCredential">{{ t('ops.add.changeCredential') }}</button>
            <button v-else-if="test === 'egressOffline'" type="button" class="acd-btn pri" @click="chooseEgress">{{ t('ops.add.changeEgress') }}</button>
            <template v-else>
              <button v-if="test === 'needsYou'" type="button" class="acd-btn" @click="goToVault">{{ t('ops.add.goToVault', vaultParams()) }}</button>
              <button type="button" class="acd-btn pri" @click="runTest">{{ t('ops.add.retry') }}</button>
            </template>
          </template>
        </footer>
      </div>

      <!-- 密钥保管应用：选或新建凭据、本人允许一次（叠在上面的弹框；框里填的内容这个页面读不到） -->
      <div v-if="vaultOpen" class="acd-mask top" @click.self="vaultOpen = false">
        <div class="acd kt" :class="{ bind: vaultStage === 'bind' }" role="dialog" aria-modal="true" :aria-label="t(vaultTitleKey, vaultParams())" data-testid="ops-add-vault-dialog">
          <header class="acd-h">
            <button v-if="vaultStage === 'server'" type="button" class="acd-x" :aria-label="t('ops.add.back')" data-testid="ops-add-vault-back" @click="vaultStage = 'bind'">‹</button>
            <h2>{{ t(vaultTitleKey, vaultParams()) }}</h2>
            <button type="button" class="acd-x" :aria-label="t('ops.add.close')" @click="vaultOpen = false">×</button>
          </header>
          <div class="acd-body">
            <KeytailFrame
              :key="vaultStage"
              :path="embedPath"
              :accept="vaultStage === 'bind' ? ['bound'] : undefined"
              :fallback-path="framePath"
              :fallback-text="vaultStage === 'bind' ? t('ops.add.frame.fallback', vaultParams()) : ''"
              :fallback-link-text="vaultStage === 'bind' ? t('ops.add.frame.create', vaultParams()) : ''"
              :retry-label="vaultStage === 'bind' ? t('ops.add.frame.retry') : ''"
              @result="onVaultResult"
              @close="vaultOpen = false"
            />
          </div>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.acd-mask { position: fixed; inset: 0; z-index: var(--z-dialog); display: grid; place-items: center; padding: 20px 16px; background: rgba(var(--mask-rgb), .4); }
.acd-mask.top { z-index: var(--z-sheet); }
.acd { width: min(720px, 100%); height: min(620px, calc(100dvh - 40px)); display: flex; flex-direction: column; border: 1px solid var(--line); border-radius: 14px; background: var(--paper-2); color: var(--ink); box-shadow: 0 18px 40px -22px rgba(0, 0, 0, .45); }
.acd.kt { width: min(520px, 100%); height: auto; max-height: calc(100dvh - 40px); }
.acd-h { display: flex; align-items: center; gap: 8px; padding: 16px 20px 12px; border-bottom: 1px solid var(--line); }
.acd-h h2 { flex: 1; margin: 0; font-size: 17px; }
.acd-steps { font-size: 12px; color: var(--ink-faint); }
.acd-x { border: 0; background: none; font-size: 22px; line-height: 1; cursor: pointer; color: var(--ink-2); width: 28px; height: 28px; border-radius: 8px; }
.acd-x:hover { background: var(--paper-3); }
.acd-body { flex: 1; min-height: 0; overflow-y: auto; padding: 16px 20px; }
.acd-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(200px, 1fr)); gap: 10px; }
.acd-cat { display: flex; flex-direction: column; gap: 4px; text-align: left; padding: 14px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper); font: inherit; color: var(--ink); cursor: pointer; }
.acd-cat:hover:enabled { border-color: var(--azure-soft); background: var(--azure-wash); }
.acd-cat span { font-size: 13px; color: var(--ink-2); }
.acd-cat small { min-height: 1lh; font-size: 11px; color: var(--ink-faint); }
.acd-form { display: flex; flex-direction: column; gap: 18px; }
.acd-form h3 { margin: 0 0 6px; font-size: 14px; }
.acd-note { margin: 0 0 8px; font-size: 12px; color: var(--ink-faint); line-height: 1.6; }
.acd-credrow { display: flex; align-items: center; gap: 12px; height: 62px; overflow: hidden; padding: 8px 10px 8px 12px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); box-sizing: border-box; }
.acd-credtxt { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 2px; font-size: 13px; line-height: 1.5; }
.acd-credtxt b { font-weight: 600; color: var(--teal-ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.acd-credtxt > span { font-size: 12px; color: var(--ink-2); overflow: hidden; display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; text-wrap: pretty; }
.acd-credtxt b + span { -webkit-line-clamp: 1; }
.acd-keep { white-space: nowrap; }
.acd-btn.sm { min-height: 28px; padding: 2px 12px; flex: none; }
.acd-credbtns { display: flex; align-items: center; gap: 8px; flex: none; }
/* 选择凭据那一步：弹框里只有框这一个滚动区域，外层不再出滚动条。 */
.acd.kt.bind .acd-body { overflow: hidden; }
.acd-test { height: 100%; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 4px; text-align: center; }
.acd-test p { margin: 0; }
.acd-okmark, .acd-errmark { width: 44px; height: 44px; border-radius: 50%; display: grid; place-items: center; font-size: 22px; margin-bottom: 8px; background: var(--teal-wash); color: var(--teal-ink); }
.acd-errmark { background: var(--verm-wash); color: var(--verm-ink); font-weight: 700; }
.acd-spin { width: 28px; height: 28px; border-radius: 50%; border: 3px solid var(--line); border-top-color: var(--azure); animation: acd-r 1s linear infinite; margin-bottom: 8px; }
@keyframes acd-r { to { transform: rotate(360deg); } }
.acd-f { display: flex; justify-content: flex-end; box-sizing: border-box; min-height: 61px; gap: 8px; padding: 12px 20px 16px; border-top: 1px solid var(--line); }
.acd-btn { font: inherit; font-size: 13px; min-height: 32px; padding: 4px 14px; border-radius: 8px; border: 1px solid var(--line); background: var(--paper-2); color: var(--ink); cursor: pointer; }
.acd-btn.pri { background: var(--btn-primary-bg); color: var(--btn-primary-ink); border-color: var(--btn-primary-line); }
.acd-btn:disabled { opacity: .5; cursor: default; }
@media (max-width: 680px) {
  .acd-mask { padding: 0; place-items: end stretch; }
  .acd { width: 100%; height: 92dvh; border-radius: 18px 18px 0 0; }
}
/* 横屏手机等矮视口：保管应用那一层弹框收紧外沿、标题和内边距，框里的底部按钮完整露出。 */
@media (max-height: 440px) {
  .acd-mask.top { padding-top: 8px; padding-bottom: 8px; }
  .acd.kt { max-height: calc(100dvh - 16px); }
  .acd.kt .acd-h { padding: 8px 16px 6px; }
  .acd.kt .acd-body { padding: 8px 16px; }
}
</style>
