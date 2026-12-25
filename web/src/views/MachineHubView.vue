<script setup lang="ts">
// 只列电脑的设备页（个人版的 /devices）：左栏按系统 / 状态筛选，中间电脑卡片，右栏详情与动作。
// 版式与公网设备页（DeviceHubView）的电脑部分一致，样式同一份（deviceHub.css）；动作全部是核心现有的弹框。
// 深链与公网页同一套：?machine=<id> 选中；&upgrade=1 弹更新；&files=1 开文件；&section=tools 开「编码工具」。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { storeToRefs } from 'pinia'
import { t, tn } from '../i18n'
import { useFitViewportHeight } from '../composables/useFitViewportHeight'
import { visibleModalOpen } from '../composables/useModalOpen'
import { toast } from '../composables/useToast'
import { orderMachineAgents, useFleetStore } from '../stores/fleet'
import { usePurposesStore } from '../stores/purposes'
import { useMachineRestartStore } from '../stores/machineRestart'
import { humanBytes, humanLastSeen, humanOnlineFor } from '../util/format'
import { copyText } from '../util/clipboard'
import { INSTALL_SECTION_QUERY } from '../util/agentInstall'
import type { BasicsField } from '../util/machineDefaults'
import { machineDispatchable, purposeLabel, purposeShown, purposeTone, purposesOf, type PurposeShown } from '../util/machinePurpose'
import { machineUpdateAsideLine, machineUpdateBadge, machineUpgradeBadge, machineUpgradeDetail, machineUpgradeFailureLine, type MachineUpdateBadge, type MachineUpgradeBadge } from '../util/machineUpgrade'
import type { MachineUpdateMode } from '../api/machineUpdate'
import type { DiskMetric, Machine, MachinePurpose } from '../wire/view'
import { markSrc } from '../components/devices/deviceKindMarks'
import OverflowTags, { type TagItem } from '../components/ui/OverflowTags.vue'
import OpenShellButton from '../components/devices/OpenShellButton.vue'
import ServerHub from '../components/devices/ServerHub.vue'
import { listSSHServers } from '../api/sshServers'
import type { SSHServerList } from '../wire/sshServers'
import KSelect from '../components/ui/KSelect.vue'
import DeviceActivate from '../components/DeviceActivate.vue'
import OnboardModal from '../components/OnboardModal.vue'
import AgentToolsSummary from '../components/AgentToolsSummary.vue'
import DeviceMachineMenu from '../components/DeviceMachineMenu.vue'
import MachineSettingsModal from '../components/MachineSettingsModal.vue'
import MachineUpdateDialog from '../components/MachineUpdateDialog.vue'
import MachineSessionsDialog from '../components/MachineSessionsDialog.vue'
import MachineBasicsDialog from '../components/MachineBasicsDialog.vue'
import MachineFilesDialog from '../components/MachineFilesDialog.vue'
import MachineRestartDialog from '../components/MachineRestartDialog.vue'
import MachineRestartLine from '../components/MachineRestartLine.vue'
import MachineRemoveDialog from '../components/MachineRemoveDialog.vue'
import MachineMergeDialog from '../components/MachineMergeDialog.vue'
import PurposePicker from '../components/PurposePicker.vue'

type OsKey = 'linux' | 'windows' | 'macos' | 'other'
const OSES: { key: Exclude<OsKey, 'other'>; label: string }[] = [
  { key: 'linux', label: 'Linux' },
  { key: 'windows', label: 'Windows' },
  { key: 'macos', label: 'macOS' },
]
const osOf = (m: Machine): OsKey => (m.os === 'linux' ? 'linux' : m.os === 'windows' ? 'windows' : m.os === 'darwin' ? 'macos' : 'other')
const osLabel = (k: OsKey) => OSES.find((o) => o.key === k)?.label ?? ''

const router = useRouter()
const route = useRoute()
const fleet = useFleetStore()
const { activeMachines, replacedMachines, synced } = storeToRefs(fleet)

// ── 电脑卡片的数据（占用 ≥ HOT_PERCENT 标红，磁盘按单块盘判断）──
const HOT_PERCENT = 85
interface ResRow { key: string; label: string; pct: number; hot: boolean; tip?: string; tail?: string }
interface CardUpdate { kind: string; cls: string; mode: MachineUpdateMode | null; text: string; title: string; target: string }
function cardUpdate(update: MachineUpdateBadge | null, upgrade: MachineUpgradeBadge | null, pending: string): CardUpdate | null {
  if (update && !upgrade) {
    const act = update.open !== null && (update.kind === 'busy' || update.kind === 'idle' || update.kind === 'held')
    return { kind: update.kind, cls: update.cls, mode: update.open, text: act ? t(update.kind === 'held' ? 'dev.update.act.latest' : 'dev.update.card.act') : update.short, title: update.label, target: act ? pending : '' }
  }
  if (pending) return { kind: 'legacy', cls: '', mode: null, text: t('dev.updateTo', { v: pending }), title: t('dev.updateTo', { v: pending }), target: '' }
  return null
}
function upgradeBtnLabel(p: Pc): string {
  switch (p.card?.kind) {
    case 'held': return t('dev.update.act.latest')
    case 'scheduled': return t('dev.update.act.cancel')
    case 'busy':
    case 'idle': return t('dev.update.menu')
    default: return t('dev.act.upgrade')
  }
}
interface Pc {
  m: Machine
  id: string
  name: string
  os: OsKey
  host: string
  online: boolean
  retired: boolean
  upgrade: MachineUpgradeBadge | null
  card: CardUpdate | null
  running: number | null
  agents: string[]
  purposes: MachinePurpose[]
  shown: PurposeShown
  version: string
  pending: string
  since: string
  res: ResRow[]
  disks: DiskMetric[]
}
// 电脑报什么版本就写什么版本：候选版的后缀也写出来，与「关于」页一致。
const verText = (v?: string) => (v ? (v.startsWith('v') ? v : `v${v}`) : '')
const clampPct = (v: number) => Math.min(100, Math.max(0, Number.isFinite(v) ? v : 0))
const diskTip = (d: DiskMetric) => `${d.mount}${d.label ? ` ${d.label}` : ''} · ${Math.round(clampPct(d.usedPercent))}% · ${humanBytes(d.usedBytes)} / ${humanBytes(d.totalBytes)}`
function resOf(m: Machine): { res: ResRow[]; disks: DiskMetric[] } {
  const x = m.metrics
  if (!m.online || !x) return { res: [], disks: [] }
  const disks = (x.disks ?? []).filter((d) => d.mount)
  const worst = disks.reduce<DiskMetric | undefined>((a, d) => (!a || d.usedPercent > a.usedPercent ? d : a), undefined)
  const diskPct = worst ? worst.usedPercent : x.diskUsedPercent
  const row = (key: string, label: string, v: number, tip?: string): ResRow => ({ key, label, pct: clampPct(v), hot: v >= HOT_PERCENT, tip })
  return {
    res: [
      row('cpu', t('card.cpu'), x.cpuPercent),
      row('mem', t('card.mem'), x.memUsedPercent),
      { ...row('disk', t('card.disk'), diskPct, disks.length > 1 ? disks.map(diskTip).join('\n') : undefined), tail: disks.length > 1 && worst ? worst.mount : undefined, hot: disks.length ? disks.some((d) => d.usedPercent >= HOT_PERCENT) : diskPct >= HOT_PERCENT },
    ],
    disks,
  }
}
const toPc = (m: Machine): Pc => {
  const update = machineUpdateBadge(m)
  const upgrade = machineUpgradeBadge(m)
  const pending = m.owned !== false && m.online ? verText(m.upgradePendingTarget) : ''
  return {
    ...resOf(m),
    m,
    id: m.id,
    name: m.displayName || m.hostname || m.id,
    os: osOf(m),
    host: m.hostname && m.hostname !== (m.displayName || m.hostname) ? m.hostname : '',
    online: m.online,
    retired: !!m.retired,
    upgrade,
    card: cardUpdate(update, upgrade, pending),
    running: m.upgradeBlockersKnown ? (m.upgradeBlockers ?? []).length : null,
    agents: orderMachineAgents(m).filter((a) => a.installed !== false).map((a) => a.name),
    purposes: purposesOf(m),
    shown: purposeShown(m),
    version: verText(m.daemonVersion),
    pending,
    since: humanLastSeen(m.offlineSince || m.lastSeen),
  }
}
const byPcOrder = (a: Pc, b: Pc) => Number(b.online) - Number(a.online) || (b.running ?? 0) - (a.running ?? 0) || a.name.localeCompare(b.name)
// 已停用的记录和同名离线的旧记录单独归在「可能是被替换的旧电脑」一组。
const replacedIds = computed(() => new Set(replacedMachines.value.map((m) => m.id)))
const pcs = computed<Pc[]>(() => activeMachines.value.filter((m) => !replacedIds.value.has(m.id)).map(toPc).sort(byPcOrder))
const replacedPcs = computed<Pc[]>(() => replacedMachines.value.map(toPc).sort(byPcOrder))
const allPcs = computed(() => [...pcs.value, ...replacedPcs.value])
const successorOf = (p: Pc) => (p.m.hostname ? activeMachines.value.find((x) => x.online && x.hostname === p.m.hostname) : undefined)

// ── 筛选：左栏单选（全部 / 系统 / 状态），页头的用途多选与它叠加 ──
type FK = 'all' | 'os' | 'state'
const shellEl = ref<HTMLElement | null>(null)
useFitViewportHeight(shellEl)
const view = ref<'pcs' | 'servers'>('pcs')
const f = ref<{ k: FK; v: string }>({ k: 'all', v: '' })
const purSel = ref<string[]>([])
const isF = (k: FK, v = '') => view.value === 'pcs' && f.value.k === k && f.value.v === v && (k !== 'all' || !purSel.value.length)
const pickF = (k: FK, v = '') => {
  view.value = 'pcs'
  f.value = { k, v }
  if (k === 'all') purSel.value = []
}
const purposes = usePurposesStore()
const hasPurpose = (p: Pc, v: string) => (v === 'none' || v === 'unknown' ? p.shown === v : p.purposes.some((x) => x.id === v))
const pcMatches = (p: Pc) =>
  (f.value.k !== 'os' || p.os === f.value.v) &&
  (f.value.k !== 'state' || (f.value.v === 'on') === p.online) &&
  (!purSel.value.length || purSel.value.some((v) => hasPurpose(p, v)))
const shownPcs = computed(() => pcs.value.filter(pcMatches))
const replacedOpen = ref(true)
const shownReplaced = computed(() => replacedPcs.value.filter(pcMatches))
const purposeCount = (v: string) => pcs.value.filter((p) => hasPurpose(p, v)).length
const purposeRows = computed(() => [
  ...purposes.purposes.map((x) => ({ v: x.id, label: purposeLabel(x), n: purposeCount(x.id) })),
  { v: 'none', label: t('pur.none'), n: purposeCount('none') },
  ...(purposeCount('unknown') > 0 ? [{ v: 'unknown', label: t('dev.kind.unknown'), n: purposeCount('unknown') }] : []),
])
const purposeOptions = computed(() => purposeRows.value.map((r) => ({ value: r.v, label: r.label, sub: String(r.n) })))
const purposeTags = (p: Pc): TagItem[] =>
  p.shown === 'unknown'
    ? [{ key: 'unknown', label: t('dev.kind.unknown'), tone: 'unknown' }]
    : p.purposes.length
      ? p.purposes.map((x) => ({ key: x.id, label: purposeLabel(x), tone: purposeTone(x) }))
      : [{ key: 'none', label: t('pur.none'), tone: 'none' }]
const agentTags = (names: string[]): TagItem[] => names.map((n) => ({ key: n, label: n }))
watch(purposeRows, (rows) => {
  const live = new Set(rows.map((r) => r.v))
  if (purSel.value.some((v) => !live.has(v))) purSel.value = purSel.value.filter((v) => live.has(v))
})
onMounted(() => void purposes.load())
watch(() => purposes.signature, () => void purposes.load())
const purAt = ref<{ machine: Machine; anchor: HTMLElement } | null>(null)
function openPurpose(m: Machine, el: HTMLElement) {
  purAt.value = purAt.value?.machine.id === m.id && purAt.value.anchor === el ? null : { machine: m, anchor: el }
}

const total = computed(() => pcs.value.length)
const onlineN = computed(() => pcs.value.filter((p) => p.online).length)
const offlineN = computed(() => total.value - onlineN.value)
const runningN = computed(() => pcs.value.reduce((n, p) => n + (p.running ?? 0), 0))
const osCount = (k: OsKey) => pcs.value.filter((p) => p.os === k).length

// ── 「服务器」分组：按 GET /ssh-servers 探测，404 或这项能力没开就不显示 ──
const serversProbe = ref<SSHServerList | null>(null)
const serverHub = ref<InstanceType<typeof ServerHub> | null>(null)
const serversOn = computed(() => !!serversProbe.value)
onMounted(async () => {
  try {
    serversProbe.value = await listSSHServers()
  } catch {
    serversProbe.value = null // 404 或这项能力没开：不显示分组
  }
})
function pickServers() {
  view.value = 'servers'
}

const focusedServerId = computed(() => typeof route.query.server === 'string' ? route.query.server : '')
watch([serversOn, focusedServerId], ([available, id]) => {
  if (available && id) pickServers()
}, { immediate: true })
function clearServerIntent(id: string) {
  if (focusedServerId.value !== id) return
  const { server: _server, ...query } = route.query
  void router.replace({ path: route.path, query })
}

// ── 选中与深链 ──
const selKey = ref('')
const visible = computed(() => [...shownPcs.value, ...(replacedOpen.value ? shownReplaced.value : [])].map((p) => p.id))
const liveMachine = (m: Machine): Machine => fleet.machines.find((x) => x.id === m.id) ?? m
const updateFor = ref<{ machine: Machine; mode?: MachineUpdateMode } | null>(null)
const wantMachine = ref('')
const wantUpgrade = ref(false)
const wantTools = ref(false)
const filesMachine = ref('')
const onboardOpen = ref(false)
const toolsSummary = ref<InstanceType<typeof AgentToolsSummary> | null>(null)
function takeIntent(q: Record<string, unknown> | undefined) {
  const machine = typeof q?.machine === 'string' ? q.machine : ''
  if (machine) {
    wantMachine.value = machine
    selKey.value = machine
    if (q?.upgrade === '1') wantUpgrade.value = true
    if (q?.files === '1') filesMachine.value = machine
    if (q?.section === INSTALL_SECTION_QUERY) wantTools.value = true
  }
  // 一次性意图读完就从地址栏抹掉，刷新 / 后退不再重复弹。
  if (q && (q.upgrade !== undefined || q.files !== undefined || q.section !== undefined)) {
    const { upgrade: _u, files: _f, section: _s, ...rest } = q
    void router.replace({ path: route.path, query: rest as Record<string, string> })
  }
}
watch(() => route.query, (q) => takeIntent(q), { immediate: true })
watch([pcs, replacedPcs, synced, wantMachine, wantUpgrade], () => {
  const id = wantMachine.value
  if (id && replacedPcs.value.some((p) => p.id === id)) replacedOpen.value = true
  if (id && selKey.value === id && allPcs.value.some((p) => p.id === id) && !visible.value.includes(id)) pickF('all')
  if (wantUpgrade.value && synced.value) {
    wantUpgrade.value = false
    const m = allPcs.value.find((p) => p.id === id)?.m
    if (m && m.owned !== false) updateFor.value = { machine: m }
  }
}, { immediate: true })
const curId = computed(() => (visible.value.includes(selKey.value) ? selKey.value : visible.value[0] ?? ''))
const curPc = computed(() => allPcs.value.find((p) => p.id === curId.value))
watch([wantTools, curPc, synced], async () => {
  if (!wantTools.value || !synced.value) return
  wantTools.value = false
  if (!curPc.value) return
  await nextTick()
  asideOpen.value = true
  await nextTick()
  toolsSummary.value?.openDialog()
}, { immediate: true, flush: 'post' })
function pick(p: Pc) {
  selKey.value = p.id
  asideOpen.value = true
}

// ── 右栏 ──
const asideUpdateLine = computed(() => {
  const m = curPc.value?.m
  const failure = m && m.owned !== false ? machineUpgradeFailureLine(m) : ''
  if (failure) return failure
  const line = m && m.owned !== false ? machineUpdateAsideLine(m) : null
  if (!line) return ''
  const n = line.params.n
  return typeof n === 'number' ? tn(line.key, n) : t(line.key, line.params)
})
function askUpdate(m: Machine, mode: MachineUpdateMode | null, e: Event) {
  if (!mode) return
  e.stopPropagation()
  e.preventDefault()
  updateFor.value = { machine: m, mode }
}
const onlineFor = computed(() => humanOnlineFor(curPc.value?.m.connectedAt))
function midEllipsis(path: string, max = 26): string {
  if (path.length <= max) return path
  const head = Math.ceil((max - 1) * 0.4)
  return `${path.slice(0, head)}…${path.slice(path.length - (max - 1 - head))}`
}
async function copyPath(path: string) {
  if (await copyText(path)) toast(t('common.copied'))
}
const asideRes = computed(() => (curPc.value ? curPc.value.res.filter((x) => x.key !== 'disk' || !curPc.value!.disks.length) : []))
function usedOfTotal(d: DiskMetric): string {
  const u = humanBytes(d.usedBytes)
  const tot = humanBytes(d.totalBytes)
  const ui = u.lastIndexOf(' ')
  return u.slice(ui + 1) === tot.slice(tot.lastIndexOf(' ') + 1) ? `${u.slice(0, ui)} / ${tot}` : `${u} / ${tot}`
}
function shortMount(mount: string): string {
  if (/^[A-Za-z]:/.test(mount) || mount === '/') return mount
  return mount.replace(/[\\/]+$/, '').split(/[\\/]/).pop() || mount
}
const canEdit = computed(() => !!curPc.value && curPc.value.m.owned !== false)
const editField = ref<BasicsField | null>(null)
watch(curId, () => { editField.value = null })

// ── 动作 ──
function enterSessions(p: Pc) {
  fleet.select(p.id)
  void router.push({ path: '/actions', query: { machine: p.id } })
}
const settingsMachineId = ref('')
const sessFor = ref<Pc | null>(null)
const restarts = useMachineRestartStore()
const restarting = (id: string) => ['restarting', 'draining'].includes(restarts.runs[id]?.phase ?? '')
const restartFor = ref<Machine | null>(null)
const removeFor = ref<Machine | null>(null)
const mergeFor = ref<Machine | null>(null)
const menu = ref<{ open: boolean; x: number; y: number; machine: Machine | null }>({ open: false, x: 0, y: 0, machine: null })
function openMenu(m: Machine, e: MouseEvent) {
  menu.value = { open: true, x: e.clientX, y: e.clientY, machine: m }
}
function openMenuAt(m: Machine, e: MouseEvent) {
  const r = (e.currentTarget as HTMLElement).getBoundingClientRect()
  menu.value = { open: true, x: r.left, y: r.bottom + 4, machine: m }
}
const isOld = (p: Pc) => p.retired || replacedIds.value.has(p.id)
function oldNote(p: Pc): string {
  if (p.retired) return t('mi.aside.retiredNote')
  const s = successorOf(p)
  return s ? t('mi.aside.replacedNote', { name: s.displayName || s.hostname || s.id }) : t('mi.aside.replacedNoteBare')
}
function upgradeFromSettings() {
  const m = fleet.machines.find((x) => x.id === settingsMachineId.value)
  settingsMachineId.value = ''
  if (m) updateFor.value = { machine: m }
}

// ── 窄宽度（≤860）详情是右侧抽屉 ──
const asideOpen = ref(false)
function onAsideKey(e: KeyboardEvent) {
  if (e.key !== 'Escape' || !asideOpen.value || visibleModalOpen()) return
  asideOpen.value = false
}
onMounted(() => window.addEventListener('keydown', onAsideKey))
onBeforeUnmount(() => window.removeEventListener('keydown', onAsideKey))

// 还没有电脑：空态教你接入，右栏不占位。
const noDevices = computed(() => synced.value && !pcs.value.length && !replacedPcs.value.length)
</script>

<template>
  <div ref="shellEl" class="wb-shell" :class="{ 'with-aside': !noDevices && view === 'pcs' }" data-testid="devices-view">
    <aside class="wb-list">
      <div v-rail class="wb-list-scroll">
        <div class="wb-rail-head"><b>{{ t('dev.f.pc') }}</b><span>{{ t('dev.rail.online', { n: onlineN }) }}</span></div>
        <div class="dv-fgrp">
          <button type="button" class="wb-item dv-f" :class="{ on: isF('all') }" data-testid="dev-f-all" @click="pickF('all')"><span class="wb-item-name"><i class="wb-ico dv-f-mark" data-mark="computer" :style="markSrc('computer')" aria-hidden="true"></i><b>{{ t('dev.f.all') }}</b><span class="cnt">{{ total }}</span></span></button>
        </div>
        <p class="wb-group">{{ t('dev.group.os') }}</p>
        <div class="dv-fgrp">
          <button v-for="o in OSES" :key="o.key" type="button" class="wb-item dv-f" :class="{ on: isF('os', o.key) }" :data-testid="`dev-f-${o.key}`" @click="pickF('os', o.key)">
            <span class="wb-item-name"><b>{{ o.label }}</b><span class="cnt">{{ osCount(o.key) }}</span></span>
          </button>
        </div>
        <p class="wb-group">{{ t('dev.group.state') }}</p>
        <div class="dv-fgrp">
          <button type="button" class="wb-item dv-f" :class="{ on: isF('state', 'on') }" data-testid="dev-f-on" @click="pickF('state', 'on')"><span class="wb-item-name"><span class="wb-dot"></span><b>{{ t('devices.online') }}</b><span class="cnt">{{ onlineN }}</span></span></button>
          <button type="button" class="wb-item dv-f" :class="{ on: isF('state', 'off') }" data-testid="dev-f-off" @click="pickF('state', 'off')"><span class="wb-item-name"><span class="wb-dot" data-state="off"></span><b>{{ t('devices.offline') }}</b><span class="cnt">{{ offlineN }}</span></span></button>
        </div>
        <div v-if="serversOn" class="dv-fgrp dv-srv-grp">
          <button type="button" class="wb-item dv-f" :class="{ on: view === 'servers' }" data-testid="dev-f-servers" @click="pickServers"><span class="wb-item-name"><i class="wb-ico dv-f-mark" data-mark="cloud_server" :style="markSrc('cloud_server')" aria-hidden="true"></i><b>{{ t('sshsrv.group') }}</b></span></button>
        </div>
      </div>
    </aside>

    <section class="wb-main">
      <header class="wb-main-head dv-head">
        <h2>{{ view === 'servers' ? t('sshsrv.group') : t('devices.title') }}</h2>
        <template v-if="view === 'pcs'">
        <span class="wb-faint" data-testid="dev-summary">{{ tn('dev.summary', runningN, { online: onlineN, running: runningN }) }}</span>
        <KSelect
          v-model="purSel" class="dv-pf" :options="purposeOptions" multiple variant="pill" icon="tag" :prefix="`${t('pur.filter.label')}：`"
          :placeholder="t('pur.filter.all')" :label="t('pur.filter.label')" :clear-label="t('pur.filter.clear')" :summary="(n) => t('pur.filter.n', { n })"
          testid="dev-purpose-filter"
        />
        <span class="r dv-add">
          <button type="button" class="wb-btn primary dv-add-btn" data-testid="dev-add" aria-haspopup="dialog" @click="onboardOpen = true">{{ t('dev.addComputer') }}</button>
        </span>
        </template>
        <!-- 服务器视图：「添加服务器」与「添加电脑」同一位置、同一样式。 -->
        <span v-else class="r dv-add">
          <button type="button" class="wb-btn primary dv-add-btn" data-testid="ssh-add" aria-haspopup="dialog" @click="serverHub?.add()">{{ t('sshsrv.add') }}</button>
        </span>
      </header>
      <div class="wb-main-body" :class="{ 'dv-srv-body': view === 'servers' }">
        <ServerHub v-if="view === 'servers'" ref="serverHub" hide-add :initial="serversProbe ?? undefined"
          :focus-id="focusedServerId" @focused="clearServerIntent" />
        <template v-else>
        <!-- 还没有电脑：教你装接入程序、等它连进来。 -->
        <DeviceActivate v-if="noDevices" @guide="onboardOpen = true" />

        <template v-if="pcs.length || !synced">
          <p v-if="!synced && !pcs.length" class="wb-faint">{{ t('devices.loading') }}</p>
          <TransitionGroup tag="div" name="dv" class="dv-grid">
            <div
              v-for="p in shownPcs" :key="p.id" role="button" tabindex="0" class="dv-card pc" :data-os="p.os" data-testid="dev-pc"
              :class="{ off: !p.online && p.upgrade?.kind !== 'upgrading', on: curId === p.id }" @click="pick(p)" @keydown.enter.self.prevent="pick(p)" @keydown.space.self.prevent="pick(p)" @contextmenu.prevent="selKey = p.id; openMenu(p.m, $event)"
            >
              <span class="dv-h">
                <span class="dv-ic" data-mark="computer"><i class="wb-ico" :style="markSrc('computer')"></i></span>
                <span class="dv-id"><b>{{ p.name }}</b><small>{{ [osLabel(p.os), p.host].filter(Boolean).join(' · ') }}</small></span>
                <OpenShellButton :target="{ kind: 'device', machineId: p.id }" />
              </span>
              <span class="dv-state" :class="{ busy: p.online && !!p.running }">
                <span class="wb-dot" :data-state="p.upgrade?.kind === 'upgrading' ? 'running' : !p.online ? 'off' : p.running ? 'running' : undefined"></span>
                <span class="st-t">
                  <template v-if="restarting(p.id)">{{ t('restart.line.restarting') }}</template>
                  <template v-else-if="p.upgrade?.kind === 'upgrading'"><span data-testid="dev-pc-upgrade" :data-kind="p.upgrade.kind" :title="machineUpgradeDetail(p.m)">{{ p.upgrade.label }}</span></template>
                  <template v-else-if="!p.online">{{ p.since ? t('dev.offlineSince', { ago: p.since }) : t('devices.offline') }}</template>
                  <template v-else-if="p.running"><span class="dv-sess-link" role="button" tabindex="0" :aria-label="t('dev.sess.viewAria')" data-testid="dev-pc-sessions" @click.stop="sessFor = p" @keydown.enter.stop.prevent="sessFor = p" @keydown.space.stop.prevent="sessFor = p"><b>{{ p.running }}</b>{{ tn('dev.running', p.running) }}</span></template>
                  <template v-else-if="p.running === 0">{{ t('dev.idle') }}</template>
                  <template v-else>{{ t('devices.online') }}</template>
                </span>
                <span v-if="p.upgrade && p.upgrade.kind !== 'upgrading'" class="dv-upstate" :class="p.upgrade.cls" data-testid="dev-pc-upgrade" :data-kind="p.upgrade.kind" :title="machineUpgradeDetail(p.m)">{{ p.upgrade.label }}</span>
              </span>
              <OverflowTags v-if="p.agents.length" :items="agentTags(p.agents)" :label="t('dev.kv.agents')" testid="dev-pc-agents" />
              <span v-else class="dv-noagent">{{ t('dev.noAgent') }}</span>
              <span v-if="p.online && p.m.metrics?.fileDescriptors?.nearLimit" class="dv-fd-warning" data-testid="dev-fd-warning" role="status">{{ t('dev.filesNearLimit') }}</span>
              <span class="dv-res" :class="{ ghost: !p.res.length }" :data-testid="p.res.length ? 'dev-pc-res' : undefined" :aria-hidden="p.res.length ? undefined : 'true'">
                <span v-for="r in p.res" :key="r.key" class="dv-r" :class="{ hot: r.hot }" :data-k="r.key" :title="r.tip">
                  <em>{{ r.label }}</em><i class="bar"><b :style="{ width: r.pct + '%' }"></b></i><u><s v-if="r.tail">{{ r.tail }}</s>{{ Math.round(r.pct) }}%</u>
                </span>
              </span>
              <span class="dv-foot" :class="{ upd: !!p.card }"><span>{{ p.version }}</span><span
                v-if="p.card" class="dv-up dv-upd" :class="[p.card.cls, { act: !!p.card.mode }]" data-testid="dev-pc-update" :data-kind="p.card.kind" :title="p.card.title"
                :role="p.card.mode ? 'button' : undefined" :tabindex="p.card.mode ? 0 : undefined" :aria-label="p.card.mode ? p.card.title : undefined"
                @click="askUpdate(p.m, p.card.mode, $event)" @keydown.enter="askUpdate(p.m, p.card.mode, $event)" @keydown.space="askUpdate(p.m, p.card.mode, $event)"
              ><b>{{ p.card.text }}</b><i v-if="p.card.target" class="dv-upd-v"> · {{ p.card.target }}</i></span><OverflowTags
                class="dv-purs" :items="purposeTags(p)" clickable align="end" :label="t('dev.kv.kind')" testid="dev-pc-kind" @pick="(_k, el) => openPurpose(p.m, el)"
              /></span>
            </div>
          </TransitionGroup>
          <p v-if="synced && pcs.length && !shownPcs.length" class="dv-empty">{{ t('dev.noneMatchPc') }}</p>
        </template>

        <!-- 同名离线的旧记录、重装时停用的记录：单列一组，可移除或合并到新电脑。 -->
        <template v-if="shownReplaced.length">
          <div class="dv-sec dv-rep-h">
            <button type="button" class="dv-rep-toggle" data-testid="dev-replaced-toggle" :aria-expanded="replacedOpen" @click="replacedOpen = !replacedOpen">
              <span class="dv-rep-t">{{ t('mi.group.title') }}</span>
              <span class="dv-rep-n" data-testid="dev-replaced-count">{{ tn('mi.group.count', shownReplaced.length) }}</span>
              <span class="dv-rep-act">{{ replacedOpen ? t('mi.group.collapse') : t('mi.group.expand') }}</span>
            </button>
          </div>
          <template v-if="replacedOpen">
            <p class="wb-faint dv-rep-hint" data-testid="dev-replaced-hint">{{ t('mi.group.hint') }}</p>
            <div class="dv-grid" data-testid="dev-replaced">
              <button
                v-for="p in shownReplaced" :key="p.id" type="button" class="dv-card pc off old" :data-os="p.os" data-testid="dev-replaced-card" :data-retired="p.retired || undefined"
                :class="{ on: curId === p.id }" @click="pick(p)" @contextmenu.prevent="selKey = p.id; openMenu(p.m, $event)"
              >
                <span class="dv-h">
                  <span class="dv-ic" data-mark="computer"><i class="wb-ico" :style="markSrc('computer')"></i></span>
                  <span class="dv-id"><b :title="p.name">{{ p.name }}</b><small>{{ [osLabel(p.os), p.host].filter(Boolean).join(' · ') }}</small></span>
                </span>
                <span class="dv-state">
                  <span class="wb-dot" data-state="off"></span>
                  <span class="st-t">{{ p.since ? t('dev.offlineSince', { ago: p.since }) : t('devices.offline') }}</span>
                </span>
                <span class="dv-foot"><span>{{ p.version }}</span><span class="dv-oldtag" :class="{ retired: p.retired }" data-testid="dev-replaced-tag">{{ p.retired ? t('mi.state.retired') : t('mi.state.replaced') }}</span></span>
              </button>
            </div>
          </template>
        </template>
        </template>
      </div>
    </section>

    <div v-if="asideOpen && view === 'pcs'" class="dv-scrim" aria-hidden="true" @click="asideOpen = false"></div>
    <aside v-if="!noDevices && view === 'pcs'" :key="curId" class="wb-aside dv-aside" :class="{ open: asideOpen }" data-testid="dev-aside">
      <button type="button" class="as-close" data-testid="dev-aside-close" :aria-label="t('dev.aside.close')" @click="asideOpen = false"><i class="wb-ico" style="--src: url(/icons/wb/close.svg)" aria-hidden="true"></i></button>
      <template v-if="curPc">
        <p class="as-h">
          <span data-testid="dev-name">{{ curPc.name }}</span>
          <button v-if="canEdit" type="button" class="as-edit" data-testid="dev-rename-btn" :title="t('fleet.rename')" :aria-label="t('fleet.rename')" aria-haspopup="dialog" @click="editField = 'name'"><i class="wb-ico" style="--src: url(/icons/wb/edit.svg)"></i></button>
          <button type="button" class="as-edit as-more-btn" data-testid="dev-menu-btn" :title="t('devMenu.more')" :aria-label="t('devMenu.more')" aria-haspopup="menu" @click="openMenuAt(curPc.m, $event)"><i class="wb-ico" style="--src: url(/icons/wb/more.svg)"></i></button>
        </p>
        <p class="as-st" data-testid="dev-as-state"><span class="wb-dot" :data-state="curPc.upgrade?.kind === 'upgrading' ? 'running' : curPc.online ? undefined : 'off'"></span>{{ curPc.upgrade?.kind === 'upgrading' ? curPc.upgrade.label : curPc.online ? t('devices.online') : (curPc.since ? t('dev.offlineSince', { ago: curPc.since }) : t('devices.offline')) }}<span v-if="curPc.upgrade && curPc.upgrade.kind !== 'upgrading'" class="dv-upstate" :class="curPc.upgrade.cls" data-testid="dev-as-upgrade" :data-kind="curPc.upgrade.kind" :title="machineUpgradeDetail(curPc.m)">{{ curPc.upgrade.label }}</span><span v-if="curPc.retired" class="dv-oldtag retired" data-testid="dev-as-retired">{{ t('mi.state.retired') }}</span></p>
        <MachineRestartLine class="as-restart" :machine-id="curPc.id" @how="restartFor = curPc.m" />
        <p v-if="isOld(curPc)" class="as-oldnote" data-testid="dev-old-note">{{ oldNote(curPc) }}</p>
        <p v-if="curPc.online && curPc.m.metrics?.fileDescriptors?.nearLimit" class="dv-fd-warning" data-testid="dev-fd-detail" role="status">{{ t('dev.filesNearLimit') }}</p>
        <dl class="as-kv">
          <template v-if="curPc.host"><dt>{{ t('dev.kv.host') }}</dt><dd>{{ curPc.host }}</dd></template>
          <dt>{{ t('dev.kv.os') }}</dt><dd>{{ osLabel(curPc.os) || '—' }}</dd>
          <dt>{{ t('dev.kv.version') }}</dt><dd>{{ curPc.version || '—' }}<template v-if="curPc.pending">{{ t('dev.kv.updatable', { v: curPc.pending }) }}</template><small v-if="asideUpdateLine" class="as-upd" data-testid="dev-aside-update-note">{{ asideUpdateLine }}</small></dd>
          <dt>{{ t('dev.kv.agents') }}</dt><dd><OverflowTags v-if="curPc.agents.length" :key="`ag:${curPc.id}`" :items="agentTags(curPc.agents)" :label="t('dev.kv.agents')" testid="dev-kv-agents" /><template v-else>{{ t('dev.none') }}</template></dd>
          <dt>{{ t('dev.kv.sessions') }}</dt><dd class="as-sess-dd" data-testid="dev-kv-sessions">
            <span v-if="curPc.running !== null">{{ curPc.running ? t('dev.kv.sessionsRunning', { n: curPc.running }) : t('dev.sess.noneShort') }}</span>
            <button v-if="curPc.running !== 0" type="button" class="as-view" :aria-label="t('dev.sess.viewAria')" data-testid="dev-sessions-view" @click="sessFor = curPc"><i class="wb-ico" style="--src: url(/icons/wb/eye.svg)" aria-hidden="true"></i>{{ t('dev.sess.view') }}</button>
          </dd>
          <template v-if="curPc.online && onlineFor"><dt>{{ t('dev.kv.onlineFor') }}</dt><dd data-testid="dev-kv-online">{{ onlineFor }}</dd></template>
          <template v-else-if="!curPc.online && curPc.since && curPc.upgrade?.kind !== 'upgrading'"><dt>{{ t('dev.kv.lastSeen') }}</dt><dd data-testid="dev-kv-online">{{ curPc.since }}</dd></template>
          <dt>{{ t('dev.kv.kind') }}</dt><dd class="as-edit-dd">
            <span class="as-val-row">
              <OverflowTags :key="`pur:${curPc.id}`" class="as-purs" :items="purposeTags(curPc)" clickable :label="t('dev.kv.kind')" testid="dev-kv-kind" @pick="(_k, el) => openPurpose(curPc!.m, el)" />
              <button v-if="canEdit" type="button" class="as-edit" :title="t('pur.edit')" :aria-label="t('pur.edit')" aria-haspopup="dialog" data-testid="dev-kind-btn" @click="openPurpose(curPc.m, $event.currentTarget as HTMLElement)"><i class="wb-ico" style="--src: url(/icons/wb/edit.svg)"></i></button>
            </span>
            <small v-if="curPc.shown === 'unknown'" class="as-sub" data-testid="dev-kind-unknown">{{ t('dev.kind.unknown.note') }}</small>
            <small v-else-if="!machineDispatchable(curPc.m)" class="as-sub" data-testid="dev-kind-note">{{ t('dev.kind.note') }}</small>
          </dd>
          <template v-if="curPc.m.workspace || canEdit"><dt>{{ t('dev.kv.workspace') }}</dt><dd class="as-edit-dd">
            <span class="as-val-row">
              <button v-if="curPc.m.workspace" type="button" class="as-path" data-testid="dev-kv-workspace" :title="`${curPc.m.workspace}\n${t('dev.copyHint')}`" @click="copyPath(curPc.m.workspace)">{{ midEllipsis(curPc.m.workspace) }}</button>
              <span v-else class="as-sub">{{ t('dev.folder.follow') }}</span>
              <button v-if="canEdit" type="button" class="as-edit" data-testid="dev-folder-btn" :title="t('dev.folder.edit')" :aria-label="t('dev.folder.edit')" aria-haspopup="dialog" @click="editField = 'folder'"><i class="wb-ico" style="--src: url(/icons/wb/edit.svg)"></i></button>
            </span>
            <small v-if="curPc.m.workspace" class="as-sub" data-testid="dev-folder-src">{{ t(curPc.m.workspaceSource === 'custom' ? 'dev.folder.set' : 'dev.folder.machine') }}</small>
            <small v-if="curPc.m.defaultWorkspaceStale" class="as-sub warn" data-testid="dev-folder-stale">{{ t('dev.folder.stale') }}</small>
          </dd></template>
          <template v-if="curPc.m.defaultAgent || canEdit"><dt>{{ t('dev.kv.defaultAgent') }}</dt><dd class="as-edit-dd">
            <span class="as-val-row">
              <span data-testid="dev-kv-agent">{{ curPc.m.defaultAgent || t('dev.agent.follow') }}</span>
              <button v-if="canEdit" type="button" class="as-edit" data-testid="dev-agent-btn" :title="t('dev.agent.edit')" :aria-label="t('dev.agent.edit')" aria-haspopup="dialog" @click="editField = 'agent'"><i class="wb-ico" style="--src: url(/icons/wb/edit.svg)"></i></button>
            </span>
          </dd></template>
        </dl>
        <AgentToolsSummary v-if="curPc.m.owned !== false && !isOld(curPc)" :key="`ail:${curPc.id}`" ref="toolsSummary" :machine="curPc.m" @upgrade="updateFor = { machine: curPc.m }" />
        <template v-if="curPc.res.length">
          <p class="as-sub-h">{{ t('dev.res.title') }}</p>
          <div class="as-res" data-testid="dev-aside-res">
            <div v-for="r in asideRes" :key="r.key" class="as-r" :class="{ hot: r.hot }" :data-k="r.key">
              <em>{{ r.label }}</em><i class="bar"><b :style="{ width: r.pct + '%' }"></b></i><small class="sz"></small><u>{{ Math.round(r.pct) }}%</u>
            </div>
            <template v-if="curPc.disks.length">
              <p class="as-grp">{{ t('card.disk') }}</p>
              <div v-for="d in curPc.disks" :key="d.mount" class="as-r as-d" :class="{ hot: d.usedPercent >= HOT_PERCENT }" data-k="disk" data-testid="dev-aside-disk" tabindex="0" role="group" :aria-label="diskTip(d)">
                <em><span class="nm">{{ shortMount(d.mount) }}</span><small v-if="d.label" class="vl">{{ d.label }}</small></em><i class="bar"><b :style="{ width: clampPct(d.usedPercent) + '%' }"></b></i>
                <small class="sz"><span class="full">{{ usedOfTotal(d) }}</span><span class="used">{{ humanBytes(d.usedBytes) }}</span></small><u>{{ Math.round(clampPct(d.usedPercent)) }}%</u>
                <span class="as-tip" role="tooltip" aria-hidden="true">{{ diskTip(d) }}</span>
              </div>
            </template>
          </div>
        </template>
        <div class="as-act">
          <button type="button" class="wb-btn primary" :disabled="!curPc.online" data-testid="dev-enter" @click="enterSessions(curPc)">{{ t('dev.act.enter') }}</button>
          <button type="button" class="wb-btn" :disabled="!curPc.online" data-testid="dev-files" @click="filesMachine = curPc.id">{{ t('machineFiles.menuItem') }}</button>
          <button v-if="curPc.m.owned !== false" type="button" class="wb-btn" :disabled="!curPc.online" data-testid="dev-settings" @click="settingsMachineId = curPc.m.id">{{ t('dev.act.settings') }}</button>
          <button v-if="curPc.m.owned !== false && curPc.online" type="button" class="wb-btn" data-testid="dev-restart" @click="restartFor = curPc.m">{{ t('fleet.restart') }}</button>
          <button v-if="curPc.card?.mode || (curPc.pending && !curPc.m.updateState)" type="button" class="wb-btn" data-testid="dev-upgrade" @click="updateFor = { machine: curPc.m, mode: curPc.card?.mode ?? 'now' }">{{ upgradeBtnLabel(curPc) }}</button>
        </div>
        <div v-if="curPc.m.owned !== false" class="as-act as-old" data-testid="dev-old-actions">
          <button type="button" class="wb-btn" :disabled="curPc.online" :aria-describedby="curPc.online ? 'dev-merge-why' : undefined" data-testid="dev-merge" @click="mergeFor = curPc.m">{{ t('mi.act.merge') }}</button>
          <p v-if="curPc.online" id="dev-merge-why" class="wb-faint as-why" data-testid="dev-merge-why">{{ t('mi.merge.needOffline') }}</p>
          <button v-if="!curPc.online" type="button" class="wb-btn danger" data-testid="dev-remove" @click="removeFor = curPc.m">{{ t('mi.act.remove') }}</button>
        </div>
        <p v-if="!curPc.online" class="wb-faint as-note">{{ t('dev.pcOfflineNote') }}</p>
      </template>
      <p v-else class="wb-faint as-note">{{ t('dev.pickOne') }}</p>
    </aside>

    <!-- 弹框都是铺满视口的浮层，不占网格位 -->
    <div class="dv-overlays">
      <OnboardModal :open="onboardOpen" @close="onboardOpen = false" />
      <DeviceMachineMenu :open="menu.open" :x="menu.x" :y="menu.y" :machine="menu.machine" @close="menu.open = false" @upgrade="(machine, mode) => (updateFor = { machine, mode })" />
      <MachineRemoveDialog v-if="removeFor" :key="removeFor.id" :machine-id="removeFor.id" :name="removeFor.displayName || removeFor.hostname || removeFor.id" @close="removeFor = null" @done="removeFor = null" />
      <MachineMergeDialog v-if="mergeFor" :key="mergeFor.id" :machine="mergeFor" @close="mergeFor = null" @done="mergeFor = null" />
      <MachineRestartDialog v-if="restartFor" :machine-id="restartFor.id" :label="restartFor.displayName || restartFor.hostname || ''" @close="restartFor = null" />
      <PurposePicker v-if="purAt" :key="purAt.machine.id" :machine="purAt.machine" :anchor="purAt.anchor" @close="purAt = null" />
      <MachineSessionsDialog v-if="sessFor" :machine="sessFor.m" :name="sessFor.name" :pending="sessFor.pending" @close="sessFor = null" />
      <MachineBasicsDialog v-if="editField && curPc" :key="`${curPc.id}:${editField}`" :machine="curPc.m" :field="editField" :label="curPc.name" @close="editField = null" />
      <MachineFilesDialog v-if="filesMachine" :machine-id="filesMachine" :label="allPcs.find((p) => p.id === filesMachine)?.name ?? ''" @close="filesMachine = ''" />
      <MachineSettingsModal v-if="settingsMachineId" :machine-id="settingsMachineId" @close="settingsMachineId = ''" @upgrade="upgradeFromSettings" />
      <MachineUpdateDialog v-if="updateFor" :key="updateFor.machine.id" :machine="liveMachine(updateFor.machine)" :initial-mode="updateFor.mode" @done="toast($event)" @close="updateFor = null" />
    </div>
  </div>
</template>

<style scoped src="./deviceHub.css"></style>
