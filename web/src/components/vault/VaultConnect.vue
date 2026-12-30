<script setup lang="ts">
// 连接账号时「用哪一份密钥」：整块归保险箱，连接页只管主按钮、说明与教程、「谁会拿到」。
//   · 自带保险箱：选已存的，或在这里新填一份（点页面的主按钮才保存，对方不认就不保存）；
//   · 装了密钥保管应用：放它自己的框，选、新建、允许都在框里完成，云鸢的页面读不到框里的内容，只拿回一个编号。
//
// 属性：plugin 要连接的插件；method 填密钥的那种方式（kind 为 secret）；busy 正在保存或连接，期间不能改；
//       preselect 保管应用里要预选的那一把（编号）：给了就直接打开它的框。
// 事件：submit 在输入框里按了回车，等同点主按钮。
// 对外（ref）：
//   ready   可以点主按钮了；
//   saving  点下去会存一份新的（主按钮写「存进保险箱并连接」，否则写「用这份连接」）；
//   value() 交给 pluginsApi.connectSecret 的第三个参数；
//   fail(code) 连接没成时把错误码交进来：认得的在这里提示并回 true，其余回 false 由页面自己说。
import { computed, nextTick, ref, watch } from 'vue'
import KeytailFrame from '../keytail/KeytailFrame.vue'
import { FRAME_CAP_OPS_CHOOSE } from '../keytail/frameProtocol'
import VaultBlock from './VaultBlock.vue'
import VaultFields from './VaultFields.vue'
import VaultPicker from './VaultPicker.vue'
import { vaultApi } from '../../api/vault'
import type { ConnectSecretUse } from '../../api/plugins'
import type { PluginConnectMethod, PluginView } from '../../wire/plugins'
import type { VaultItem } from '../../wire/vault'
import { toastError } from '../../composables/useToast'
import { mcpApi } from '../../api/mcpServicesApi'
import { useWebCapsStore } from '../../stores/webCaps'
import { t } from '../../i18n'
import { lt } from '../../util/opsFormat'
import { pname, siteText } from '../plugins/pluginText'
import { keeperName } from '../settings/vaultText'

const props = defineProps<{ plugin: PluginView; method: PluginConnectMethod; busy: boolean; preselect?: string }>()
const emit = defineEmits<{ submit: [] }>()
const caps = useWebCapsStore()
const app = computed(() => caps.mcpCredentialVault)

const items = ref<VaultItem[]>([])
const from = ref<'saved' | 'new'>('new')
const itemId = ref('')
const entry = ref<InstanceType<typeof VaultFields> | null>(null)
// 只有一格就用那一格的叫法（GitHub 访问令牌）；有几格的统称「密钥」。
const keyWord = computed(() => { const f = props.method.fields ?? []; return f.length === 1 ? lt(f[0]!.label) : t('vault.new.keyWord') })
const suggested = computed(() => siteText('plugins.connect.newName', props.plugin, { type: keyWord.value }))
// 保管应用里一点「允许」，原来那份就作废了；之后就算没连上，也不能再写「正在用」原来那份。
const replaced = ref(false)
// 正在用的那一份：自带保险箱有名称；保管应用里的没有，用账号名认。用别的方式连着的不算。
const current = computed(() => {
  const c = props.plugin.connection
  if (replaced.value || !c || (c.methodId && c.methodId !== props.method.id)) return undefined
  return c.vaultItem ?? (c.account ? { id: '', name: c.account } : undefined)
})
let seq = 0
watch(() => [props.method.id, props.plugin.installId, app.value], async () => {
  const mine = ++seq
  items.value = []; from.value = 'new'; itemId.value = ''
  if (app.value) return
  const list = await vaultApi.forPlugin(props.plugin.installId, props.method.id).catch(() => [])
  if (mine !== seq) return
  // 能用的排前面；不能用的也列出来并写明原因，免得以为丢了。
  const order = { ok: 0, expiring: 0, rejected: 1, expired: 2 }
  items.value = [...list].sort((a, b) => order[a.status] - order[b.status])
  const first = items.value.find((i) => i.id === props.preselect) ?? items.value.find((i) => i.id === current.value?.id) ?? items.value[0]
  // 列表回来得晚、人已经在填新的：不替他换走，免得填的内容丢了。
  if (first && order[first.status] === 0 && !entry.value?.touched) { from.value = 'saved'; itemId.value = first.id }
}, { immediate: true })

// ── 密钥保管应用 ──
// 已经连着一份时先不开框：框里一点「允许」就换掉原来那份，要用户自己点开。
const frame = ref<'open' | 'closed'>(current.value && !props.preselect ? 'closed' : 'open')
// 点开后把整块滚进视野，框底的「允许」不用再找。
const box = ref<{ $el: HTMLElement } | null>(null)
async function openFrame() { frame.value = 'open'; await nextTick(); box.value?.$el.scrollIntoView({ block: 'end' }) }
const picked = ref<{ bindingId: string; name: string } | null>(null)
// 保管应用按服务名认是哪一家：取「服务/凭据类型」里前一段。
const service = computed(() => (props.method.vaultType ?? '').split('/')[0] ?? '')
const credType = computed(() => (props.method.vaultType ?? '').split('/')[1] ?? '')
const path = computed(() => `/embed/mcp/bind?${new URLSearchParams({ service: service.value, type: credType.value, targetId: props.plugin.serviceId ?? '', name: pname(props.plugin).slice(0, 64) })}#${new URLSearchParams({ cap: FRAME_CAP_OPS_CHOOSE, ...(props.preselect ? { cred: props.preselect } : {}) })}`)
async function onBound(r: { outcome: string; bindingId?: string; credentialId?: string; name?: string }) {
  if (r.outcome !== 'bound' || !r.bindingId) return
  picked.value = { bindingId: r.bindingId, name: r.name ?? '' }
  replaced.value = true
  frame.value = 'closed'
  // 框只带回编号，名称另问一次（只有名称，没有内容）。
  if (r.name || !r.credentialId) return
  const got = await mcpApi.opsCredentialCounts(props.plugin.name, r.credentialId, undefined, props.method.id).catch(() => null)
  if (got?.item && picked.value?.bindingId === r.bindingId) picked.value = { bindingId: r.bindingId, name: got.item.name }
}

const saving = computed(() => !app.value && from.value === 'new')
const ready = computed(() => (app.value ? !!picked.value && frame.value === 'closed' : from.value === 'saved' ? !!itemId.value : !!entry.value?.ready))
function value(): ConnectSecretUse {
  if (app.value) return { credentialRef: picked.value?.bindingId ?? '' }
  if (from.value === 'saved') return { itemId: itemId.value }
  return entry.value?.value() ?? { name: '', fields: {} }
}
function fail(code: string): boolean {
  if (code === 'connect_credential_rejected') {
    if (app.value) { picked.value = null; toastError(t('vault.app.rejected', { app: keeperName() })) }
    else if (from.value === 'saved') toastError(t('vault.pick.rejected'))
    else entry.value?.reject(t('vault.err.notSaved'))
    return true
  }
  if (code === 'webhook_invalid_host') {
    if (saving.value) entry.value?.reject(t('vault.err.webhookHost'))
    else toastError(t('vault.err.webhookHost'))
    return true
  }
  // 新填时连不上对方：没有保存，填的内容留着，好直接再点一次。
  if (code === 'mcp_endpoint_unreachable' && saving.value) { toastError(siteText('vault.err.offline', props.plugin)); return true }
  return false
}
defineExpose({ ready, saving, value, fail })

const sub = computed(() => (app.value ? t('vault.app.sub', { app: keeperName() }) : t('vault.block.sub')))
const note = computed(() => {
  if (app.value) return t('vault.app.note', { app: keeperName() })
  return from.value === 'saved' ? t('vault.pick.note', { name: pname(props.plugin) }) : siteText(props.method.checked ? 'vault.block.when' : 'vault.block.whenUnchecked', props.plugin)
})
</script>

<template>
  <VaultBlock ref="box" :title="keeperName()" :sub="sub" :note="note" :keeper="app ? 'app' : 'builtin'">
    <template v-if="app">
      <div v-if="frame === 'closed'" class="vc-row" data-testid="vault-app-row" :data-picked="!!picked">
        <span v-if="picked"><b>{{ t('vault.app.picked', { name: picked.name }) }}</b><small>{{ t('vault.app.pickedNote') }}</small></span>
        <span v-else-if="current"><b>{{ t('vault.app.current', { name: current.name }) }}</b><small>{{ t('vault.app.currentNote', { app: keeperName() }) }}</small></span>
        <span v-else><b>{{ t('vault.app.none') }}</b><small>{{ t('vault.app.noneNote', { app: keeperName() }) }}</small></span>
        <button type="button" class="wb-btn" :disabled="busy" data-testid="vault-app-open" @click="openFrame">{{ t(picked || current ? 'vault.app.again' : 'vault.app.open', { app: keeperName() }) }}</button>
      </div>
      <KeytailFrame v-else :path="path" :accept="['bound']" :fallback-text="t('ops.add.frame.fallback', { vault: keeperName() })" :fallback-link-text="t('ops.add.frame.create', { vault: keeperName() })" :retry-label="t('ops.add.frame.retry')" @result="onBound" @close="frame = 'closed'" />
    </template>
    <template v-else>
      <div v-if="items.length" class="vc-seg" role="radiogroup" :aria-label="t('vault.pick.label')">
        <label v-for="k in (['saved', 'new'] as const)" :key="k" :class="{ on: from === k }"><input v-model="from" type="radio" name="connect-from" :value="k" :disabled="busy" :data-testid="`connect-from-${k}`" />{{ t(`vault.pick.${k}`) }}</label>
      </div>
      <VaultPicker v-if="from === 'saved'" v-model="itemId" :items="items" :disabled="busy" />
      <VaultFields v-else ref="entry" :key="method.id" :fields="method.fields ?? []" :suggested="suggested" :disabled="busy" @submit="emit('submit')" />
    </template>
  </VaultBlock>
</template>

<style scoped>
.vc-seg { display: inline-flex; margin-bottom: 12px; padding: 3px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper-3); }
.vc-seg label { position: relative; padding: 5px 14px; border-radius: 7px; font-size: 12.5px; color: var(--ink-2); cursor: pointer; }
.vc-seg label.on { background: var(--paper); color: var(--ink); font-weight: 600; box-shadow: 0 1px 2px rgba(0, 0, 0, .12); }
.vc-seg input { position: absolute; inset: 0; margin: 0; opacity: 0; cursor: pointer; }
.vc-seg label:focus-within { outline: 2px solid var(--azure); outline-offset: 1px; }
.vc-row { display: flex; align-items: center; justify-content: space-between; gap: 12px; min-height: 52px; }
.vc-row span { min-width: 0; }
.vc-row b { display: block; font-size: 13px; font-weight: 600; color: var(--ink); overflow-wrap: anywhere; }
.vc-row small { display: block; margin-top: 2px; font-size: 12px; line-height: 1.6; color: var(--ink-2); }
.vc-row .wb-btn { flex: none; white-space: nowrap; }
</style>
