<script setup lang="ts">
// 设备页某台电脑的「编码工具」区：一行一家，装 / 升级 / 重试 / 改用云鸢维护的版本都在这里点。
// 状态与按钮只读 util/agentInstall 的 installView()（唯一投影处）；点下去走 POST /v1/machines/:id/agents/:agent/install。
// 离线的电脑整区折叠成一句话；窄处每行两层：第一层名称 + 按钮，第二层状态。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import AgentKeyRow from './agentKey/AgentKeyRow.vue'
import ConfirmDialog from './ConfirmDialog.vue'
import CustomAgentRows from './CustomAgentRows.vue'
import { useMachineActions } from '../composables/useMachineActions'
import { useAgentCatalog } from '../composables/useAgentCatalog'
import { installRows, installView, type InstallRow, type InstallView } from '../util/agentInstall'
import { splitTail } from '../util/cjkText'
import { locale, t } from '../i18n'
import type { Machine, SupportedAgent } from '../wire/view'

const props = withDefaults(defineProps<{ machine: Machine; heading?: boolean }>(), { heading: true })
const emit = defineEmits<{ upgrade: [] }>()
// 装好了、又带密钥状态的那一家（DeepSeek）在状态下面多一行密钥：与机器设置里同一个组件。
const hasKeyRow = (r: Row) => r.agent.installed !== false && (!!r.agent.keySupport || r.agent.keyResult?.code === 'none_needed')

const actions = useMachineActions()
const { catalog } = useAgentCatalog()

type Row = InstallRow
const rows = computed<Row[]>(() => installRows(props.machine, catalog.value))

// 点下去的同一刻这一行就转成「正在安装」且不可再点（乐观态），直到电脑上报的状态换了说法、请求没发成，
// 或超过 3 分钟（与 relay 的请求空窗一致）。点下去那一刻的状态记作基线，快照一旦换了说法就以快照为准。
const OPTIMISTIC_MS = 3 * 60 * 1000
const pending = ref<Record<string, string>>({})
const timers = new Map<string, ReturnType<typeof setTimeout>>()
const notes = ref<Record<string, string>>({})
const sig = (a: SupportedAgent) => `${a.install ?? ''}|${a.installState ?? ''}|${a.installed ? a.version ?? '' : '-'}`
function drop(key: string) {
  clearTimeout(timers.get(key))
  timers.delete(key)
  if (key in pending.value) {
    const next = { ...pending.value }
    delete next[key]
    pending.value = next
  }
}
watch(rows, (list) => {
  for (const r of list) {
    const base = pending.value[r.key]
    if (base !== undefined && sig(r.agent) !== base) drop(r.key)
  }
}, { flush: 'sync' })
onBeforeUnmount(() => timers.forEach((timer) => clearTimeout(timer)))

function viewOf(r: Row): InstallView {
  const v = installView(r.agent, props.machine, r.manageable)
  if (v.state !== 'installing' && pending.value[r.key] !== undefined && sig(r.agent) === pending.value[r.key]) {
    return { ...v, state: 'installing', action: null, offerManaged: false, progress: null, reasonKey: null, need: '', retryAt: 0 }
  }
  return v
}
const views = computed(() => rows.value.map((r) => ({ row: r, view: viewOf(r) })))

async function run(r: Row) {
  if (!r.manageable || !props.machine.online || viewOf(r).state === 'installing') return
  pending.value = { ...pending.value, [r.key]: sig(r.agent) }
  timers.set(r.key, setTimeout(() => drop(r.key), OPTIMISTIC_MS))
  notes.value = { ...notes.value, [r.key]: '' }
  try {
    await actions.installAgent(props.machine, r.agent.name)
  } catch (e) {
    drop(r.key)
    notes.value = { ...notes.value, [r.key]: e instanceof Error ? e.message : t('install.reason.fallback') }
  }
}

// 「改用云鸢维护的版本」先说清楚后果再确认：自己装的那份不动、登录状态照常。
const managedFor = ref<Row | null>(null)
function confirmManaged() {
  const r = managedFor.value
  managedFor.value = null
  if (r) void run(r)
}

function actionLabel(v: InstallView): string {
  return v.action === 'update' ? t('install.action.update') : v.action === 'retry' ? t('install.action.retry') : t('install.action.install')
}

const timeText = (ms: number) => new Date(ms).toLocaleTimeString(locale.value === 'en' ? 'en-US' : 'zh-CN', { hour: '2-digit', minute: '2-digit' })

// 状态那一行的话；失败时「没装成：原因」，磁盘不够时原因里带还需要多少。
function statusText(v: InstallView): string {
  switch (v.state) {
    case 'installing':
      return v.progress ? t('install.state.installing', { done: v.progress.done, total: v.progress.total }) : t('install.state.installingNoSize')
    case 'installed':
      return v.selfInstalled ? (v.version ? t('install.state.selfInstalled', { version: v.version }) : t('install.state.selfInstalledNoVersion')) : t('install.state.installed', { version: v.version })
    case 'updateAvailable':
      return t('install.state.updateAvailable', { version: v.lockedVersion })
    case 'failed':
      return t('install.state.failed', { reason: v.reasonKey ? t(v.reasonKey, { need: v.need }) : t('install.reason.fallback') })
    default:
      return t('install.state.notInstalled')
  }
}
const progressPct = (v: InstallView, r: Row) => {
  const p = r.agent.installProgress
  return v.progress && p && p.totalBytes > 0 ? Math.min(100, Math.round((p.doneBytes / p.totalBytes) * 100)) : 0
}
// 升级时正在进行的对话不受影响：有可升级或正在升级的一家时在底下说一句。
const showKept = computed(() => views.value.some(({ view }) => view.state === 'updateAvailable' || (view.state === 'installing' && view.version !== '')))
</script>

<template>
  <section class="ail" data-testid="agent-install-list">
    <p v-if="heading" class="ail-h">{{ t('install.section') }}</p>
    <p v-if="!machine.online" class="ail-offline" data-testid="ail-offline">{{ t('install.offline') }}</p>
    <template v-else>
      <ul class="ail-list">
        <li v-for="{ row, view } in views" :key="row.key" class="ail-row" :data-vendor="row.key" :data-state="view.state" :data-testid="`ail-row-${row.key}`">
          <span class="ail-name" :title="row.display">{{ row.display }}</span>
          <span class="ail-acts">
            <button
              v-if="view.action"
              type="button"
              class="wb-btn"
              :class="{ primary: view.action !== 'retry' }"
              :data-testid="`ail-action-${row.key}`"
              @click="run(row)"
            >{{ actionLabel(view) }}</button>
            <button
              v-else-if="view.offerManaged"
              type="button"
              class="wb-btn"
              :data-testid="`ail-managed-${row.key}`"
              @click="managedFor = row"
            >{{ t('install.action.useManaged') }}</button>
          </span>
          <span class="ail-st" :class="{ bad: view.state === 'failed' }" role="status" :data-testid="`ail-state-${row.key}`">
            <i v-if="view.state === 'installing'" class="ail-spin" aria-hidden="true"></i>
            <span class="ail-txt"><template v-for="[head, tail] in [splitTail(statusText(view))]" :key="head + tail">{{ head }}<span class="nw">{{ tail }}</span></template></span>
          </span>
          <span v-if="view.state === 'installing' && view.progress" class="ail-bar" aria-hidden="true"><b :style="{ width: progressPct(view, row) + '%' }"></b></span>
          <span v-if="view.state === 'failed' && view.retryAt" class="ail-sub" :data-testid="`ail-retry-${row.key}`">{{ t('install.retryAt', { time: timeText(view.retryAt) }) }}</span>
          <span v-if="notes[row.key]" class="ail-sub bad" role="status" :data-testid="`ail-note-${row.key}`">{{ notes[row.key] }}</span>
          <div v-if="hasKeyRow(row)" class="ail-key" :data-testid="`ail-key-${row.key}`">
            <AgentKeyRow :agent="row.agent" :machine-id="machine.id" @upgrade="emit('upgrade')" />
          </div>
        </li>
      </ul>
      <p v-if="showKept" class="ail-kept" data-testid="ail-kept">{{ t('install.note.runningKept') }}</p>
    </template>
    <!-- 自己添加的智能体：离线时入口也在，只是置灰并说明原因。 -->
    <CustomAgentRows :machine="machine" />
    <!-- 右栏在窄屏是带位移的抽屉，固定定位的弹框会被它框住：挂到 body 上。 -->
    <Teleport to="body">
      <ConfirmDialog
        :open="!!managedFor"
        :title="t('install.action.useManaged')"
        :message="managedFor ? t('install.note.useManaged', { name: managedFor.display }) : ''"
        :confirm-label="t('install.action.useManaged')"
        @confirm="confirmManaged"
        @cancel="managedFor = null"
      />
    </Teleport>
  </section>
</template>

<style scoped>
.ail { margin: 14px 0 0; container-type: inline-size; }
.ail-h { margin: 0 0 8px; font-size: 11px; font-weight: 600; letter-spacing: .1em; color: var(--ink-faint); }
.ail-offline { margin: 0; font-size: 12.5px; line-height: 1.6; color: var(--ink-faint); text-wrap: pretty; overflow-wrap: anywhere; }
.ail-list { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; }
/* 每行两层：第一层名称 + 按钮，第二层状态（宽处名称与状态并排）。 */
.ail-row { display: grid; grid-template-columns: minmax(0, 1fr) auto; column-gap: 10px; row-gap: 2px; align-items: center; padding: 9px 0; border-top: 1px solid var(--line-2); min-width: 0; }
.ail-row:first-child { border-top: 0; }
.ail-name { grid-column: 1; min-width: 0; font-size: 13.5px; font-weight: 600; color: var(--ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ail-acts { grid-column: 2; grid-row: 1; display: flex; justify-content: flex-end; min-width: 0; }
.ail-acts .wb-btn { white-space: normal; text-align: center; max-width: 100%; line-height: 1.35; padding: 5px 11px; }
.ail-st { grid-column: 1 / -1; display: flex; align-items: baseline; gap: 6px; min-width: 0; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); text-wrap: pretty; overflow-wrap: anywhere; }
.ail-st.bad { color: var(--warn-ink, #b7791f); }
.ail-sub { grid-column: 1 / -1; font-size: 12px; line-height: 1.6; color: var(--ink-faint); text-wrap: pretty; overflow-wrap: anywhere; }
.ail-sub.bad { color: var(--warn-ink, #b7791f); }
.ail-key { grid-column: 1 / -1; min-width: 0; font-size: 12.5px; line-height: 1.6; }
.ail-bar { grid-column: 1 / -1; display: block; height: 4px; border-radius: 2px; background: var(--paper-3); overflow: hidden; }
.ail-bar b { display: block; height: 100%; background: var(--azure); border-radius: 2px; transition: width .3s; }
.ail-kept { margin: 8px 0 0; font-size: 12px; line-height: 1.6; color: var(--ink-faint); text-wrap: pretty; overflow-wrap: anywhere; }
.ail-txt { min-width: 0; }
.nw { white-space: nowrap; }
.ail-spin { flex: none; width: 11px; height: 11px; border: 2px solid var(--line); border-top-color: var(--azure); border-radius: 50%; animation: ail-rot .9s linear infinite; align-self: center; }
@keyframes ail-rot { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .ail-spin { animation: none; } }
/* 宽处名称列固定宽度，状态与它并排在第一层。 */
@container (min-width: 420px) {
  .ail-row { grid-template-columns: 9.5rem minmax(0, 1fr) auto; }
  .ail-acts { grid-column: 3; }
  .ail-st { grid-column: 2; grid-row: 1; }
  .ail-sub, .ail-bar { grid-column: 2 / 3; }
  .ail-key { grid-column: 2 / -1; }
}
</style>
