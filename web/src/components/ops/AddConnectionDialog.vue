<script setup lang="ts">
// 「添加服务」弹框：一个弹框走完 选服务 → 凭据与权限 → 试连。
// 云版的凭据只在密钥保管应用里选或新建（叠在上面的嵌入框，页面读不到框里填的内容）：先不带凭据建一条「待绑定」的连接拿到服务号，
// 再在框里选一份已有的（没有就新建）并由本人点「允许」建绑定（云服务器类紧接着准备一份登录密钥对），最后启用；弹框取消就把没启用的连接删掉。
// 个人版 / 团队版直接填字段、由云鸢封存。
// 试连结果在固定高度的结果位里替换，弹框尺寸不变；结果另走浮层。
// 「允许智能体做什么」用 OpsTierPicker（与运维页的「权限」同一个选择组件）；凭据一行的各种状态等高（62px），其下各节位置不动。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { t, tn, type MessageKey } from '../../i18n'
import { toast, toastError } from '../../composables/useToast'
import { mcpApi } from '../../api/mcpServicesApi'
import type { MCPEgressMachine } from '../../api/mcpServices'
import { OpsApiError, opsApi, opsErrorText, type OpsBegun } from '../../api/ops'
import { useWebCapsStore } from '../../stores/webCaps'
import { newKey } from '../../util/idempotencyKey'
import { lt, opsList, vaultParams } from '../../util/opsFormat'
import type { OpsCatalogEntry, OpsConnection, OpsPolicy } from '../../wire/events'
import type { ScopeOption } from '../mcp/McpServiceDialog.vue'
import KeytailFrame from '../keytail/KeytailFrame.vue'
import { FRAME_CAP_OPS_CHOOSE } from '../keytail/frameProtocol'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import { OPS_DEFAULT_POLICY } from './opsEntry'
import OpsTierPicker from './OpsTierPicker.vue'

const props = defineProps<{ preset?: string; catalog: OpsCatalogEntry[]; scopeOptions?: ScopeOption[] }>()
const emit = defineEmits<{ close: []; connected: [catalogId: string] }>()

const caps = useWebCapsStore()
const step = ref<1 | 2 | 3>(props.preset ? 2 : 1)
const entry = ref<OpsCatalogEntry | undefined>(props.catalog.find((e) => e.id === props.preset))
const scopeIdx = ref('0')
const policy = ref<OpsPolicy>(OPS_DEFAULT_POLICY())
// 兼容旧服务端：它只认写入方式（直接 / 先问），「不允许」按先问交给它；新服务端以 policy 为准。
const legacyWriteMode = () => (policy.value.write === 'direct' ? 'direct' : 'ask')
const beganPolicy = ref('')
const egress = ref('')
const machines = ref<MCPEgressMachine[]>([])
const fields = ref<Record<string, string>>({})
const bindingId = ref('')
const serverKey = ref('')
const pickedName = ref('')
const begun = ref<OpsBegun | null>(null)
const vaultStage = ref<'bind' | 'server'>('bind')
const vaultOpen = ref(false)
const busy = ref(false)
type TestState = 'testing' | 'ok' | 'auth_failed' | 'unreachable'
const test = ref<TestState>('testing')
const connection = ref<OpsConnection | null>(null)
const failure = ref('')
// 已启用、但权限一档没存上：连接按默认权限保持连着，主按钮换成「再保存一次」（只重试存权限）。
const policyUnsaved = ref(false)

const useVault = computed(() => caps.mcpCredentialVault)
const showScope = computed(() => (props.scopeOptions?.length ?? 0) > 1)
const showEgress = computed(() => caps.mcpMachineEgress)
const ready = computed(() => {
  const e = entry.value
  if (!e) return false
  return useVault.value ? !!bindingId.value && (!e.cloudServers || !!serverKey.value) : e.fields.every((f) => !!fields.value[f.key]?.trim())
})
// 凭据类型：单个令牌是 api_token，访问密钥对（两个字段）是 access_key（密钥保管应用的嵌入页按它出表单）。
const credentialType = computed(() => ((entry.value?.fields.length ?? 0) > 1 ? 'access_key' : 'api_token'))
// 嵌入页地址：查询串里只有服务与类型；能力标记放在 # 片段里（片段不发给服务器，也不进访问日志）。
const embedPath = computed(() => {
  const b = begun.value
  if (vaultStage.value === 'server') return `/embed/server/new?${new URLSearchParams({ target: b?.serverTargetId ?? '', mode: 'create' })}`
  const query = new URLSearchParams({ service: entry.value?.id ?? '', type: credentialType.value, targetId: b?.serviceId ?? '', name: lt(entry.value?.name).slice(0, 64) })
  const hash = new URLSearchParams({ cap: FRAME_CAP_OPS_CHOOSE })
  return `/embed/mcp/bind?${query}#${hash}`
})
// 框打不开时的退路：去保管应用新建（带上类型与服务，保管应用的工作台会弹出预填好的新建框）。
const framePath = computed(() => (vaultStage.value === 'bind' ? `/?${new URLSearchParams({ new: credentialType.value, service: entry.value?.id ?? '' })}` : '/'))
const vaultTitleKey = computed<MessageKey>(() => (vaultStage.value === 'server' ? 'ops.add.vaultServerTitle' : 'ops.add.vaultTitle'))

// 凭据一行的状态（行高固定 62，各状态等高）。
type CredState = 'generic' | 'picked' | 'pickedServer' | 'connected'
const credState = computed<CredState>(() => {
  if (connection.value) return 'connected'
  if (bindingId.value) return entry.value?.cloudServers && !serverKey.value ? 'pickedServer' : 'picked'
  return 'generic'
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
    default: return t('ops.add.credRow.generic', vault)
  }
})
// 主按钮的文字与去向：从「继续」进云服务器那一步，其余都进选择那一步。
const credPrimary = computed<{ label: string; stage: 'bind' | 'server'; pri: boolean } | null>(() => {
  const vault = vaultParams()
  switch (credState.value) {
    case 'connected': return null
    case 'picked': return { label: t('ops.add.credRow.btnAgain'), stage: 'bind', pri: false }
    case 'pickedServer': return { label: t('ops.add.credRow.btnContinue'), stage: 'server', pri: true }
    default: return { label: t('ops.add.credRow.btnPick', vault), stage: 'bind', pri: true }
  }
})

onMounted(() => {
  window.addEventListener('keydown', onKey)
  if (caps.mcpMachineEgress) void mcpApi.egressMachines().then((m) => { machines.value = m }).catch(() => {})
})
onBeforeUnmount(() => {
  window.removeEventListener('keydown', onKey)
})
function onKey(e: KeyboardEvent) {
  if (e.key !== 'Escape' || busy.value) return
  if (vaultOpen.value) vaultOpen.value = false
  else closeDialog()
}
// 关弹框：还没启用的「待绑定」连接顺手删掉（尽力而为，删不掉的服务端过一小时自己清）；已启用、只差存权限的，告诉页面刷新。
function closeDialog() {
  const b = begun.value
  if (b && !connection.value) void opsApi.discard(b.serviceId).catch(() => {})
  if (connection.value && step.value === 2) emit('connected', entry.value?.id ?? '')
  emit('close')
}

function choose(e: OpsCatalogEntry) {
  entry.value = e
  fields.value = {}
  bindingId.value = ''
  serverKey.value = ''
  pickedName.value = ''
  policy.value = OPS_DEFAULT_POLICY()
  discardBegun()
  step.value = 2
}

const scopeChoices = computed<KOption[]>(() => (props.scopeOptions ?? []).map((o, i) => ({ value: String(i), label: o.label })))
const egressOptions = computed<KOption[]>(() => [{ value: '', label: t('ops.add.egress.kite') }, ...machines.value.map((m) => ({ value: m.id, label: m.name }))])

function discardBegun() {
  const b = begun.value
  begun.value = null
  if (b) void opsApi.discard(b.serviceId).catch(() => {})
}
const scopeInput = () => {
  const sc = props.scopeOptions?.[Number(scopeIdx.value)]
  return { scope: sc?.scope === 'team' || sc?.scope === 'org' ? sc.scope : 'user', ...(sc?.scopeId ? { scopeId: sc.scopeId } : {}) } as const
}
// 打开保管应用：先建「待绑定」的连接（服务号要给保管应用建绑定用）。stage 指定进选择那一步还是云服务器登录密钥那一步。
async function openVault(stage?: 'bind' | 'server') {
  const e = entry.value
  if (!e || busy.value) return
  busy.value = true
  try {
    if (!begun.value) {
      begun.value = await opsApi.begin({ catalogId: e.id, ...scopeInput(), writeMode: legacyWriteMode(), policy: policy.value, ...(egress.value ? { egressMachineId: egress.value } : {}), idempotencyKey: newKey() })
      beganPolicy.value = JSON.stringify(policy.value)
    }
    vaultStage.value = stage ?? (bindingId.value && e.cloudServers && !serverKey.value ? 'server' : 'bind')
    vaultOpen.value = true
  } catch (err) {
    toastError(opsErrorText(err))
  } finally {
    busy.value = false
  }
}
// 框里选好并允许了一份凭据（bound）：框只交回绑定编号，不交回名称；云服务器类要再准备一份登录密钥对，其它服务到这里就绑好了。
function onVaultResult(r: { outcome: string; bindingId?: string; credentialId?: string; publicKey?: string }) {
  if (vaultStage.value === 'bind' && r.outcome === 'bound' && r.bindingId) {
    bindingId.value = r.bindingId
    serverKey.value = '' // 换了一份凭据：之前准备的登录密钥不再对应
    pickedName.value = ''
    vaultOpen.value = false
    toast(t('ops.add.vaultSaved', vaultParams()))
  } else if (vaultStage.value === 'server' && r.publicKey) {
    serverKey.value = r.publicKey
    vaultOpen.value = false
    toast(t('ops.add.vaultSaved', vaultParams()))
  } else if (r.outcome === 'declined') vaultOpen.value = false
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
  } else if (BINDING_GONE.includes(code)) {
    bindingId.value = ''
    serverKey.value = ''
    pickedName.value = ''
    toastError(t('ops.add.err.bindingGone'))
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
          connection.value = await opsApi.activate(begun.value.serviceId, { keytailBindingId: bindingId.value, ...(serverKey.value ? { serverPublicKey: serverKey.value } : {}) })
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
      connection.value = await opsApi.connect({ catalogId: e.id, ...scopeInput(), fields: fields.value, writeMode: legacyWriteMode(), policy: policy.value, ...(egress.value ? { egressMachineId: egress.value } : {}), idempotencyKey: newKey() })
    }
    fields.value = {}
    step.value = 3
    await runTest()
  } catch (err) {
    toastError(opsErrorText(err))
  } finally {
    busy.value = false
  }
}
async function runTest() {
  const c = connection.value
  if (!c) return
  step.value = 3
  test.value = 'testing'
  failure.value = ''
  try {
    const got = await opsApi.test(c.serviceId)
    connection.value = got
    test.value = got.health === 'auth_failed' ? 'auth_failed' : got.health === 'unreachable' || got.health === 'needs_you' ? 'unreachable' : 'ok'
  } catch (err) {
    test.value = err instanceof OpsApiError && err.code === 'mcp_credential_gone' ? 'auth_failed' : 'unreachable'
    failure.value = opsErrorText(err)
  }
}
function finish() {
  toast(t('ops.add.toast.connected', { name: connection.value?.name ?? lt(entry.value?.name) }))
  emit('connected', entry.value?.id ?? '')
  emit('close')
}
const name = computed(() => lt(entry.value?.name))
</script>

<template>
  <Teleport to="body">
    <div class="acd-mask" data-testid="ops-add-dialog" @click.self="!busy && closeDialog()">
      <div class="acd" role="dialog" aria-modal="true" :aria-label="t('ops.add')">
        <header class="acd-h">
          <button v-if="step === 2 && !preset" type="button" class="acd-x" :aria-label="t('ops.add.back')" @click="step = 1">‹</button>
          <h2>{{ step === 1 ? t('ops.add') : t('ops.add.connect', { name }) }}</h2>
          <span class="acd-steps">{{ step }} / 3</span>
          <button type="button" class="acd-x" :aria-label="t('ops.add.close')" :disabled="busy" @click="closeDialog">×</button>
        </header>

        <div class="acd-body">
          <!-- 1 选服务 -->
          <div v-if="step === 1" class="acd-grid">
            <button v-for="e in catalog" :key="e.id" type="button" class="acd-cat" data-testid="ops-cat-option" @click="choose(e)">
              <b>{{ lt(e.name) }}</b><span>{{ lt(e.blurb) }}</span>
              <small>{{ e.source === 'official' ? t('ops.add.source.official') : t('ops.add.source.kite') }}</small>
            </button>
          </div>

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
                    <span v-else>{{ credLine }}</span>
                  </div>
                  <div v-if="credPrimary" class="acd-credbtns">
                    <button type="button" class="acd-btn sm" :class="{ pri: credPrimary.pri }" data-testid="ops-add-vault" :disabled="busy" @click="openVault(credPrimary.stage)">{{ credPrimary.label }}</button>
                    <button v-if="credState === 'pickedServer'" type="button" class="acd-btn sm" data-testid="ops-add-vault-again" :disabled="busy" @click="openVault('bind')">{{ t('ops.add.credRow.btnAgain') }}</button>
                  </div>
                </div>
              </template>
              <template v-else>
                <p class="acd-note">{{ t('ops.add.credDirect') }}</p>
                <label v-for="f in entry.fields" :key="f.key" class="acd-field">
                  <span>{{ lt(f.label) }}</span>
                  <input v-model="fields[f.key]" class="acd-input" :type="f.secret ? 'password' : 'text'" autocomplete="new-password" spellcheck="false" :data-testid="`ops-add-field-${f.key}`" />
                </label>
              </template>
            </section>
            <section>
              <h3>{{ t('ops.add.allow') }}</h3>
              <OpsTierPicker v-model="policy" :tools="entry.tools" />
            </section>
            <section v-if="showEgress">
              <h3>{{ t('ops.add.egress') }}</h3>
              <KSelect v-model="egress" :options="egressOptions" :label="t('ops.add.egress')" />
              <p class="acd-note">{{ t('ops.add.egressNote') }}</p>
            </section>
          </div>

          <!-- 3 试连：结果在同一位置替换 -->
          <div v-else class="acd-test" data-testid="ops-add-test" :data-state="test">
            <template v-if="test === 'testing'"><span class="acd-spin"></span><p>{{ t('ops.add.testing', { name }) }}</p></template>
            <template v-else-if="test === 'ok'">
              <span class="acd-okmark">✓</span>
              <p><b>{{ t('ops.add.ok') }}</b></p>
              <p v-if="connection?.account" class="acd-note">{{ t('ops.add.account', { account: connection.account }) }}</p>
              <p class="acd-note">{{ t('ops.add.okNote') }}</p>
            </template>
            <template v-else>
              <span class="acd-errmark">!</span>
              <p><b>{{ test === 'auth_failed' ? t('ops.add.rejected', { name }) : t('ops.add.unreachable', { name }) }}</b></p>
              <p class="acd-note">{{ failure || (test === 'auth_failed' ? t('ops.add.rejectedNote') : t('ops.add.unreachableNote')) }}</p>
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
            <button type="button" class="acd-btn" @click="emit('close')">{{ t('ops.add.close') }}</button>
            <button type="button" class="acd-btn pri" @click="runTest">{{ t('ops.add.retry') }}</button>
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
.acd-cat:hover { border-color: var(--azure-soft); background: var(--azure-wash); }
.acd-cat span { font-size: 13px; color: var(--ink-2); }
.acd-cat small { font-size: 11px; color: var(--ink-faint); }
.acd-form { display: flex; flex-direction: column; gap: 18px; }
.acd-form h3 { margin: 0 0 6px; font-size: 14px; }
.acd-note { margin: 0 0 8px; font-size: 12px; color: var(--ink-faint); line-height: 1.6; }
.acd-credrow { display: flex; align-items: center; gap: 12px; height: 62px; overflow: hidden; padding: 8px 10px 8px 12px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); box-sizing: border-box; }
.acd-credtxt { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 2px; font-size: 13px; line-height: 1.5; }
.acd-credtxt b { font-weight: 600; color: var(--teal-ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.acd-credtxt span { font-size: 12px; color: var(--ink-2); overflow: hidden; display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; text-wrap: pretty; }
.acd-credtxt b + span { -webkit-line-clamp: 1; }
.acd-btn.sm { min-height: 28px; padding: 2px 12px; flex: none; }
.acd-credbtns { display: flex; align-items: center; gap: 8px; flex: none; }
/* 选择凭据那一步：弹框里只有框这一个滚动区域，外层不再出滚动条。 */
.acd.kt.bind .acd-body { overflow: hidden; }
.acd-field { display: flex; flex-direction: column; gap: 4px; margin-bottom: 8px; font-size: 13px; }
.acd-input { font: inherit; font-size: 13px; padding: 7px 10px; border-radius: 8px; border: 1px solid var(--line); background: var(--paper); color: var(--ink); }
.acd-test { height: 100%; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 4px; text-align: center; }
.acd-test p { margin: 0; }
.acd-okmark, .acd-errmark { width: 44px; height: 44px; border-radius: 50%; display: grid; place-items: center; font-size: 22px; margin-bottom: 8px; background: var(--teal-wash); color: var(--teal-ink); }
.acd-errmark { background: var(--verm-wash); color: var(--verm-ink); font-weight: 700; }
.acd-spin { width: 28px; height: 28px; border-radius: 50%; border: 3px solid var(--line); border-top-color: var(--azure); animation: acd-r 1s linear infinite; margin-bottom: 8px; }
@keyframes acd-r { to { transform: rotate(360deg); } }
.acd-f { display: flex; justify-content: flex-end; gap: 8px; padding: 12px 20px 16px; border-top: 1px solid var(--line); }
.acd-btn { font: inherit; font-size: 13px; min-height: 32px; padding: 4px 14px; border-radius: 8px; border: 1px solid var(--line); background: var(--paper-2); color: var(--ink); cursor: pointer; }
.acd-btn.pri { background: var(--btn-primary-bg); color: var(--btn-primary-ink); border-color: var(--btn-primary-line); }
.acd-btn:disabled { opacity: .5; cursor: default; }
@media (max-width: 680px) {
  .acd-mask { padding: 0; place-items: end stretch; }
  .acd { width: 100%; height: 92dvh; border-radius: 18px 18px 0 0; }
}
</style>
