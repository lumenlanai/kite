<script setup lang="ts">
// 添加插件的流程视图：从地址安装（读取 → 安装确认），或「全部」里选中的一条目录条目直接到安装确认。
// 目录里的一项先出标题与占位，读到资料换成安装确认，读不到在原处说原因；从地址安装先填地址。主操作（读取 / 安装）放进设置弹框底栏，
// 一行只有一个主按钮；标题行的返回按钮回上一步。读取被挡 / 读不到的原因写在底栏左侧固定位置，不新增提示条。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { locale, t, type MessageKey } from '../../i18n'
import { lt, opsList } from '../../util/opsFormat'
import type { OpsPolicy } from '../../wire/events'
import { pluginErrorText } from '../../api/pluginErrors'
import { PluginApiError, pluginsApi, type PluginInspectInput, type PluginInstallPreview, type PluginListing, type PluginMachine, type PluginRunOn, type PluginView } from '../../api/plugins'
import type { PluginDependency, PluginPermissionChoices, PluginStep } from '../../wire/plugins'
import OpsTierPicker from '../ops/OpsTierPicker.vue'
import PhraseText from '../PhraseText.vue'
import AppPermissionChoices from './AppPermissionChoices.vue'
import { undecided } from './appPermissions'
import type { DepAct, DepRun } from './dependency'
import PluginDependencyRows from './PluginDependencyRows.vue'
import PluginFoot from './PluginFoot.vue'
import PluginPaneHead from './PluginPaneHead.vue'
import PluginRunPicker, { type RunChoice } from './PluginRunPicker.vue'
import { looksLikeInstallUrl } from './usePluginCatalog'
import { canAuthorize, dropConnectWindow, firstMethod, holdConnectWindow } from './connectWindow'
import { countText, failureText, pt, recipientLines, siteText } from './pluginText'
import { pluginSay } from './pluginToast'

export type AddCategory = 'all' | CatalogCategory
export type CatalogCategory = 'ops' | 'product' | 'other'
const props = defineProps<{ confirm?: 'official' | 'third_party'; listing?: PluginListing; /** 目录里的名字：从应用那边过来装它要用到的插件。 */ name?: string; url?: string }>()
const emit = defineEmits<{ back: []; installed: [id: string, name: string]; dep: [dep: PluginDependency, act: DepAct] }>()

const step = ref<'pick' | 'reading' | 'confirm'>(props.confirm === 'official' && (props.listing || props.name) ? 'reading' : 'pick')
const url = ref(props.url ?? '')
const urlBad = ref(false)
const busy = ref(false)
const failed = ref('')
/** 目录里的一项没读到：正文换成这句原因；说得出原因的不给「重试」。 */
const unread = ref<{ text: string; retry: boolean } | null>(null)
/** 要选电脑时才取；null 是还没读到。 */
const machines = ref<PluginMachine[] | null>(null)
const preview = ref<PluginInstallPreview | null>(null)
const runKind = ref<RunChoice>('cloud')
const picked = ref<string[]>([])
/** 选中的电脑编号（接口按编号，名字只用于显示）。 */
const machine = ref('')
const policy = ref<OpsPolicy | null>(null)
/** 进入确认视图时生成，重试复用：同一个键只安装一次。 */
const idempotencyKey = ref('')
/** 应用想看的内容，逐项选；都不预选。 */
const choices = ref<PluginPermissionChoices['choices']>({})
/** 用到的各插件装到哪一步，按插件名。 */
const run = ref<Record<string, DepRun>>({})
/** 停在半路过：按钮换成「继续安装」。 */
const stopped = ref(false)
let readSeq = 0
const inspected = ref<PluginInspectInput | null>(null)

onMounted(async () => {
  if (props.confirm === 'official' && props.listing) await openConfirm({ name: props.listing.name, version: props.listing.version })
  else if (props.confirm === 'official' && props.name) await openConfirm({ name: props.name })
  else if (props.confirm === 'third_party' && url.value.trim()) await readUrl()
})

/** 这个插件让你选运行位置的方式：只有一种「远程」（或没得选）时不显示；有云端 / 电脑两种时可选。 */
const multi = computed(() => !!preview.value?.permissions.multiMachine)
const runOptions = computed<RunChoice[]>(() => {
  const o: RunChoice[] = (preview.value?.permissions.runOptions ?? []).filter((k): k is 'cloud' | 'machine' => k === 'cloud' || k === 'machine')
  if (!multi.value || !o.includes('machine')) return o
  // 「所有电脑」只给官方应用；多机应用把电脑排在云端前面。
  const computers: RunChoice[] = preview.value?.listing.source === 'official' ? ['all', 'machine'] : ['machine']
  return [...computers, ...o.filter((k) => k === 'cloud')]
})
/** 第三方插件在哪里运行、拿不拿得到你填的内容，照它声明的接收方说；授权交给对方服务的，去处写在下面「连接账号」里。 */
const thirdLine = computed(() => {
  const kinds = connect.value.flatMap((m) => m.recipients.map((r) => r.kind))
  const reach = kinds.includes('plugin_per_call') ? 'reads' : kinds.length && !kinds.includes('service') ? 'signed' : 'none'
  return pt(`plugins.confirm.thirdLine.${runOn().kind === 'machine' ? 'machine' : 'cloud'}.${reach}`)
})
watch(() => runOptions.value.some((k) => k !== 'cloud'), async (need) => {
  if (!need || machines.value) return
  machines.value = await pluginsApi.machines().catch(() => [])
  machine.value ||= firstOnline()
})
const firstOnline = () => machines.value?.find((m) => m.online)?.id ?? ''
const third = computed(() => preview.value?.listing.source === 'third_party')
const connect = computed(() => preview.value?.permissions.connect ?? [])
/** 文案里要用的名字、对方网站与主机。 */
const named = computed(() => ({ ...preview.value!.listing, permissions: preview.value!.permissions }))
const deps = computed(() => preview.value?.dependencies ?? [])
const plan = computed(() => preview.value?.plan ?? [])
const updateFirst = computed(() => plan.value.filter((s) => s.action === 'update_first').map((s) => s.plugin))
const asks = computed(() => preview.value?.permissions.app ?? [])
/** 必需的插件里要你先处理的那一个：不处理就装不成。 */
const blocker = computed(() => {
  const d = deps.value.find((x) => !x.optional && (updateFirst.value.includes(x.plugin) || x.state === 'untrusted' || x.state === 'not_in_catalog'))
  return d ? t(`apps.install.first.${d.state === 'untrusted' || d.state === 'not_in_catalog' ? d.state : 'update_first'}` as MessageKey, { name: lt(d.name) }) : ''
})
const left = computed(() => undecided(asks.value, choices.value))
/** 底栏左侧固定位置的一句话：没办成的原因、要先做的事、还剩几项没选。 */
const hint = computed(() => failed.value || (step.value !== 'confirm' ? '' : blocker.value || (left.value ? t('apps.perm.left', { n: left.value }) : '')))
const installLabel = computed(() => {
  if (stopped.value) return t('apps.install.continue')
  const n = 1 + plan.value.filter((s) => s.action === 'install').length
  return n > 1 ? t('apps.install.count', { n }) : pt(connect.value.length ? 'plugins.add.installConnect' : 'plugins.add.install')
})
const who = computed(() => { try { return new URL(url.value.trim()).hostname } catch { return '' } })

/** 还没装的插件被收回：说装不了，不说「先卸载」。 */
const blockedText = (e: unknown) => (e instanceof PluginApiError && e.code === 'plugin_revoked' ? pt('plugins.add.revoked') : failureText(e))
/**
 * 读取失败：被出站规则挡住时按原因说两句话（内网没放行 / 公网用了 http）；说得清原因的（证书、打不开、对方回的状态、
 * 要更新云鸢）走浮层，底栏一行放不下；其余照旧「没读到」。
 */
function readFailure(e: unknown): string {
  const why = blockedText(e)
  if (why) { pluginSay(why, 'error'); return '' }
  if (e instanceof PluginApiError && e.code === 'mcp_upstream_denied') {
    if (e.reason === 'private') return pt('plugins.add.url.private')
    if (e.reason === 'plaintext') return pt('plugins.add.url.plain')
  }
  return pt('plugins.add.readFailed')
}
async function openConfirm(input: PluginInspectInput, refresh = false) {
  inspected.value = input
  unread.value = null
  const my = ++readSeq
  busy.value = true
  failed.value = ''
  try {
    const pv = await pluginsApi.inspect({ ...input, ...(refresh ? { refresh } : {}) })
    if (my !== readSeq) return
    preview.value = pv
    runKind.value = defaultRun(pv)
    picked.value = []
    machine.value = firstOnline()
    policy.value = defaultPolicy()
    choices.value = {}
    run.value = {}
    stopped.value = false
    idempotencyKey.value = `ins-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`
    step.value = 'confirm'
  } catch (e) {
    if (my !== readSeq) return
    if (step.value === 'pick') { failed.value = readFailure(e); return }
    const why = e instanceof PluginApiError && e.code === 'plugin_unavailable' ? '' : blockedText(e)
    unread.value = { text: why || pt('plugins.add.readFailed'), retry: !why }
  } finally {
    if (my === readSeq) busy.value = false
  }
}
function defaultRun(pv: PluginInstallPreview): RunChoice {
  const opts = pv.permissions.runOptions
  if (pv.permissions.multiMachine && opts.includes('machine')) return pv.listing.source === 'official' ? 'all' : 'machine'
  return opts.includes('cloud') ? 'cloud' : 'machine'
}
/** 停在半路、或点了安装才知道有变化：原地换成最新资料，选好的运行位置与权限仍适用的保留。没读到就先留着手里这份。 */
async function reread() {
  const my = readSeq
  const pv = inspected.value && await pluginsApi.inspect(inspected.value).catch(() => null)
  if (!pv || my !== readSeq) return
  preview.value = pv
  // 要先更新的那几行让出位置给「去更新」。
  run.value = Object.fromEntries(Object.entries(run.value).filter(([name]) => !updateFirst.value.includes(name)))
  if (runOptions.value.length && !runOptions.value.includes(runKind.value)) runKind.value = defaultRun(pv)
  choices.value = Object.fromEntries(Object.entries(choices.value).filter(([id]) => asks.value.some((a) => a.id === id)))
}
const defaultPolicy = (): OpsPolicy => ({ read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' })
async function readUrl() {
  urlBad.value = !looksLikeInstallUrl(url.value)
  if (!urlBad.value) await openConfirm({ url: url.value.trim() })
}
function back() {
  if (step.value !== 'pick' && !props.confirm) { readSeq++; step.value = 'pick'; preview.value = null; failed.value = ''; return }
  emit('back')
}
const title = computed(() => {
  if (step.value === 'pick') return pt('plugins.add.tab.url')
  const known = preview.value?.listing ?? props.listing
  return known ? pt('plugins.add.installTitle', { name: lt(known.displayName) }) : pt('plugins.add')
})

function runOn(): PluginRunOn {
  if (!runOptions.value.length) return { kind: 'remote' }
  if (runKind.value === 'all') return { kind: 'machine', allMachines: true }
  if (runKind.value === 'machine' && multi.value) return { kind: 'machine', machineIds: picked.value }
  if (runKind.value === 'machine') return { kind: 'machine', machineId: machine.value, machineName: machines.value?.find((m) => m.id === machine.value)?.name }
  return { kind: 'cloud' }
}
// ── 逐项进度 ──
// 安装是一次请求，中途没有回报：等结果时隔一会儿读一次插件列表，已经装好、更新或启用的那几项先标上，正在办的是下一项。
const todo = () => deps.value.filter((d) => plan.value.some((s) => s.plugin === d.plugin && (s.action === 'install' || s.action === 'upgrade' || s.action === 'enable')))
const landed = (d: PluginDependency, list: PluginView[]) => list.some((x) => x.name === d.plugin && x.kind === 'package' && x.state !== 'disabled' && (d.state !== 'outdated' || x.version !== d.version))
const landedRuns = (): Record<string, DepRun> => Object.fromEntries(Object.entries(run.value).filter(([, v]) => v === 'done'))
function advance(list: PluginView[]) {
  let current = false
  const next = landedRuns()
  for (const d of todo()) {
    if (run.value[d.plugin] === 'done' || landed(d, list)) next[d.plugin] = 'done'
    else { next[d.plugin] = current ? 'waiting' : 'running'; current = true }
  }
  run.value = next
}
let unfollow = () => {}
/** 跟到安装请求有结果为止：之后才回来的列表不再改各行。 */
function follow() {
  if (!todo().length) return
  advance([])
  let on = true
  const poll = setInterval(async () => {
    const list = await pluginsApi.list().catch(() => null)
    if (list && on) advance(list)
  }, 1500)
  unfollow = () => { on = false; clearInterval(poll) }
}
/** 停在哪一项：装好的留着，没装上的标红，其余回到原来的样子。 */
function settle(steps: PluginStep[]) {
  const next: Record<string, DepRun> = {}
  for (const s of steps) {
    if (s.status === 'done' || (s.status === 'skipped' && run.value[s.plugin] === 'done')) next[s.plugin] = 'done'
    else if (s.status === 'failed') next[s.plugin] = 'failed'
  }
  run.value = next
  stopped.value = true
  // 后面的可选项也可能没装上，停下来的是必需的那一项；都装好了就是应用自己没装上。
  const bad = steps.find((s) => s.status === 'failed' && !deps.value.some((d) => d.plugin === s.plugin && d.optional))
  const dep = deps.value.find((d) => d.plugin === bad?.plugin)
  const why = bad?.code === 'plugin_revoked' && (!dep || dep.state === 'missing') ? pt('plugins.add.revoked') : pluginErrorText(bad?.code ?? '')
  const done = Object.values(next).filter((x) => x === 'done').length
  pluginSay([why, t('apps.install.stopped', { done, name: lt(dep?.name ?? preview.value!.listing.displayName) })].join(why && locale.value === 'en' ? ' ' : ''), 'error')
}
async function install() {
  if (!preview.value || !policy.value || busy.value || blocker.value || left.value) return
  busy.value = true
  follow()
  failed.value = ''
  // 装好就要去授权的：趁这一下点击先把窗口打开，等装好再开会被浏览器拦下。
  if (canAuthorize(firstMethod(connect.value))) holdConnectWindow()
  try {
    const r = await pluginsApi.install({ inspectId: preview.value.inspectId, previewHash: preview.value.previewHash, ...(preview.value.planHash ? { planHash: preview.value.planHash } : {}), runOn: runOn(), policy: policy.value, idempotencyKey: idempotencyKey.value, ...(asks.value.length ? { choices: choices.value } : {}) }).finally(() => unfollow())
    if (r.plugin) emit('installed', r.plugin.installId, lt(r.plugin.displayName))
    else { dropConnectWindow(); settle(r.steps ?? []); await reread() }
  } catch (e) {
    dropConnectWindow()
    run.value = landedRuns()
    // 刚读完就又要先更新某一个（别处改了）：说清是哪一个，换成最新的情况，选好的不丢。
    const ahead = e instanceof PluginApiError && e.code === 'plugin_dependency_update_first' ? deps.value.find((d) => `dependencies.${d.plugin}` === e.field) : undefined
    const why = ahead ? t('apps.install.first.update_first', { name: lt(ahead.name) }) : blockedText(e)
    if (why) pluginSay(why, 'error')
    else failed.value = pt('plugins.toast.failed')
    if (ahead || (e instanceof PluginApiError && e.code === 'plugin_preview_stale')) await reread()
  } finally {
    busy.value = false
  }
}
onBeforeUnmount(() => unfollow())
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

    <!-- 读目录里的一项：占位；读不到时换成原因 -->
    <div v-else-if="step === 'reading' && unread" class="paf-unread" role="alert" data-testid="plugin-add-unread">
      <p>{{ unread.text }}</p>
      <button v-if="unread.retry && inspected" type="button" class="wb-btn" data-testid="plugin-add-retry" @click="openConfirm(inspected, true)">{{ pt('plugins.retry') }}</button>
    </div>
    <div v-else-if="step === 'reading'" class="paf-skel" aria-busy="true" :aria-label="pt('plugins.loading')" data-testid="plugin-add-reading"><span v-for="i in 3" :key="i" /></div>

    <!-- 安装确认 -->
    <div v-else-if="preview && policy" class="paf-confirm" data-testid="plugin-add-confirm" :data-source="third ? 'third_party' : 'official'">
      <div class="paf-src" :data-source="third ? 'third_party' : 'official'">
        <span class="wb-ico paf-src-ico" style="--src: url(/icons/wb/shield.svg)" aria-hidden="true"></span>
        <span><b>{{ pt(third ? 'plugins.confirm.third' : 'plugins.confirm.official', { v: preview.listing.version, who }) }}</b>
          <span><PhraseText :text="third ? thirdLine : pt('plugins.confirm.officialLine')" /></span></span>
      </div>

      <section v-if="runOptions.length">
        <p class="wb-sec">{{ pt('plugins.confirm.where') }}</p>
        <PluginRunPicker v-model:kind="runKind" v-model:machine="machine" v-model:picked="picked" :multi="multi" :options="runOptions" :machines="machines ?? []" :pending="!machines" />
      </section>

      <section v-if="deps.length" data-testid="plugin-confirm-uses">
        <p class="wb-sec">{{ t('apps.dep.sec') }}</p>
        <PluginDependencyRows :items="deps" :run="run" :update-first="updateFirst" installing @go="(d, a) => emit('dep', d, a)" />
        <p v-if="preview.affectedApps?.length" class="paf-note warn" data-testid="plugin-confirm-affected">{{ t('apps.install.affected', { apps: opsList(preview.affectedApps.map((a) => lt(a.name))) }) }}</p>
        <p class="paf-note">{{ t('apps.install.stillAsks') }}</p>
      </section>

      <section v-if="asks.length" data-testid="plugin-confirm-decide">
        <p class="wb-sec">{{ t('apps.perm.sec') }}</p>
        <AppPermissionChoices v-model="choices" :items="asks" :reach="preview.permissions.reach" :disabled="busy" />
      </section>

      <section v-if="preview.permissions.tools.length" data-testid="plugin-confirm-abilities">
        <p class="wb-sec">{{ pt('plugins.sec.abilities') }}<small class="paf-cnt">{{ countText('plugins.abilities.count', preview.permissions.tools.length) }}</small></p>
        <OpsTierPicker v-model="policy" :tools="preview.permissions.tools" />
      </section>

      <section v-if="connect.length" data-testid="plugin-confirm-connect">
        <p class="wb-sec">{{ siteText('plugins.connect.title', named) }}</p>
        <div class="wb-card paf-rows">
          <div v-for="m in connect" :key="m.id" class="wb-row paf-row"><span class="k">{{ pt(m.kind === 'oauth' ? 'plugins.connect.kind.oauth' : 'plugins.connect.kind.secret') }}</span><span class="v">{{ lt(m.label) }}<small v-for="(r, i) in recipientLines(named, m)" :key="i"><PhraseText :text="r.text" /></small></span></div>
        </div>
      </section>

      <section v-if="preview.permissions.hosts.length" data-testid="plugin-confirm-hosts">
        <p class="wb-sec">{{ pt('plugins.confirm.needs') }}</p>
        <div class="wb-card paf-rows">
          <div class="wb-row paf-row"><span class="k">{{ pt('plugins.row.hosts') }}</span><span class="v paf-hosts"><code v-for="h in preview.permissions.hosts" :key="h">{{ h }}</code></span></div>
        </div>
      </section>
    </div>
  </div>

  <PluginFoot>
    <span v-if="hint" class="pf-msg" :class="{ bad: failed }" :role="failed ? 'alert' : 'status'" :title="hint" data-testid="plugin-install-hint">{{ hint }}</span>
    <button v-if="step !== 'pick'" type="button" class="primary" :disabled="step !== 'confirm' || busy || !!blocker || left > 0 || (runKind === 'machine' && runOptions.length > 0 && (multi ? !picked.length : !machine)) || (runKind === 'all' && !machines?.length)" data-testid="plugin-install" @click="install">{{ installLabel }}</button>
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
.paf-skel { display: grid; gap: 14px; }
.paf-skel span { height: 72px; border-radius: 10px; background: var(--paper-3); }
.paf-unread { display: grid; justify-items: center; gap: 12px; padding: 48px 0; color: var(--ink-2); font-size: 13px; text-align: center; }
.paf-unread p { margin: 0; }
.paf-confirm section .wb-sec { margin-top: 20px; }
.paf-cnt { margin-left: 8px; font-weight: 400; color: var(--ink-faint); font-size: 12px; }
.paf-src { display: grid; grid-template-columns: 22px 1fr; gap: 10px; align-items: start; padding: 10px 14px; border-radius: 10px; border: 1px solid var(--line); background: var(--teal-wash); }
.paf-src[data-source='third_party'] { background: var(--gold-wash); border-color: var(--gold-line); }
.paf-src .paf-src-ico { margin-top: 2px; width: 18px; height: 18px; background: var(--teal-ink); }
.paf-src[data-source='third_party'] .paf-src-ico { background: var(--gold-ink); }
.paf-src b { display: block; font-size: 13px; }
.paf-src span span { font-size: 12.5px; color: var(--ink-2); line-height: 1.55; }
.paf-note { margin: 6px 2px 0; color: var(--ink-faint); font-size: 12px; line-height: 1.6; }
.paf-note.warn { color: var(--gold-ink); }
.paf-rows { background: var(--paper); }
.paf-row { grid-template-columns: 96px minmax(0, 1fr); padding-top: 10px; padding-bottom: 10px; }
.paf-row:hover { background: transparent; }
.paf-row .k { color: var(--ink-2); font-size: 12.5px; }
.paf-row .v { display: flex; flex-direction: column; gap: 2px; min-width: 0; font-size: 13px; }
.paf-row .v small { color: var(--ink-faint); font-size: 12px; }
.paf-hosts { flex-direction: row !important; flex-wrap: wrap; gap: 6px !important; }
.paf-hosts code { padding: 1px 8px; border-radius: 6px; background: var(--paper-3); font-size: 12px; }
</style>
