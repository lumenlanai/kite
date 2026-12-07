<script setup lang="ts">
// 行动页「设备」页签：这场行动用到的电脑（含已结束、交接前的对话待过的）。
// 名单来自服务端按行动整理的那份，在线状态、版本、启动时间、智能体都读机群里的实时值，
// 所以重启之后这里会自己变成「已重新连上」，不用刷新。
import { computed, onMounted, ref, watch } from 'vue'
import MachineFilesDialog from '../MachineFilesDialog.vue'
import DebugTunnelDialog from '../DebugTunnelDialog.vue'
import MachineRestartDialog from '../MachineRestartDialog.vue'
import MachineRestartLine from '../MachineRestartLine.vue'
import MachineSessionList from '../MachineSessionList.vue'
import { listActionDevices, type ActionDevice } from '../../api/actionDevices'
import { useFleetStore } from '../../stores/fleet'
import { useMachineRestartStore } from '../../stores/machineRestart'
import { listTime } from '../../views/actionCenter/timeText'
import { humanLastSeen, humanOnlineFor } from '../../util/format'
import { orderMachineAgents } from '../../stores/fleet'
import { t, tn } from '../../i18n'
import { lineOfSession, type SessionLine } from '../../util/sessionLine'
import type { AgentInfo, Machine, Session } from '../../wire/view'

const props = defineProps<{ taskId: string }>()
const fleet = useFleetStore()
const restarts = useMachineRestartStore()

const devices = ref<ActionDevice[]>([])
const phase = ref<'loading' | 'ready' | 'failed'>('loading')
let seq = 0
async function load() {
  const mine = ++seq
  if (!devices.value.length) phase.value = 'loading'
  try {
    const out = await listActionDevices(props.taskId)
    if (mine !== seq) return
    devices.value = out.devices
    phase.value = 'ready'
  } catch {
    if (mine !== seq) return
    phase.value = 'failed'
  }
}
onMounted(load)
watch(() => props.taskId, () => { devices.value = []; void load() })

const verText = (v?: string) => (v ? v.replace(/^v/, '').replace(/[-+].*$/, '') : '')

interface Row {
  id: string
  name: string
  /** 别人分享给你的电脑：写在名字后面的小字「来自 X」。 */
  from: string
  online: boolean
  owned: boolean
  stateLine: string
  /** 这场行动在这台电脑上还没结束的会话，一会话一行。 */
  open: SessionLine[]
  agents: { key: string; text: string; fresh: boolean }[]
  machine?: Machine
}

// 机群里有这台就用它排好的顺序，没有（比如分享已撤销）才退回服务端整理的那份。
function agentsOf(live: Machine | undefined, d: ActionDevice): AgentInfo[] {
  return (live ? orderMachineAgents(live) : d.agents ?? []).filter((a) => a.installed !== false)
}

const rows = computed<Row[]>(() =>
  devices.value.map((d) => {
    const live = fleet.machines.find((m) => m.id === d.id)
    const src = live ?? d
    const online = live ? live.online : d.online
    // 名字取机器自己的名字（别名 → 主机名 → 编号）；分享来的再加一句来自谁。
    const name = src.displayName || src.hostname || d.id
    const sharedOut = live ? live.owned === false : false
    const from = sharedOut ? `${t('share.info.from')} ${live?.sharedFrom?.phoneMasked || t('share.info.fromUnknown')}` : ''
    const version = verText(src.daemonVersion)
    const startedAt = listTime(src.daemonStartedAt)
    const parts: string[] = []
    if (online) {
      const span = humanOnlineFor(src.connectedAt)
      parts.push(span ? t('devTab.onlineFor', { span }) : t('devTab.online'))
    } else {
      const ago = humanLastSeen(src.offlineSince || src.lastSeen)
      parts.push(ago ? t('devTab.offlineAgo', { ago }) : t('devTab.offline'))
    }
    parts.push(version ? t('devTab.version', { v: version }) : t('devTab.versionUnknown'))
    if (online && startedAt) parts.push(t('devTab.startedAt', { time: startedAt }))

    // 这场行动在这台电脑上的会话：在线看正在跑的，离线看没结束的（上次在跑）。
    const alive = d.sessions
      .map((s) => fleet.sessions.find((x) => x.id === s.id))
      .filter((l): l is Session => !!l && (online ? l.running : !l.endedAt))
    return {
      id: d.id,
      name,
      from,
      online,
      owned: live ? live.owned !== false : true,
      stateLine: parts.join(' · '),
      open: alive.map((l) => lineOfSession(l)),
      agents: agentsOf(live, d).map((a) => ({
        key: a.name,
        text: a.version ? t('devTab.agentItem', { name: a.name, version: a.version }) : a.name,
        fresh: !!a.conversation && !a.conversation.supported && a.conversation.reason === 'version_unverified',
      })),
      machine: live,
    }
  }),
)

// 只列这场行动还有没结束的会话的电脑；会话都已结束的那些只在末尾说一句有几台。
const shown = computed(() => rows.value.filter((r) => r.open.length > 0))
const endedOnly = computed(() => rows.value.length - shown.value.length)
const folded = ref<Record<string, boolean>>({})

const filesFor = ref<Row | null>(null)
const debugFor = ref<Row | null>(null)
const restartFor = ref<Row | null>(null)
</script>

<template>
  <section class="adt" data-testid="action-devices-tab" :aria-label="t('devTab.listLabel')">
    <p v-if="phase === 'loading'" class="adt-faint" role="status" data-testid="adt-loading">{{ t('devTab.loading') }}</p>
    <p v-else-if="phase === 'failed'" class="adt-faint" role="alert" data-testid="adt-failed">
      {{ t('devTab.loadFailed') }} <button type="button" class="adt-link" @click="load">{{ t('devTab.retry') }}</button>
    </p>
    <p v-else-if="!shown.length" class="adt-faint" data-testid="adt-empty">{{ t('devTab.sess.empty') }}</p>
    <ul v-else class="adt-list">
      <li v-for="r in shown" :key="r.id" class="adt-row" :data-online="r.online ? '1' : '0'" data-testid="adt-row">
        <button type="button" class="adt-head adt-fold" :aria-expanded="!folded[r.id]" data-testid="adt-fold" @click="folded[r.id] = !folded[r.id]">
          <span class="adt-chev" :class="{ open: !folded[r.id] }" aria-hidden="true">›</span>
          <i class="adt-dot" :data-state="r.online ? 'on' : 'off'" aria-hidden="true"></i>
          <b class="adt-name" :title="r.name">{{ r.name }}</b>
          <small v-if="r.from" class="adt-from" data-testid="adt-from">{{ r.from }}</small>
          <span class="adt-count" data-testid="adt-count">{{ tn('devTab.sess.count', r.open.length) }}</span>
          <span class="adt-state" data-testid="adt-state">{{ r.stateLine }}</span>
        </button>
        <template v-if="!folded[r.id]">
          <MachineSessionList :lines="r.open" :show-action="false" />
          <p v-if="r.agents.length" class="adt-line adt-agents" data-testid="adt-agents">
            {{ t('devTab.agentsLabel') }}<span v-for="(a, i) in r.agents" :key="a.key" class="adt-agent"><template v-if="i">{{ t('devTab.sep') }}</template>{{ a.text }}<em v-if="a.fresh" class="adt-fresh" :title="t('devTab.agentNewVersionTip')" data-testid="adt-fresh">{{ t('devTab.agentNewVersion') }}</em></span>
          </p>
          <MachineRestartLine :machine-id="r.id" @how="restartFor = r" />
          <p v-if="!r.online && !restarts.runs[r.id]" class="adt-line adt-warn" data-testid="adt-offline-note">
            {{ t('devTab.offlineNote') }}<button v-if="r.owned" type="button" class="adt-link" data-testid="adt-offline-how" @click="restartFor = r">{{ t('devTab.offlineHow') }}</button>
          </p>
          <div class="adt-acts">
            <button type="button" class="wb-btn" :disabled="!r.online" data-testid="adt-files" @click="filesFor = r">{{ t('devTab.files') }}</button>
            <button v-if="r.owned" type="button" class="wb-btn" :disabled="!r.online" data-testid="adt-debug" @click="debugFor = r">{{ t('devTab.debug') }}</button>
            <button v-if="r.owned && r.online" type="button" class="wb-btn" data-testid="adt-restart" @click="restartFor = r">{{ t('devTab.restart') }}</button>
          </div>
        </template>
      </li>
    </ul>
    <p v-if="phase === 'ready' && endedOnly > 0" class="adt-faint adt-ended" data-testid="adt-ended">{{ tn('devTab.sess.ended', endedOnly) }}</p>

    <MachineFilesDialog v-if="filesFor" :machine-id="filesFor.id" :label="filesFor.name" @close="filesFor = null" />
    <DebugTunnelDialog v-if="debugFor" :open="true" :machine-id="debugFor.id" :machine-label="debugFor.name" :online="debugFor.online" @close="debugFor = null" />
    <MachineRestartDialog v-if="restartFor" :machine-id="restartFor.id" :label="restartFor.name" @close="restartFor = null" />
  </section>
</template>

<style scoped>
.adt { min-width: 0; }
.adt-faint { margin: 0; font-size: 13px; color: var(--ink-faint); }
.adt-list { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 12px; }
.adt-row { display: flex; flex-direction: column; gap: 6px; min-width: 0; padding: 14px 16px; background: var(--paper-2); border: 1px solid var(--line); border-radius: 12px; }
.adt-row[data-online='0'] { background: var(--paper); }
.adt-head { display: flex; flex-wrap: wrap; align-items: baseline; gap: 2px 10px; min-width: 0; }
.adt-dot { flex: none; align-self: center; width: 9px; height: 9px; box-sizing: border-box; border-radius: 50%; background: var(--teal); }
.adt-dot[data-state='off'] { background: none; border: 1.5px solid var(--ink-faint); }
.adt-from { flex: none; font-size: 12px; color: var(--ink-faint); }
.adt-toggle { margin-left: 8px; }
.adt-name { min-width: 0; max-width: 100%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 15px; font-weight: 700; color: var(--ink); }
.adt-state { min-width: 0; font-size: 12.5px; color: var(--ink-2); font-variant-numeric: tabular-nums; overflow-wrap: anywhere; }
.adt-line { margin: 0; padding-left: 19px; font-size: 13px; line-height: 1.6; color: var(--ink-2); overflow-wrap: anywhere; }
.adt-warn { color: var(--gold); }
.adt-row :deep(.rl) { padding-left: 19px; }
.adt-agent { white-space: normal; }
.adt-fresh { margin-left: 6px; padding: 0 7px; font-size: 11.5px; font-style: normal; color: var(--ink-2); background: var(--paper); border: 1px solid var(--line); border-radius: 999px; white-space: nowrap; }
.adt-acts { display: flex; flex-wrap: wrap; gap: 8px; margin-top: 4px; padding-left: 19px; }
.adt-fold { width: 100%; padding: 0; font: inherit; text-align: left; background: none; border: 0; cursor: pointer; }
.adt-chev { flex: none; align-self: center; width: 10px; color: var(--ink-faint); transition: transform .15s; }
.adt-chev.open { transform: rotate(90deg); }
.adt-count { flex: none; font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.adt-ended { margin-top: 12px; }
.adt-row :deep(.msl) { margin-left: 9px; }
.adt-link { padding: 0; font: inherit; color: var(--azure); background: none; border: 0; cursor: pointer; text-decoration: underline; text-underline-offset: 2px; }
</style>
