<script setup lang="ts">
// 「登记服务」/「编辑服务」弹框。登记分两步：先填写并「检查」（读到登录方式与工具），再过目工具设置后「保存」。
// 编辑是同一个弹框：服务地址与登录方式登记后不能改（只读，下面写明原因），可改显示名、工具设置，OAuth 服务可补填客户端密钥。
// 错误贴在对应字段下面预留好的说明位里（出现前后弹框高度不变）并保留输入；成功关弹框，由顶部浮层告知。
// 检查没过时按情形说明：不是 MCP 服务 / 连不上 / 证书不被信任（可在「高级」粘贴服务证书）/ 登录方式不符（一键改成建议的）/ 内网地址登记层级不对（指出该换到哪一层）。
import { computed, nextTick, onMounted, reactive, ref } from 'vue'
import { locale, t } from '../../i18n'
import { toast, toastError } from '../../composables/useToast'
import { McpApiError, mcpApi, mcpErrorText, mcpLayersText } from '../../api/mcpServicesApi'
import type { MCPAuthKind, MCPCertProblem, MCPEgressMachine, MCPServiceCheck, MCPServiceInput, MCPServiceView, MCPToolAccess, MCPToolInput } from '../../api/mcpServices'
import { formatDate } from '../../util/datetime'
import { ECO_PRODUCT_CODES } from '../../api/config'
import type { SettingsFocus } from './mcpLabels'
import type { MCPSource } from '../../wire/events'
import { useWebCapsStore } from '../../stores/webCaps'
import ConfirmDialog from '../ConfirmDialog.vue'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import PhraseText from '../PhraseText.vue'

/** 团队版可选的归属（组织 / 某团队）；个人版不给。 */
export interface ScopeOption {
  scope: MCPSource
  scopeId?: string
  label: string
}

const props = defineProps<{
  mode: 'add' | 'edit'
  service?: MCPServiceView
  scopeOptions?: ScopeOption[]
  /** 从行内「修改设置」进来时是为了哪件事：打开后聚焦那一项，说明位写出原因。 */
  focus?: SettingsFocus
}>()
const emit = defineEmits<{ close: []; saved: [] }>()

const caps = useWebCapsStore()
const NAME_RE = /^[a-z][a-z0-9-]{1,15}$/
const edit = computed(() => props.mode === 'edit' && !!props.service)
const step = ref<1 | 2>(1)
const busy = ref(false)
const advanced = ref(false)
const owner = ref(0)
const form = reactive({ name: '', displayName: '', endpoint: '', kind: 'auto' as 'auto' | MCPAuthKind, tokenHeader: '', clientId: '', clientSecret: '', trustCerts: '' })
// 检查通过后的去向与待补设置；登录方式不符时服务端建议的方式；证书不被信任时服务出示的那张证书。
const checked = ref<Pick<MCPServiceCheck, 'outcome' | 'setup'>>({})
const authSuggest = ref<MCPAuthKind | ''>('')
const seenCert = ref<MCPCertProblem | null>(null)
const trustInput = ref<HTMLTextAreaElement | null>(null)
const tools = ref<MCPToolInput[]>([])
const detected = ref<MCPAuthKind>('token')
const err = reactive<Record<string, string>>({})
const firstInput = ref<HTMLInputElement | null>(null)
// 「从哪里访问」：'' = 云鸢（默认），否则是电脑号。
const egressId = ref('')
const machines = ref<MCPEgressMachine[]>([])
const extraHosts = ref<string[]>([])
const confirmingEgress = ref(false)
// 「名称」（工具名前缀）没手动改过时，按服务地址的主机名给一个建议，少填一项。
const nameTouched = ref(false)
// 跳过：服务端的保留名（与 relay 的保留名、生态产品名同一份）、没有辨识度的通用前缀、常见的二级域。
const NAME_SKIP = new Set(['kite', 'lumenlan', 'cli', 'mcp', 'ext', ...ECO_PRODUCT_CODES, 'platform', 'api', 'www', 'com', 'net', 'org', 'co', 'gov', 'edu', 'ac'])
function suggestName() {
  if (nameTouched.value || form.name.trim()) return
  let host = ''
  try { host = new URL(form.endpoint.trim()).hostname.toLowerCase() } catch { return /* 地址还不完整就不建议 */ }
  if (/^[\d.]+$/.test(host) || host.includes(':')) return // IP 地址没有可用的名字
  const labels = host.split('.')
  if (labels.length > 1) labels.pop() // 顶级域
  const pick = labels.find((l) => !NAME_SKIP.has(l) && /^[a-z][a-z0-9-]{1,15}$/.test(l))
  if (pick) form.name = pick
}

const ownerOpt = computed<ScopeOption>(() => props.scopeOptions?.[owner.value] ?? { scope: 'user', label: '' })
const personal = computed(() => (edit.value ? props.service!.source === 'user' : ownerOpt.value.scope === 'user'))
const showOwner = computed(() => !edit.value && (props.scopeOptions?.length ?? 0) > 1)
const authKindNow = computed(() => (edit.value ? props.service!.authKind : form.kind))
const accessOptions = computed<KOption[]>(() => {
  const list: MCPToolAccess[] = personal.value ? ['open', 'blocked'] : ['open', 'grant', 'blocked']
  return list.map((a) => ({ value: a, label: t(`mcp.dlg.access.${a}` as 'mcp.dlg.access.open') }))
})
const bound = computed(() => (edit.value ? props.service!.egress : undefined))
/** 个人层且部署开着经电脑访问才出现；已绑电脑的服务即使部署关了也照常显示，让本人能改回云鸢。 */
const showEgress = computed(() => personal.value && (caps.mcpMachineEgress || !!bound.value))
const stateText = (s: MCPEgressMachine['state']) => t(`mcp.dlg.egress.${s}` as 'mcp.dlg.egress.online')
const egressOptions = computed<KOption[]>(() => {
  const list: KOption[] = [{ value: '', label: t('mcp.dlg.egress.cloud') }]
  for (const m of machines.value) {
    const ok = m.state === 'online'
    list.push({ value: m.id, label: m.name, sub: stateText(m.state), disabled: !ok, ...(ok ? {} : { hint: t('mcp.err.machine_unavailable') }) })
  }
  // 当前绑的电脑已经不在可选清单里（已移除、部署关闭了经电脑访问）：以不可选的灰项列出。
  const cur = bound.value
  if (cur && !machines.value.some((m) => m.id === cur.machineId)) list.push({ value: cur.machineId, label: cur.machineName || t('mcp.d.via.gone'), sub: t(cur.state === 'removed' ? 'mcp.dlg.egress.removed' : 'mcp.dlg.egress.unavailable'), disabled: true })
  return list
})
const machineName = computed(() => egressOptions.value.find((o) => o.value === egressId.value)?.label ?? '')
const plain = computed(() => !!egressId.value && /^http:\/\//i.test(form.endpoint.trim()))
/** 打开编辑时，当前这台电脑已经走不通（移除 / 部署关了 / 在分享）：把列表行上的那句原因原样放在说明位第二行，告诉人为什么要改。 */
const egressIssue = computed(() => {
  const st = bound.value?.state
  if (!edit.value || egressChanged.value || !st || !['removed', 'deployment_off', 'shared'].includes(st)) return ''
  return t(`mcp.why.egress.${st}` as 'mcp.why.egress.removed', { machine: bound.value!.machineName })
})
const egressChanged = computed(() => edit.value && egressId.value !== (bound.value?.machineId ?? ''))
/** 本次保存后会加入目的集合的其他主机：登记检查发现的，或编辑时待本人确认的。 */
const hostsToReview = computed(() => (edit.value ? (egressChanged.value ? [] : (props.service!.egress?.pendingHosts ?? [])) : extraHosts.value))
const ownerOptions = computed<KOption[]>(() => (props.scopeOptions ?? []).map((o, i) => ({ value: String(i), label: o.label })))
/** 服务证书只对 https 且直连的地址有意义（经电脑访问不收证书）。 */
const httpsDirect = computed(() => /^https:\/\//i.test(form.endpoint.trim()) && !egressId.value)
const advancedUseful = computed(() => form.kind !== 'none' || httpsDirect.value)
/** 地址说明位：选了电脑照旧；直连且部署允许内网地址时，写明从哪里检查、哪些层能登记。 */
const endpointHint = computed(() => {
  const scopes = caps.mcpPrivateScopes
  if (egressId.value || !scopes.length) return t('mcp.dlg.endpointHint')
  return scopes.length >= 3 ? t('mcp.dlg.endpointHintRemote') : t('mcp.dlg.endpointHintPrivate', { layers: mcpLayersText(scopes) })
})
const trustNote = computed(() => {
  const c = seenCert.value
  if (err.trust) return err.trust
  if (!c || edit.value) return t(edit.value ? 'mcp.dlg.trust.change' : 'mcp.dlg.trust.hint')
  const subject = c.subject.length > 48 ? `${c.subject.slice(0, 48)}…` : c.subject
  return t('mcp.dlg.trust.seen', { subject, fp: `${c.fingerprint.split(':').slice(0, 8).join(':')}…`, date: formatDate(c.notAfter) })
})
/** 说明里的占位参数需要弹框的上下文：本人能选的归属里第一个允许登记内网地址的层。 */
function errText(e: unknown): string {
  const allowed = e instanceof McpApiError && e.allowedScopes.length ? e.allowedScopes : caps.mcpPrivateScopes
  const firstOwner = allowed.map((sc) => props.scopeOptions?.find((o) => o.scope === sc)?.label).find(Boolean)
  return mcpErrorText(e, { scopeFallback: caps.mcpPrivateScopes, firstOwner, personal: personal.value })
}
const authOptions = computed<KOption[]>(() => (['auto', 'none', 'token', 'oauth'] as const).map((k) => ({ value: k, label: t(`mcp.dlg.auth.${k}` as 'mcp.dlg.auth.none') })))

onMounted(async () => {
  const s = props.service
  if (props.mode === 'edit' && s) {
    form.name = s.name
    form.displayName = s.displayName
    form.endpoint = s.endpoint ?? ''
    tools.value = s.tools.map((x) => ({ name: x.name, access: x.access, readOnly: x.readOnly }))
    form.trustCerts = s.trustCerts ?? ''
    egressId.value = s.egress?.machineId ?? ''
  }
  if (showEgress.value) void mcpApi.egressMachines().then((m) => { machines.value = m }).catch(() => undefined)
  // 因为某件事进来：焦点直接落到那一项并滚进可视区；否则落在显示名。等上面填好的值渲染出来再找。
  await nextTick()
  const target = props.focus === 'secret' ? secretInput.value : props.focus === 'egress' ? egressWrap.value?.querySelector<HTMLElement>('button, [tabindex]') : props.focus === 'hosts' ? extraEl.value : null
  if (target) {
    target.focus({ preventScroll: true })
    target.scrollIntoView({ block: 'center' })
  } else firstInput.value?.focus()
})
const secretInput = ref<HTMLInputElement | null>(null)
const egressWrap = ref<HTMLElement | null>(null)
const extraEl = ref<HTMLElement | null>(null)
/** 进来是为了补客户端密钥：还没填时说明位写出原因；出错时让给错误。 */
const secretNote = computed(() => err.secret || (props.focus === 'secret' && !form.clientSecret ? t('mcp.why.secret') : ''))

function clearErr() {
  for (const k of Object.keys(err)) delete err[k]
  authSuggest.value = ''
  seenCert.value = null
}
/** 服务端指出的字段优先；没指出就按错误码归到最相关的字段；都不是字段问题的走浮层。 */
function fail(e: unknown) {
  const code = e instanceof McpApiError ? e.code : ''
  const field = e instanceof McpApiError ? e.field : ''
  const target = field === 'scope'
    ? (showOwner.value ? 'owner' : 'endpoint')
    : field.startsWith('auth.trustCerts') || field === 'trustCerts'
      ? 'trust'
      : field.startsWith('auth')
        ? 'auth'
        : code.startsWith('mcp_machine_') && code !== 'mcp_machine_shared_plaintext'
          ? 'egress'
          : field === 'egressMachineId'
            ? 'egress'
            : field || (code.startsWith('mcp_endpoint_') ? 'endpoint' : code === 'mcp_name_taken' ? 'name' : '')
  const known = ['name', 'displayName', 'endpoint', 'auth', 'secret', 'egress', 'owner', 'trust']
  if (!known.includes(target)) return toastError(errText(e))
  // 经电脑访问时没有证书框可粘贴：不引导去「高级」，只说证书不被信任。
  err[target] = code === 'mcp_endpoint_cert_untrusted' && !httpsDirect.value ? t('mcp.err.cert.unknown') : errText(e)
  if (!edit.value) step.value = 1
  if (e instanceof McpApiError) {
    const k = e.suggestedAuthKind
    if (e.code === 'mcp_auth_kind_unsupported' && (k === 'none' || k === 'token' || k === 'oauth')) authSuggest.value = k
    // 带证书的失败：展开「高级」、聚焦证书框，并写明服务出示的证书；没带证书（旧版服务端）只在地址说明位说一句。
    if (e.code === 'mcp_endpoint_cert_untrusted' && e.cert && httpsDirect.value && !edit.value) {
      seenCert.value = e.cert
      advanced.value = true
      void nextTick(() => trustInput.value?.focus({ preventScroll: true }))
    }
  }
}
function switchAuth() {
  if (!authSuggest.value) return
  form.kind = authSuggest.value
  delete err.auth
  authSuggest.value = ''
}

function input(confirm: boolean): MCPServiceInput {
  const auth: MCPServiceInput['auth'] = { kind: confirm ? detected.value : form.kind }
  if (form.tokenHeader.trim()) auth.tokenHeader = form.tokenHeader.trim()
  if (form.clientId.trim()) auth.oauthClientId = form.clientId.trim()
  if (form.clientSecret) auth.oauthClientSecret = form.clientSecret
  if (httpsDirect.value && form.trustCerts.trim()) auth.trustCerts = form.trustCerts.trim()
  return {
    scope: ownerOpt.value.scope,
    ...(ownerOpt.value.scopeId ? { scopeId: ownerOpt.value.scopeId } : {}),
    name: form.name.trim(),
    displayName: form.displayName.trim(),
    endpoint: form.endpoint.trim(),
    auth,
    ...(showEgress.value && egressId.value ? { egressMachineId: egressId.value } : {}),
    ...(confirm ? { confirm: true, tools: tools.value, ...(egressId.value && extraHosts.value.length ? { egressHosts: extraHosts.value } : {}) } : {}),
  }
}

/** 第二步顶部的引导：每位成员要先绑定自己的账号 / 组织层的服务检查通过后去设发布范围。有待补的设置时不给去向，沿用「还会访问…」那一段。 */
const outcomeText = computed(() => {
  const o = checked.value.outcome
  if (o === 'member_binding') return t('mcp.dlg.outcome.binding')
  return o === 'ready' && ownerOpt.value.scope === 'org' ? t('mcp.dlg.outcome.readyOrg') : ''
})
const canCheck = computed(() => !!form.name.trim() && !!form.displayName.trim() && !!form.endpoint.trim())

async function check() {
  if (busy.value || !canCheck.value) return
  clearErr()
  if (!NAME_RE.test(form.name.trim())) { err.name = t('mcp.err.invalid'); return }
  if (!/^https?:\/\/\S+$/i.test(form.endpoint.trim())) { err.endpoint = t('mcp.err.invalid'); return }
  busy.value = true
  try {
    const { check: c } = await mcpApi.check(input(false))
    detected.value = c.authKind
    checked.value = { outcome: c.outcome, setup: c.setup }
    extraHosts.value = c.extraHosts ?? []
    tools.value = c.tools.map((x) => ({ ...x, access: personal.value && x.access === 'grant' ? 'open' : x.access }))
    step.value = 2
  } catch (e) {
    fail(e)
  } finally {
    busy.value = false
  }
}

async function save(confirmed = false) {
  if (busy.value) return
  // 改了从哪里访问：绑定会解除，先让本人确认。
  if (egressChanged.value && !confirmed) { confirmingEgress.value = true; return }
  confirmingEgress.value = false
  clearErr()
  busy.value = true
  try {
    if (edit.value) {
      const s = props.service!
      await mcpApi.patch(s.id, {
        ...(form.displayName.trim() !== s.displayName ? { displayName: form.displayName.trim() } : {}),
        tools: tools.value,
        ...(form.clientSecret ? { oauthClientSecret: form.clientSecret } : {}),
        // 证书只在改了才发送（空串 = 清除）；改显示名、工具不带证书，也不会触发检查。
        ...(httpsDirect.value && form.trustCerts.trim() !== (s.trustCerts ?? '').trim() ? { trustCerts: form.trustCerts.trim() } : {}),
        ...(egressChanged.value ? { egressMachineId: egressId.value } : {}),
        ...(s.setup === 'egress_hosts_required' && egressId.value && hostsToReview.value.length ? { egressHosts: hostsToReview.value } : {}),
      })
      toast(t('mcp.toast.saved', { name: form.displayName.trim() }))
    } else {
      await mcpApi.add(input(true))
      toast(t('mcp.toast.added', { name: form.displayName.trim() }))
    }
    emit('saved')
  } catch (e) {
    fail(e)
  } finally {
    busy.value = false
  }
}

function onSubmit() {
  if (step.value === 1 && !edit.value) void check()
  else void save(false)
}
</script>

<template>
  <div class="msd-mask" data-testid="mcp-service-mask" @click.self="emit('close')" @keydown.esc="emit('close')">
    <form class="msd" :style="{ '--nl': locale === 'zh' ? 2 : 3 }" role="dialog" aria-modal="true" aria-labelledby="msd-title" :aria-busy="busy" data-testid="mcp-service-dialog" @submit.prevent="onSubmit">
      <header class="msd-head">
        <h2 id="msd-title">{{ edit ? t('mcp.dlg.editTitleOf', { name: service!.displayName }) : t('mcp.dlg.addTitle') }}</h2>
        <button type="button" class="msd-x" :aria-label="t('mcp.dlg.close')" :disabled="busy" data-testid="mcp-service-close" @click="emit('close')">✕</button>
      </header>
      <!-- 登记分两步：步骤条固定一行，换步时只换高亮，不挪位置。编辑没有步骤。 -->
      <ol v-if="!edit" class="msd-steps" data-testid="mcp-steps">
        <li :class="{ on: step === 1 }">{{ t('mcp.dlg.step1') }}</li>
        <li :class="{ on: step === 2 }">{{ t('mcp.dlg.step2') }}</li>
      </ol>

      <div class="msd-body">
        <template v-if="step === 1">
          <!-- 编辑：登记后不能改的两项收成一块只读摘要，不再摆成灰输入框。 -->
          <dl v-if="edit" class="msd-fixed" data-testid="mcp-fixed">
            <dt>{{ t('mcp.dlg.endpoint') }}</dt><dd class="msd-mono" data-testid="mcp-field-endpoint">{{ form.endpoint }}</dd>
            <dt>{{ t('mcp.dlg.auth') }}</dt><dd data-testid="mcp-field-auth">{{ t(`mcp.dlg.auth.${authKindNow}` as 'mcp.dlg.auth.none') }}</dd>
            <dd class="msd-fixed-note" data-testid="mcp-fixed-note">{{ t('mcp.dlg.fixed') }}</dd>
          </dl>
          <div v-if="showOwner" class="msd-field">
            <span class="msd-label">{{ t('mcp.dlg.owner') }}</span>
            <KSelect :model-value="String(owner)" :options="ownerOptions" :label="t('mcp.dlg.owner')" testid="mcp-field-owner" @update:model-value="owner = Number($event)" />
            <span class="msd-note msd-note-fix" :class="{ 'msd-bad': err.owner }" role="alert" data-testid="mcp-err-owner"><PhraseText :text="err.owner ?? ''" /></span>
          </div>
          <label class="msd-field">
            <span class="msd-label">{{ t('mcp.dlg.displayName') }}</span>
            <input ref="firstInput" v-model="form.displayName" class="msd-input" type="text" maxlength="255" :readonly="busy" autocomplete="off" :placeholder="t('mcp.dlg.displayNamePh')" data-testid="mcp-field-display" />
            <!-- 说明位：平时是说明，出错时换成错误（红字），高度恒定。 -->
            <span class="msd-note" :class="{ 'msd-bad': err.displayName }" role="alert" data-testid="mcp-err-displayName">{{ err.displayName || t('mcp.dlg.displayNameHint') }}</span>
          </label>
          <label v-if="!edit" class="msd-field">
            <span class="msd-label">{{ t('mcp.dlg.endpoint') }}</span>
            <input v-model="form.endpoint" class="msd-input msd-mono" type="text" :readonly="busy" spellcheck="false" autocomplete="off" placeholder="https://" data-testid="mcp-field-endpoint" @blur="suggestName" />
            <span class="msd-note msd-note-fix" :class="{ 'msd-bad': err.endpoint }" role="alert" data-testid="mcp-err-endpoint"><PhraseText :text="err.endpoint || endpointHint" /></span>
          </label>
          <label v-if="!edit" class="msd-field">
            <span class="msd-label">{{ t('mcp.dlg.name') }}</span>
            <input v-model="form.name" class="msd-input msd-mono" type="text" maxlength="16" :readonly="busy" spellcheck="false" autocomplete="off" data-testid="mcp-field-name" @input="nameTouched = true" />
            <span class="msd-note" :class="{ 'msd-bad': err.name }" role="alert" data-testid="mcp-err-name">{{ err.name || t('mcp.dlg.nameHint') }}</span>
          </label>
          <div v-if="showEgress" class="msd-field">
            <span class="msd-label">{{ t('mcp.dlg.egress') }}</span>
            <div ref="egressWrap"><KSelect :model-value="egressId" :options="egressOptions" :disabled="busy" :label="t('mcp.dlg.egress')" testid="mcp-field-egress" @update:model-value="egressId = $event as string" /></div>
            <span class="msd-note msd-note2" :class="{ 'msd-bad': err.egress }" role="alert" data-testid="mcp-err-egress">
              <template v-if="err.egress">{{ err.egress }}</template>
              <template v-else><span data-testid="mcp-egress-hint"><PhraseText :text="edit ? t('mcp.dlg.egress.change') : t('mcp.dlg.egress.hint')" /></span><span v-if="egressIssue" class="msd-warn" data-testid="mcp-egress-issue"><PhraseText :text="egressIssue" /></span><span v-else-if="plain" class="msd-warn" data-testid="mcp-egress-plain"><PhraseText :text="t('mcp.dlg.egress.plain')" /></span></template>
            </span>
          </div>
          <div v-if="!edit" class="msd-field">
            <span class="msd-label">{{ t('mcp.dlg.auth') }}</span>
            <KSelect :model-value="form.kind" :options="authOptions" :disabled="busy" :label="t('mcp.dlg.auth')" testid="mcp-field-auth" @update:model-value="form.kind = $event as typeof form.kind" />
            <!-- 登录方式不符时第二行放一个「改成…」：说明位固定两行高，有没有按钮下面的行都不动。 -->
            <span class="msd-note msd-note-fix" :class="{ 'msd-bad': err.auth }" role="alert" data-testid="mcp-err-auth"><PhraseText :text="err.auth || ''" /><button v-if="err.auth && authSuggest" type="button" class="msd-link" :disabled="busy" data-testid="mcp-auth-switch" @click="switchAuth">{{ t('mcp.dlg.auth.switchTo', { kind: t(`mcp.dlg.auth.${authSuggest}` as 'mcp.dlg.auth.none') }) }}</button></span>
          </div>
          <details v-if="!edit && advancedUseful" class="msd-adv" :open="advanced" @toggle="advanced = ($event.target as HTMLDetailsElement).open">
            <summary>{{ t('mcp.dlg.advanced') }}</summary>
            <label v-if="form.kind === 'auto' || form.kind === 'token'" class="msd-field">
              <span class="msd-label">{{ t('mcp.dlg.tokenHeader') }}</span>
              <input v-model="form.tokenHeader" class="msd-input msd-mono" type="text" spellcheck="false" autocomplete="off" data-testid="mcp-field-header" />
            </label>
            <template v-if="form.kind === 'auto' || form.kind === 'oauth'">
              <label class="msd-field">
                <span class="msd-label">{{ t('mcp.dlg.clientId') }}</span>
                <input v-model="form.clientId" class="msd-input msd-mono" type="text" spellcheck="false" autocomplete="off" data-testid="mcp-field-client-id" />
              </label>
              <label class="msd-field">
                <span class="msd-label">{{ t('mcp.dlg.clientSecret') }}</span>
                <input v-model="form.clientSecret" class="msd-input msd-mono" type="password" autocomplete="new-password" data-testid="mcp-field-client-secret" />
              </label>
            </template>
            <label v-if="httpsDirect" class="msd-field">
              <span class="msd-label">{{ t('mcp.dlg.trust') }}</span>
              <textarea ref="trustInput" v-model="form.trustCerts" class="msd-input msd-mono msd-ta" rows="4" :readonly="busy" spellcheck="false" autocomplete="off" placeholder="-----BEGIN CERTIFICATE-----" data-testid="mcp-field-trust"></textarea>
              <span class="msd-note msd-note-fix" :class="{ 'msd-bad': err.trust }" :title="seenCert?.fingerprint" role="alert" data-testid="mcp-err-trust"><PhraseText :text="trustNote" /></span>
            </label>
          </details>
          <!-- 编辑：https 直连的服务可以更换证书（服务换了证书后在这里粘贴新的）；不改就不发送。 -->
          <label v-if="edit && httpsDirect" class="msd-field">
            <span class="msd-label">{{ t('mcp.dlg.trust') }}</span>
            <textarea ref="trustInput" v-model="form.trustCerts" class="msd-input msd-mono msd-ta" rows="4" :readonly="busy" spellcheck="false" autocomplete="off" placeholder="-----BEGIN CERTIFICATE-----" data-testid="mcp-field-trust"></textarea>
            <span class="msd-note msd-note-fix" :class="{ 'msd-bad': err.trust }" role="alert" data-testid="mcp-err-trust"><PhraseText :text="trustNote" /></span>
          </label>
          <label v-if="edit && authKindNow === 'oauth'" class="msd-field">
            <span class="msd-label">{{ t('mcp.dlg.clientSecret') }}</span>
            <input ref="secretInput" v-model="form.clientSecret" class="msd-input msd-mono" type="password" autocomplete="new-password" data-testid="mcp-field-client-secret" />
            <span class="msd-note" :class="{ 'msd-bad': err.secret, 'msd-warn': !err.secret && secretNote }" role="alert" data-testid="mcp-err-secret"><PhraseText :text="secretNote" /></span>
          </label>
        </template>

        <section v-if="step === 2 || edit" class="msd-tools" data-testid="mcp-tools-review">
          <p v-if="outcomeText" class="msd-extra" data-testid="mcp-outcome"><PhraseText :text="outcomeText" /></p>
          <p v-if="hostsToReview.length" ref="extraEl" class="msd-extra" tabindex="-1" data-testid="mcp-egress-extra"><PhraseText :text="t('mcp.dlg.egress.extra', { hosts: hostsToReview.join(locale === 'zh' ? '、' : ', ') })" /></p>
          <h3 class="msd-label">{{ t('mcp.dlg.reviewTools') }}</h3>
          <p class="msd-tlead"><PhraseText :text="t(personal ? 'mcp.dlg.toolsLeadMine' : 'mcp.dlg.toolsLead')" /></p>
          <ul class="msd-tlist">
            <li v-for="x in tools" :key="x.name" class="msd-tool">
              <span class="msd-tname">{{ x.name }}</span>
              <KSelect :model-value="x.access" :options="accessOptions" :disabled="busy" :label="x.name" variant="pill" testid="mcp-tool-access" @update:model-value="x.access = $event as typeof x.access" />
              <label class="msd-ro"><input v-model="x.readOnly" type="checkbox" :disabled="busy" data-testid="mcp-tool-readonly" />{{ t('mcp.readonly') }}</label>
            </li>
          </ul>
        </section>
      </div>

      <div class="msd-acts">
        <button v-if="step === 2 && !edit" type="button" class="msd-btn" :disabled="busy" data-testid="mcp-back" @click="step = 1">{{ t('mcp.dlg.back') }}</button>
        <button type="button" class="msd-btn" :disabled="busy" data-testid="mcp-cancel" @click="emit('close')">{{ t('common.cancel') }}</button>
        <button v-if="step === 1 && !edit" type="submit" class="msd-btn primary" :disabled="busy || !canCheck" data-testid="mcp-check">{{ t(busy ? 'mcp.dlg.checking' : 'mcp.dlg.check') }}</button>
        <button v-else type="submit" class="msd-btn primary" :disabled="busy" data-testid="mcp-save">{{ t('mcp.dlg.save') }}</button>
      </div>
    </form>
    <ConfirmDialog :open="confirmingEgress" :title="t('mcp.dlg.egress')" :message="t('mcp.dlg.egress.confirm', { via: egressId ? t('mcp.dlg.egress.via.machine', { machine: machineName }) : t('mcp.dlg.egress.via.cloud') })" :confirm-label="t('mcp.dlg.save')" @confirm="save(true)" @cancel="confirmingEgress = false" />
  </div>
</template>

<style scoped>
.msd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
/* 高度固定：任何提示都走浮层或字段说明位，弹框自己的行不增不减。 */
.msd { display: flex; flex-direction: column; box-sizing: border-box; width: min(520px, 100%); height: min(640px, calc(100dvh - 40px)); padding: 22px 24px 20px; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 16px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.msd-head { flex: none; display: flex; align-items: center; gap: 10px; }
.msd-head h2 { flex: 1; min-width: 0; margin: 0; font-size: 18px; font-weight: 600; line-height: 1.35; }
.msd-x { flex: none; width: 28px; height: 28px; font: inherit; font-size: 14px; color: var(--ink-2); background: transparent; border: 0; border-radius: 8px; cursor: pointer; }
.msd-x:hover:not(:disabled) { background: var(--paper-3); }
.msd-body { flex: 1 1 auto; min-height: 0; margin-top: 12px; overflow-y: auto; overscroll-behavior: contain; }
.msd-field { display: grid; gap: 4px; margin-bottom: 8px; }
.msd-label { margin: 0; font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.msd-input { display: block; width: 100%; box-sizing: border-box; padding: 9px 12px; font: inherit; font-size: 14px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; }
.msd-input:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.msd-input[readonly] { color: var(--ink-2); }
.msd-mono { font-family: var(--mono); font-size: 13px; }
.msd-hint { font-size: 12px; line-height: 1.5; color: var(--ink-faint); overflow-wrap: anywhere; }
/* 错误说明位：始终占一行高，有没有错误布局都不变。 */
.msd-err { min-height: 18px; font-size: 12px; line-height: 18px; color: var(--vermilion); overflow-wrap: anywhere; }
.msd-plain { min-height: 18px; } /* 说明位的第二行：有没有这句话，下面的行都不动。 */
.msd-extra { margin: 0 0 8px; padding: 8px 10px; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); background: var(--paper-3); border-radius: 8px; overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.msd-adv { margin: 0 0 10px; font-size: 13px; }
.msd-adv summary { cursor: pointer; color: var(--ink-2); padding: 4px 0; }
.msd-tools { margin-top: 6px; }
.msd-tlist { list-style: none; margin: 8px 0 0; padding: 0; display: grid; gap: 8px; }
.msd-tool { display: grid; grid-template-columns: minmax(0, 1fr) auto auto; align-items: center; gap: 8px; }
.msd-tname { font-family: var(--mono); font-size: 12.5px; overflow-wrap: anywhere; }
.msd-ro { display: inline-flex; align-items: center; gap: 4px; font-size: 12.5px; color: var(--ink-2); white-space: nowrap; }
.msd-acts { flex: none; display: flex; justify-content: flex-end; gap: 10px; margin-top: 16px; }
.msd-btn { min-width: 76px; padding: 9px 16px; font: inherit; font-size: 13px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.msd-btn:disabled { opacity: .6; cursor: default; }
.msd-btn.primary { color: var(--on-accent); background: var(--azure); border-color: var(--azure); }
.msd :focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.msd .msd-input:focus-visible { outline: none; }

.msd-steps { flex: none; display: flex; gap: 16px; margin: 8px 0 0; padding: 0; list-style: none; counter-reset: st; font-size: 12.5px; line-height: 20px; color: var(--ink-faint); }
.msd-steps li { counter-increment: st; display: inline-flex; align-items: center; gap: 6px; }
.msd-steps li::before { content: counter(st); display: inline-flex; align-items: center; justify-content: center; width: 18px; height: 18px; font-size: 11px; border: 1px solid var(--line); border-radius: 50%; }
.msd-steps li.on { color: var(--ink); font-weight: 600; }
.msd-steps li.on::before { color: var(--on-accent); background: var(--azure); border-color: var(--azure); }
/* 说明位：一行高，平时灰字说明，出错时同一位置换成红字；「从哪里访问」留两行（第二行给「地址不加密」）。 */
.msd-note { display: block; min-height: 18px; font-size: 12px; line-height: 18px; color: var(--ink-faint); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.msd-note2 { min-height: 36px; }
/* 新增的说明位：固定两行高（英文三行），窄屏再多留一行；有没有错误、错误多长，字段之间的位置都不变。 */
.msd-note-fix { min-height: calc(var(--nl, 2) * 18px); }
.msd-link { display: block; padding: 0; font: inherit; color: var(--azure); text-align: left; background: none; border: 0; cursor: pointer; }
.msd-link:hover:not(:disabled) { text-decoration: underline; }
.msd-ta { min-height: 84px; resize: none; line-height: 1.5; }
.msd-bad { color: var(--vermilion); }
.msd-warn { display: block; color: var(--gold-ink); }
.msd-fixed { display: grid; grid-template-columns: auto minmax(0, 1fr); gap: 4px 12px; margin: 0 0 14px; padding: 10px 12px; font-size: 12.5px; line-height: 18px; background: var(--paper); border: 1px solid var(--line-2); border-radius: 9px; }
.msd-fixed dt { color: var(--ink-faint); }
.msd-fixed dd { margin: 0; min-width: 0; color: var(--ink-2); overflow-wrap: anywhere; }
.msd-fixed-note { grid-column: 1 / -1; color: var(--ink-faint) !important; }
.msd-tlead { margin: 2px 0 0; font-size: 12px; line-height: 18px; color: var(--ink-faint); }
@media (max-width: 640px) {
  .msd-mask { align-items: flex-end; padding: 0; }
  .msd { width: 100vw; height: min(640px, 92dvh); border-radius: 16px 16px 0 0; padding: 18px 16px calc(16px + env(safe-area-inset-bottom, 0px)); }
  .msd-note-fix { min-height: calc((var(--nl, 2) + 1) * 18px); }
  .msd-tool { grid-template-columns: minmax(0, 1fr) auto; }
  .msd-ro { grid-column: 1 / -1; }
}
</style>
