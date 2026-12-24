<script setup lang="ts">
// 添加插件的流程视图：从地址安装（读取 → 安装确认），或「全部」里选中的一条目录条目直接到安装确认。
// 官方目录已并进插件页「全部」页签，这里只有一个输入（安装地址）与安装确认两步；主操作（读取 / 安装）放进设置弹框底栏，
// 一行只有一个主按钮；标题行的返回按钮回上一步。读取被挡 / 读不到的原因写在底栏左侧固定位置，不新增提示条。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { lt } from '../../util/opsFormat'
import type { OpsPolicy } from '../../wire/events'
import { PluginApiError, pluginsApi, type PluginInstallPreview, type PluginListing, type PluginMachine, type PluginRunOn } from '../../api/plugins'
import OpsTierPicker from '../ops/OpsTierPicker.vue'
import PhraseText from '../PhraseText.vue'
import PluginFoot from './PluginFoot.vue'
import PluginPaneHead from './PluginPaneHead.vue'
import PluginRunPicker from './PluginRunPicker.vue'
import { looksLikeInstallUrl } from './usePluginCatalog'
import { canAuthorize, dropConnectWindow, firstMethod, holdConnectWindow } from './connectWindow'
import { countText, failureText, pt, recipientLines, siteText } from './pluginText'
import { pluginSay } from './pluginToast'

export type AddCategory = 'all' | CatalogCategory
export type CatalogCategory = 'ops' | 'product' | 'other'
const props = defineProps<{ confirm?: 'official' | 'third_party'; listing?: PluginListing; url?: string }>()
const emit = defineEmits<{ back: []; installed: [id: string, name: string] }>()

const step = ref<'pick' | 'confirm'>('pick')
const url = ref(props.url ?? '')
const urlBad = ref(false)
const busy = ref(false)
const failed = ref('')
const machines = ref<PluginMachine[]>([])
const preview = ref<PluginInstallPreview | null>(null)
const runKind = ref<'cloud' | 'machine'>('cloud')
/** 选中的电脑编号（接口按编号，名字只用于显示）。 */
const machine = ref('')
const policy = ref<OpsPolicy | null>(null)
/** 进入确认视图时生成，重试复用：同一个键只安装一次。 */
const idempotencyKey = ref('')
let readSeq = 0

onMounted(async () => {
  machines.value = await pluginsApi.machines().catch(() => [])
  if (props.confirm === 'official' && props.listing) await openConfirm({ name: props.listing.name, version: props.listing.version })
  else if (props.confirm === 'third_party' && url.value.trim()) await readUrl()
})

/** 这个插件让你选运行位置的方式：只有一种「远程」（或没得选）时不显示；有云端 / 电脑两种时可选。 */
const runOptions = computed<('cloud' | 'machine')[]>(() => (preview.value?.permissions.runOptions ?? []).filter((k): k is 'cloud' | 'machine' => k === 'cloud' || k === 'machine'))
/** 第三方插件在哪里运行、拿不拿得到你填的内容，照它声明的接收方说；授权交给对方服务的，去处写在下面「连接账号」里。 */
const thirdLine = computed(() => {
  const kinds = connect.value.flatMap((m) => m.recipients.map((r) => r.kind))
  const reach = kinds.includes('plugin_per_call') ? 'reads' : kinds.length && !kinds.includes('service') ? 'signed' : 'none'
  return pt(`plugins.confirm.thirdLine.${runOn().kind === 'machine' ? 'machine' : 'cloud'}.${reach}`)
})
const third = computed(() => preview.value?.listing.source === 'third_party')
const connect = computed(() => preview.value?.permissions.connect ?? [])
/** 文案里要用的名字、对方网站与主机。 */
const named = computed(() => ({ ...preview.value!.listing, permissions: preview.value!.permissions }))
const who = computed(() => { try { return new URL(url.value.trim()).hostname } catch { return '' } })

/**
 * 读取失败：被出站规则挡住时按原因说两句话（内网没放行 / 公网用了 http）；说得清原因的（证书、打不开、对方回的状态、
 * 要更新云鸢）走浮层，底栏一行放不下；其余照旧「没读到」。
 */
function readFailure(e: unknown): string {
  const why = failureText(e)
  if (why) { pluginSay(why, 'error'); return '' }
  if (e instanceof PluginApiError && e.code === 'mcp_upstream_denied') {
    if (e.reason === 'private') return pt('plugins.add.url.private')
    if (e.reason === 'plaintext') return pt('plugins.add.url.plain')
  }
  return pt('plugins.add.readFailed')
}
async function openConfirm(input: { name: string; version?: string } | { url: string }) {
  const my = ++readSeq
  busy.value = true
  failed.value = ''
  try {
    const pv = await pluginsApi.inspect(input)
    if (my !== readSeq) return
    preview.value = pv
    const opts = pv.permissions.runOptions.filter((k) => k === 'cloud' || k === 'machine')
    runKind.value = opts.includes('cloud') ? 'cloud' : 'machine'
    machine.value = machines.value.find((m) => m.online)?.id ?? ''
    policy.value = defaultPolicy()
    idempotencyKey.value = `ins-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`
    step.value = 'confirm'
  } catch (e) {
    if (my === readSeq) failed.value = readFailure(e)
  } finally {
    if (my === readSeq) busy.value = false
  }
}
const defaultPolicy = (): OpsPolicy => ({ read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' })
async function readUrl() {
  urlBad.value = !looksLikeInstallUrl(url.value)
  if (!urlBad.value) await openConfirm({ url: url.value.trim() })
}
function back() {
  if (step.value === 'confirm' && !props.confirm) { readSeq++; step.value = 'pick'; preview.value = null; failed.value = ''; return }
  emit('back')
}
const title = computed(() => (step.value === 'confirm' && preview.value ? pt('plugins.add.installTitle', { name: lt(preview.value.listing.displayName) }) : pt('plugins.add.tab.url')))

function runOn(): PluginRunOn {
  if (!runOptions.value.length) return { kind: 'remote' }
  if (runKind.value === 'machine') return { kind: 'machine', machineId: machine.value, machineName: machines.value.find((m) => m.id === machine.value)?.name }
  return { kind: 'cloud' }
}
async function install() {
  if (!preview.value || !policy.value || busy.value) return
  busy.value = true
  failed.value = ''
  // 装好就要去授权的：趁这一下点击先把窗口打开，等装好再开会被浏览器拦下。
  if (canAuthorize(firstMethod(connect.value))) holdConnectWindow()
  try {
    const p = await pluginsApi.install({ inspectId: preview.value.inspectId, previewHash: preview.value.previewHash, runOn: runOn(), policy: policy.value, idempotencyKey: idempotencyKey.value })
    emit('installed', p.installId, lt(p.displayName))
  } catch (e) {
    dropConnectWindow()
    const why = failureText(e)
    if (why) pluginSay(why, 'error')
    else failed.value = pt('plugins.toast.failed')
  } finally {
    busy.value = false
  }
}
// 还没装完人就走了：没有人接着去授权，窗口关掉。
onBeforeUnmount(() => { if (busy.value) dropConnectWindow() })
</script>

<template>
  <PluginPaneHead :title="title" back @back="back" />

  <div class="paf" data-testid="plugin-add" :data-step="step">
    <!-- 从地址安装 -->
    <div v-if="step === 'pick'" class="paf-pane" data-testid="plugin-add-url">
      <label class="paf-field">
        <span class="paf-label">{{ pt('plugins.add.url.label') }}</span>
        <input v-model="url" class="paf-input" :class="{ bad: urlBad }" type="url" placeholder="https://" :aria-invalid="urlBad" @keydown.enter="readUrl" @input="urlBad = false" />
        <span class="paf-hint" :class="{ bad: urlBad }">{{ urlBad ? pt('plugins.add.url.bad') : pt('plugins.add.url.hint') }}</span>
      </label>
    </div>

    <!-- 安装确认 -->
    <div v-else-if="preview && policy" class="paf-confirm" data-testid="plugin-add-confirm" :data-source="third ? 'third_party' : 'official'">
      <div class="paf-src" :data-source="third ? 'third_party' : 'official'">
        <span class="wb-ico paf-src-ico" style="--src: url(/icons/wb/shield.svg)" aria-hidden="true"></span>
        <span><b>{{ pt(third ? 'plugins.confirm.third' : 'plugins.confirm.official', { v: preview.listing.version, who }) }}</b>
          <span><PhraseText :text="third ? thirdLine : pt('plugins.confirm.officialLine')" /></span></span>
      </div>

      <section v-if="runOptions.length">
        <p class="wb-sec">{{ pt('plugins.confirm.where') }}</p>
        <PluginRunPicker v-model:kind="runKind" v-model:machine="machine" :options="runOptions" :machines="machines" />
      </section>

      <section>
        <p class="wb-sec">{{ pt('plugins.sec.abilities') }}<small class="paf-cnt">{{ countText('plugins.abilities.count', preview.permissions.tools.length) }}</small></p>
        <OpsTierPicker v-model="policy" :tools="preview.permissions.tools" />
      </section>

      <section v-if="connect.length" data-testid="plugin-confirm-connect">
        <p class="wb-sec">{{ siteText('plugins.connect.title', named) }}</p>
        <div class="wb-card paf-rows">
          <div v-for="m in connect" :key="m.id" class="wb-row paf-row"><span class="k">{{ pt(m.kind === 'oauth' ? 'plugins.connect.kind.oauth' : 'plugins.connect.kind.secret') }}</span><span class="v">{{ lt(m.label) }}<small v-for="(r, i) in recipientLines(named, m)" :key="i"><PhraseText :text="r.text" /></small></span></div>
        </div>
      </section>

      <section>
        <p class="wb-sec">{{ pt('plugins.confirm.needs') }}</p>
        <div class="wb-card paf-rows">
          <div class="wb-row paf-row"><span class="k">{{ pt('plugins.row.hosts') }}</span><span class="v paf-hosts"><code v-for="h in preview.permissions.hosts" :key="h">{{ h }}</code></span></div>
        </div>
      </section>
    </div>
  </div>

  <PluginFoot>
    <span v-if="failed" class="pf-msg bad" role="alert">{{ failed }}</span>
    <button v-if="step === 'confirm'" type="button" class="primary" :disabled="busy || (runKind === 'machine' && runOptions.length > 0 && !machine)" data-testid="plugin-install" @click="install">{{ pt(connect.length ? 'plugins.add.installConnect' : 'plugins.add.install') }}</button>
    <button v-else type="button" class="primary" :disabled="busy || !url.trim()" data-testid="plugin-read" @click="readUrl">{{ pt('plugins.add.url.read') }}</button>
  </PluginFoot>
</template>

<style scoped>
.paf { padding: 12px 18px 20px; }
.paf-pane { display: flex; flex-direction: column; gap: 12px; }
.paf-field { display: grid; gap: 6px; }
@container (min-width: 620px) { .paf-field { width: calc(50% - 10px); } }
.paf-label { font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.paf-input { width: 100%; box-sizing: border-box; padding: 8px 12px; font: inherit; font-size: 13.5px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; }
.paf-input:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.paf-input.bad { border-color: var(--vermilion); }
/* 说明位预留一行高度：报错替换说明文字，出现前后下方内容不动。 */
.paf-hint { margin: 0; min-height: 1.6em; font-size: 12px; color: var(--ink-faint); line-height: 1.6; text-wrap: pretty; line-break: strict; }
.paf-hint.bad { color: var(--verm-ink); }
.paf-confirm section .wb-sec { margin-top: 20px; }
.paf-cnt { margin-left: 8px; font-weight: 400; color: var(--ink-faint); font-size: 12px; }
.paf-src { display: grid; grid-template-columns: 22px 1fr; gap: 10px; align-items: start; padding: 10px 14px; border-radius: 10px; border: 1px solid var(--line); background: var(--teal-wash); }
.paf-src[data-source='third_party'] { background: var(--gold-wash); border-color: var(--gold-line); }
.paf-src .paf-src-ico { margin-top: 2px; width: 18px; height: 18px; background: var(--teal-ink); }
.paf-src[data-source='third_party'] .paf-src-ico { background: var(--gold-ink); }
.paf-src b { display: block; font-size: 13px; }
.paf-src span span { font-size: 12.5px; color: var(--ink-2); line-height: 1.55; }
.paf-rows { background: var(--paper); }
.paf-row { grid-template-columns: 96px minmax(0, 1fr); padding-top: 10px; padding-bottom: 10px; }
.paf-row:hover { background: transparent; }
.paf-row .k { color: var(--ink-2); font-size: 12.5px; }
.paf-row .v { display: flex; flex-direction: column; gap: 2px; min-width: 0; font-size: 13px; }
.paf-row .v small { color: var(--ink-faint); font-size: 12px; }
.paf-hosts { flex-direction: row !important; flex-wrap: wrap; gap: 6px !important; }
.paf-hosts code { padding: 1px 8px; border-radius: 6px; background: var(--paper-3); font-size: 12px; }
</style>
