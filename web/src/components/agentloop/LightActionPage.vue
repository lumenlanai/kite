<script setup lang="ts">
// 轻量行动（会话）的主区：页头 + 分页「对话 · 设备」。对话页签里是极客模式的终端 + 右栏；
// 已结束的显示这场行动的记录；没有任何对话的未结束行动给「结束行动」。设备页签与代号行动共用
// 同一个组件（电脑、会话、智能体、重启）；项目要先升级为代号行动才能关联，所以这里没有项目页签。
// 升级为代号行动之后，这条行动改走代号行动页。
import { computed, provide, ref, watch } from 'vue'
import WbTabs from '../WbTabs.vue'
import CompanionTaskPanel from './CompanionTaskPanel.vue'
import CompanionTaskRecord from './CompanionTaskRecord.vue'
import HistoryRecordView from '../history/HistoryRecordView.vue'
import ZeroSessionPanel from './ZeroSessionPanel.vue'
import ActionDevicesTab from './ActionDevicesTab.vue'
import ActionRenameDialog from './ActionRenameDialog.vue'
import EndActionDialog from './EndActionDialog.vue'
import PlainSessionEnd from './PlainSessionEnd.vue'
import { pageHeadNoticeKey } from './pageHeadNotice'
import { useAgentWorkStore, agentWorkStatus, groupAlive, groupHasNoSession, groupEndable, isPlainSession, type WorkGroup } from '../../stores/agentWork'
import { canUpgrade } from '../../util/sessionCodename'
import { t, type MessageKey } from '../../i18n'
import { useFleetStore } from '../../stores/fleet'
import { useGroupsStore } from '../../stores/groups'
import { useWebCapsStore } from '../../stores/webCaps'
import { sessionLabel } from '../../util/format'

const props = defineProps<{ group: WorkGroup; sessionId: string }>()
const emit = defineEmits<{ select: [string]; changed: [] }>()
const store = useAgentWorkStore()

// 对话页头的「最近进展」传送到这里：标题与页签同一行。
const noticeHost = ref<HTMLElement | null>(null)
provide(pageHeadNoticeKey, noticeHost)

const tab = ref<'talk' | 'story' | 'devices'>('talk')
watch(() => props.group.key, () => { tab.value = 'talk'; focusSession.value = '' })
// 经过页里某个对话后面的「看对话」：切到对话页签并选中它。
const focusSession = ref('')
function viewTalk(sessionId: string) {
  focusSession.value = sessionId
  tab.value = 'talk'
}

const noSession = computed(() => groupHasNoSession(props.group))
const alive = computed(() => groupAlive(props.group))
const mainSession = computed(() => props.group.main ?? props.group.sessions[0])
const title = computed(() => props.group.name)
// 拉进群聊：以当前这个对话作为第一位成员，进两步开群（写话题、回车）。这个部署没有群聊就不出现。
const fleet = useFleetStore()
const groups = useGroupsStore()
const caps = useWebCapsStore()
const groupSeed = computed(() => props.group.sessions.find((x) => x.id === props.sessionId) ?? props.group.sessions[0] ?? null)
function toGroup() {
  const s = groupSeed.value
  if (!s) return
  groups.openQuick({ key: `s_${s.id}`, label: sessionLabel(s), vendor: s.vendor || s.agent || '', machine: fleet.machineLabel(s.machineId) || s.machineId, sessionId: s.id, at: { machineId: s.machineId, agent: s.agent ?? '' } })
}
const status = computed(() => {
  const s = mainSession.value
  return s ? agentWorkStatus(s) : 'ended'
})
// 没有任何对话的行动：页头与列表说同一句「还没有对话」，状态点也不呼吸（没有什么在做事）。
const dot = computed(() => (noSession.value ? 'idle' : status.value === 'waiting' ? 'waiting' : alive.value ? 'running' : 'off'))
const stateText = computed(() => (noSession.value ? t('actionNav.list.noSession') : t(`agentWork.status.${status.value}` as MessageKey)))

// 升级为代号行动：交互会话（不是终端）、还没有代号；已结束但没删的也能；没有任何对话的也能。
// 不是当前账号发起的不给（判断在 canUpgrade 里，与会话侧栏共用）。
const upgradable = computed(() => {
  const g = props.group
  if (!g.taskId || g.codename || g.kind === 'terminal') return false
  const m = mainSession.value
  return !m || canUpgrade(m)
})
const upgrading = ref(false)
function onUpgraded() {
  upgrading.value = false
  void store.refreshRecords()
  emit('changed')
}

// 单纯会话（没有代号、没派成员）只有会话级操作：「结束会话」一步完成；派出第一个成员后，
// 才出现行动级的「结束这条行动」（走达成确认与收尾记录）。没有任何对话的由零对话面板自己带结束入口，这里不重复。
const plain = computed(() => isPlainSession(props.group))
// 不是当前账号发起的会话没有结束权限（点了必失败），入口一并收起：「结束会话」与「结束这条行动」都不给。
const endable = computed(() => groupEndable(props.group))
const ending = ref(false)
// 删掉了这段记录：刷新列表，页面随之回到空白的新建。
function onRecordDeleted() {
  void store.refreshRecords()
  emit('changed')
}
function onEnded() {
  ending.value = false
  void store.refreshRecords()
  emit('changed')
}

// 已结束的会话：对话（只读记录）· 经过 · 设备。
const history = computed(() => !noSession.value && !alive.value)
const tabs = computed(() => [
  { key: 'talk', label: t('actionNav.tab.talk'), count: props.group.sessions.length > 1 ? props.group.sessions.length : undefined },
  ...(history.value ? [{ key: 'story', label: t('history.tab.story') }] : []),
  { key: 'devices', label: t('actionNav.tab.devices') },
])
watch(history, (v) => { if (!v && tab.value === 'story') tab.value = 'talk' })
</script>

<template>
  <section class="wb-main lap" data-testid="light-action-page" :data-state="dot">
    <header class="wb-main-head lap-head">
      <i class="lap-dot" :data-state="dot" role="img" :aria-label="stateText"></i>
      <h2 class="lap-title" :title="title" data-testid="lap-title">{{ title }}</h2>
      <span class="wb-tag lap-state" data-testid="lap-state">{{ stateText }}</span>
      <WbTabs :items="tabs" :model-value="tab" @update:model-value="(k: string) => (tab = k as typeof tab)" />
      <span ref="noticeHost" class="lap-notice" data-testid="lap-notice"></span>
      <span class="r">
        <button v-if="caps.groups && alive && groupSeed" type="button" class="wb-btn lap-togroup" data-testid="lap-to-group" @click="toGroup">
          <i class="wb-ico" style="--src: url(/icons/wb/group.svg)" aria-hidden="true"></i>{{ t('groups.toGroup' as MessageKey) }}
        </button>
        <button v-if="upgradable" type="button" class="wb-btn lap-upgrade" data-testid="lap-upgrade" :title="t('actionNav.upgrade.entryTitle')" @click="upgrading = true">{{ t('actionNav.upgrade.entry') }}</button>
        <template v-if="endable">
          <PlainSessionEnd v-if="plain" :task-id="group.taskId!" @ended="onEnded" />
          <button v-else type="button" class="wb-btn lap-end" data-testid="lap-end" @click="ending = true">{{ t('tasks.end.entry') }}</button>
        </template>
      </span>
    </header>

    <div class="lap-body" :class="{ flush: tab === 'talk' }">
      <template v-if="tab === 'talk'">
        <ZeroSessionPanel v-if="noSession" :group="group" @ended="emit('changed')" />
        <HistoryRecordView v-else-if="!alive" :group="group" :focus-session-id="focusSession" @deleted="onRecordDeleted" />
        <CompanionTaskPanel
          v-else-if="sessionId"
          embedded
          :group-key="group.key"
          :session-id="sessionId"
          @select="(id) => emit('select', id)"
        />
      </template>
      <CompanionTaskRecord v-else-if="tab === 'story'" :group-key="group.key" light @view-talk="viewTalk" />
      <ActionDevicesTab v-else-if="group.taskId" :task-id="group.taskId" />
    </div>

    <EndActionDialog v-if="ending && group.taskId" :task-id="group.taskId" :dossier-revision="group.dossierRev" light @close="ending = false" @ended="onEnded" />
    <ActionRenameDialog
      v-if="upgrading && group.taskId"
      :task-id="group.taskId"
      :current="group.name"
      :has-codename="false"
      upgrade
      @close="upgrading = false"
      @renamed="onUpgraded"
    />
  </section>
</template>

<style scoped>
.lap { height: 100%; width: 100%; min-width: 0; }
.lap-head { flex-wrap: wrap; row-gap: 8px; }
.lap-head .r { flex-wrap: wrap; }
.lap-togroup { display: inline-flex; align-items: center; gap: 6px; }
.lap-togroup .wb-ico { width: 14px; height: 14px; }
.lap-title { min-width: 0; max-width: 24ch; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 18px !important; font-weight: 700 !important; letter-spacing: .01em; }
.lap-dot { position: relative; flex: none; box-sizing: border-box; width: 9px; height: 9px; border-radius: 50%; background: var(--azure); }
/* 没有对话：静止的点，不呼吸 */
.lap-dot[data-state='idle'] { background: var(--ink-faint); }
.lap-dot[data-state='running'] { animation: wb-breathe 1.6s ease-in-out infinite; }
.lap-dot[data-state='waiting'] { background: var(--gold); }
.lap-dot[data-state='off'] { border: 1.5px solid var(--ink-faint); background: none; }
.lap-notice { flex: 1 1 14em; min-width: 8em; display: flex; overflow: hidden; }
.lap-notice:empty { display: none; }
.lap-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 16px; }
.lap-body.flush { display: flex; flex-direction: column; padding: 0; overflow: hidden; }
@media (prefers-reduced-motion: reduce) { .lap-dot { animation: none; } }
</style>
