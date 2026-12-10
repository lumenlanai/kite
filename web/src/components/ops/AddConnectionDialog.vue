<script setup lang="ts">
// 「添加服务」弹框：一个弹框走完 选服务 → 凭据与权限 → 试连。
// 云版的凭据只在密钥保管应用里选或新建（叠在上面的嵌入框，页面读不到框里填的内容）：先不带凭据建一条「待绑定」的连接拿到服务号，
// 再在框里建绑定（云服务器类紧接着准备一份登录密钥对），最后启用；弹框取消就把没启用的连接删掉。个人版 / 团队版直接填字段、由云鸢封存。
// 试连结果在固定高度的结果位里替换，弹框尺寸不变；结果另走浮层。
// 「允许智能体做什么」用 OpsTierPicker（与运维页的「权限」同一个选择组件）；凭据一行有三态（还没有 / 有可选的 / 已选好），三态等高，其下各节位置不动。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { t, tn, type MessageKey } from '../../i18n'
import { toast, toastError } from '../../composables/useToast'
import { mcpApi } from '../../api/mcpServicesApi'
import type { MCPCredentialChoice, MCPEgressMachine } from '../../api/mcpServices'
import { OpsApiError, opsApi, opsErrorText, type OpsBegun } from '../../api/ops'
import { useWebCapsStore } from '../../stores/webCaps'
import { newKey } from '../../util/idempotencyKey'
import { lt, opsList, vaultParams } from '../../util/opsFormat'
import type { OpsCatalogEntry, OpsConnection, OpsPolicy } from '../../wire/events'
import type { ScopeOption } from '../mcp/McpServiceDialog.vue'
import KeytailFrame from '../keytail/KeytailFrame.vue'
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
const vaultCreds = ref<MCPCredentialChoice[]>([])
const begun = ref<OpsBegun | null>(null)
const vaultStage = ref<'bind' | 'server'>('bind')
const vaultOpen = ref(false)
const busy = ref(false)
type TestState = 'testing' | 'ok' | 'auth_failed' | 'unreachable'
const test = ref<TestState>('testing')
const connection = ref<OpsConnection | null>(null)
const failure = ref('')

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
const embedPath = computed(() => {
  const b = begun.value
  if (vaultStage.value === 'server') return `/embed/server/new?${new URLSearchParams({ target: b?.serverTargetId ?? '', mode: 'create' })}`
  return `/embed/mcp/bind?${new URLSearchParams({ service: entry.value?.id ?? '', type: credentialType.value, targetId: b?.serviceId ?? '' })}`
})
const vaultTitleKey = computed<MessageKey>(() => (vaultStage.value === 'server' ? 'ops.add.vaultServerTitle' : 'ops.add.vaultTitle'))
// 凭据一行的三态：picked（已选好并允许）/ pick（保管应用里已有凭据，选一份）/ none（还没有，直接新建）。
const credPicked = computed(() => !!bindingId.value && (!entry.value?.cloudServers || !!serverKey.value))
const credState = computed<'none' | 'pick' | 'picked'>(() => (credPicked.value ? 'picked' : vaultCreds.value.length ? 'pick' : 'none'))
async function loadVaultCreds() {
  try {
    vaultCreds.value = await mcpApi.credentials()
  } catch {
    vaultCreds.value = []
  }
}

onMounted(() => {
  window.addEventListener('keydown', onKey)
  if (caps.mcpMachineEgress) void mcpApi.egressMachines().then((m) => { machines.value = m }).catch(() => {})
  if (caps.mcpCredentialVault) void loadVaultCreds()
})
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
function onKey(e: KeyboardEvent) {
  if (e.key !== 'Escape' || busy.value) return
  if (vaultOpen.value) vaultOpen.value = false
  else closeDialog()
}
// 关弹框：还没启用的「待绑定」连接顺手删掉（尽力而为，删不掉的服务端过一小时自己清）。
function closeDialog() {
  const b = begun.value
  if (b && !connection.value) void opsApi.discard(b.serviceId).catch(() => {})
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
// 打开保管应用：先建「待绑定」的连接（服务号要给保管应用建绑定用）。
async function openVault() {
  const e = entry.value
  if (!e || busy.value) return
  busy.value = true
  try {
    if (!begun.value) {
      begun.value = await opsApi.begin({ catalogId: e.id, ...scopeInput(), writeMode: legacyWriteMode(), policy: policy.value, ...(egress.value ? { egressMachineId: egress.value } : {}), idempotencyKey: newKey() })
      beganPolicy.value = JSON.stringify(policy.value)
    }
    vaultStage.value = bindingId.value && e.cloudServers && !serverKey.value ? 'server' : 'bind'
    vaultOpen.value = true
  } catch (err) {
    toastError(opsErrorText(err))
  } finally {
    busy.value = false
  }
}
function onVaultResult(r: { outcome: string; bindingId?: string; credentialId?: string; publicKey?: string }) {
  if (vaultStage.value === 'bind' && r.bindingId) {
    bindingId.value = r.bindingId
    // 只拿得到凭据的名字（拿不到值）：在刚拉的清单里按编号找，找不到就用服务名。
    pickedName.value = vaultCreds.value.find((c) => c.ref === r.credentialId)?.title ?? ''
    void loadVaultCreds().then(() => { pickedName.value = vaultCreds.value.find((c) => c.ref === r.credentialId)?.title ?? pickedName.value })
    // 云服务器类：紧接着在同一个框里准备登录密钥对；其它服务到这里就绑好了。
    if (entry.value?.cloudServers) vaultStage.value = 'server'
    else {
      vaultOpen.value = false
      toast(t('ops.add.vaultSaved', vaultParams()))
    }
  } else if (vaultStage.value === 'server' && r.publicKey) {
    serverKey.value = r.publicKey
    vaultOpen.value = false
    toast(t('ops.add.vaultSaved', vaultParams()))
  } else if (r.outcome === 'declined') vaultOpen.value = false
}

async function connect() {
  const e = entry.value
  if (!e || !ready.value || busy.value) return
  busy.value = true
  try {
    let conn: OpsConnection
    if (useVault.value) {
      if (!begun.value) return
      conn = await opsApi.activate(begun.value.serviceId, { keytailBindingId: bindingId.value, ...(serverKey.value ? { serverPublicKey: serverKey.value } : {}) })
      // 打开保管应用之后又改了权限：启用后补一次，保证落库的是最后选的那份。
      if (beganPolicy.value && beganPolicy.value !== JSON.stringify(policy.value)) conn = await opsApi.setPolicy(conn.serviceId, policy.value)
    } else {
      conn = await opsApi.connect({ catalogId: e.id, ...scopeInput(), fields: fields.value, writeMode: legacyWriteMode(), policy: policy.value, ...(egress.value ? { egressMachineId: egress.value } : {}), idempotencyKey: newKey() })
    }
    connection.value = conn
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
                    <template v-if="credState === 'picked'"><b>{{ t('ops.add.credRow.picked', { name: pickedName || name }) }}</b><span>{{ t('ops.add.credRow.pickedNote', vaultParams()) }}</span></template>
                    <span v-else-if="credState === 'pick'">{{ tn('ops.add.credRow.pick', vaultCreds.length, { ...vaultParams(), vendor: name }) }}</span>
                    <span v-else>{{ t('ops.add.credRow.none', vaultParams()) }}</span>
                  </div>
                  <button type="button" class="acd-btn sm" :class="{ pri: credState !== 'picked' }" data-testid="ops-add-vault" :disabled="busy" @click="openVault">{{ credState === 'picked' ? t('ops.add.credRow.btnAgain') : t(credState === 'pick' ? 'ops.add.credRow.btnPick' : 'ops.add.credRow.btnNone', vaultParams()) }}</button>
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
            <button type="button" class="acd-btn pri" :disabled="!ready || busy" data-testid="ops-add-connect" @click="connect">{{ t('ops.add.go') }}</button>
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
        <div class="acd kt" role="dialog" aria-modal="true" :aria-label="t(vaultTitleKey, vaultParams())" data-testid="ops-add-vault-dialog">
          <header class="acd-h"><h2>{{ t(vaultTitleKey, vaultParams()) }}</h2><button type="button" class="acd-x" :aria-label="t('ops.add.close')" @click="vaultOpen = false">×</button></header>
          <div class="acd-body"><KeytailFrame :key="vaultStage" :path="embedPath" @result="onVaultResult" @close="vaultOpen = false" /></div>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.acd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: grid; place-items: center; padding: 20px 16px; background: rgba(var(--mask-rgb), .4); }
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
.acd-credtxt span { font-size: 12px; color: var(--ink-2); overflow: hidden; display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; }
.acd-btn.sm { min-height: 28px; padding: 2px 12px; flex: none; }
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
