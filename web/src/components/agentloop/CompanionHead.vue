<script setup lang="ts">
// 行动页里选中对话的页头（PENDING 52 方案 A）：两行——标题行（角色 · 状态点 · 短标题 + 用量 + 按钮）
// 加一条细元信息行（电脑 · 智能体 · 目录尾段 · 授权徽标 · 最近进展）；页头够宽时元信息并进标题行，只占一行。
// 点标题弹浮层：完整目标、电脑、智能体、完整目录（可复制）、最近进展。
import { computed, inject, ref, watch } from 'vue'
import AnchoredPopover from '../AnchoredPopover.vue'
import ConfirmDialog from '../ConfirmDialog.vue'
import AgentQuotaChip from './AgentQuotaChip.vue'
import ActionGrantChip from './ActionGrantChip.vue'
import ActionConcurrencyChip from './ActionConcurrencyChip.vue'
import DispatcherNoticeToggle from './DispatcherNoticeToggle.vue'
import { pageHeadNoticeKey } from './pageHeadNotice'
import MeterRing from '../MeterRing.vue'
import SessionLaneTag from './SessionLaneTag.vue'
import HoldMark from './HoldMark.vue'
import WatchHoldsChip from './WatchHoldsChip.vue'
import { agentWorkLabel, agentWorkStatus, contextRatio, contextLevel, formatTokens, isLightGroup, isPlainSession, type WorkGroup } from '../../stores/agentWork'
import { useFleetStore } from '../../stores/fleet'
import { useGroupsStore } from '../../stores/groups'
import { useHandoffStore } from '../../stores/handoff'
import { useSessionStore } from '../../stores/session'
import { watchlistOf } from '../../stores/sessionWatchlist'
import { holdChipText, holdCount, holdKind } from '../../util/watchHolds'
import { kite } from '../../api/ws'
import { agoText } from '../../util/agoText'
import { sessionTreeLabel } from '../../util/format'
import { pathTail, shortTitle } from '../../util/headerText'
import { effortLevelName, modelDisplayName } from '../../util/modelLabel'
import { snapshotText } from '../../util/modelSnapshot'
import { terminalTargetLabel } from '../../util/sessionLine'
import { useModelLabels } from '../../composables/useModelLabels'
import { choiceLabels } from '../../util/sessionChoices'
import { toast } from '../../composables/useToast'
import { sessionHeaderMessages } from '../../i18n/sessionHeader'
import { t, locale, type MessageKey } from '../../i18n'
import type { Session } from '../../wire/view'

const props = defineProps<{
  group: WorkGroup
  session: Session
  role: 'main' | 'member' | 'former'
  /** 在带代号的行动页里：代号已在上方大标题里，这里只讲是哪个对话。 */
  embedded?: boolean
}>()
const emit = defineEmits<{ select: [string]; rename: [] }>()

const sh = computed(() => sessionHeaderMessages[locale.value])
const fleet = useFleetStore()
const handoff = useHandoffStore()
const groupsStore = useGroupsStore()
// 这条对话是哪个群的成员：元信息行里多一枚小标，点开就是那个群（群聊没开通或不在任何群里时不出现）。
const inGroups = computed(() => groupsStore.list.filter((x) => x.members.some((m) => m.sessionId === props.session.id)))
const sessionStore = useSessionStore()

const status = computed(() => agentWorkStatus(props.session))
// 成员在等的观察与定时器：有就在元信息行放「等待中 n」胶囊（行高固定，出现与消失不动页头）。
const watchlist = computed(() => watchlistOf(props.session))
// 答完了（或只剩后台任务在跑）还在等东西：状态点原位换成等待图标，悬停与读屏一并说出在等什么；没在等、后台在跑时换成齿轮。
const hold = computed(() => (status.value === 'roundDone' || status.value === 'background' ? holdKind(watchlist.value) : null))
const mark = computed(() => hold.value ?? (status.value === 'background' ? 'background' : null))
const dotText = computed(() => (hold.value ? `${statusText.value} · ${holdChipText(watchlist.value)}` : statusText.value))
const showHolds = computed(() => !!watchlist.value && holdCount(watchlist.value) > 0)
const ended = computed(() => status.value === 'ended')
// 额度与上下文：主持和成员都显示；交接前的主持、已结束的、命令行会话不显示。
const showMetrics = computed(() => props.role !== 'former' && !ended.value && props.session.kind !== 'shell')
const ratio = computed(() => (showMetrics.value ? contextRatio(props.session) : null))
const level = computed(() => contextLevel(ratio.value))
const pct = computed(() => Math.round((ratio.value ?? 0) * 100))

const machine = computed(() => fleet.machineLabel(props.session.machineId) || '')
const agent = computed(() => props.session.agent || '')
// 终端会话的「智能体」原值是 shell，页上与列表同写「终端」（同一条文案）。
const isShell = computed(() => props.session.kind === 'shell')
const agentText = computed(() => (isShell.value ? t('nwc.terminalChip') : agent.value))
const dir = computed(() => props.session.workspace || '')
const dirTail = computed(() => pathTail(dir.value))

// 创建时写死的快照，只读 runtimeOptions；读不到写「模型未知」并带原因，不用“默认”冒充事实，也不拿 session.model 兜底。
const { labelsFor } = useModelLabels()
// 与换模型小卡同一合并顺序：会话自报的 choices 名字优先于就绪清单的名字。
const modelLabels = computed(() => ({ ...labelsFor(props.session.machineId, props.session.agent), ...choiceLabels(props.session.runtimeOptions?.choices) }))
const snap = computed(() => snapshotText(props.session, modelLabels.value))
const modelRaw = computed(() => props.session.runtimeOptions?.model?.trim() || '')
const effortRaw = computed(() => props.session.runtimeOptions?.effort?.trim() || '')
const modelText = computed(() => props.session.runtimeOptions?.modelLabel?.trim() || modelDisplayName(modelRaw.value, modelLabels.value))
const effortText = computed(() => effortLevelName(effortRaw.value))
// 页头写成「Opus 5.5 · 超高」：模型用产品名，深度用统一的档位名；悬停与详情里同样只写显示名。
const optionsText = computed(() => (isShell.value ? '' : snap.value.label))
// 悬停只写显示名，不附各家的原样取值。
const modelTitle = computed(() => {
  if (snap.value.modelUnknown || snap.value.effortUnknown) return snap.value.title
  const m = modelRaw.value ? sh.value.model + sh.value.colon + modelText.value : ''
  const e = effortRaw.value ? sh.value.effort + sh.value.colon + effortText.value : ''
  return [m, e].filter(Boolean).join('\n')
})

// 会话里的深度确认状态与云鸢工具有没有接上（OpenCode）：服务端没给的字段一概不显示，不猜。
const effortStateText = computed(() => {
  switch (props.session.effortState) {
    case 'requested':
      return sh.value.effortRequested
    case 'confirmed':
      return effortRaw.value ? sh.value.effortConfirmed.replace('{value}', effortText.value) : ''
    case 'rejected':
      return sh.value.effortRejected
    default:
      return ''
  }
})
const toolsDetached = computed(() => props.session.toolsAttached === false)

// 完整目标：任务对话是它的目的；主对话是这条行动的标题（有代号时是代号的一句话简介）。
// 终端会话（设备 / 主机 / 服务器）：名字就是它连的那台设备，优先于别的标题。
const targetName = computed(() => terminalTargetLabel(props.session.target))
const fullTitle = computed(() => {
  const s = props.session
  if (targetName.value) return targetName.value
  if (props.role === 'member') return agentWorkLabel(s)
  if (props.group.codename) return props.group.brief?.trim() || props.group.codename
  return s.task?.title?.trim() || props.group.name || sessionTreeLabel(s)
})
const title = computed(() => {
  if (targetName.value) return shortTitle(targetName.value).text
  if (props.embedded) {
    if (props.role === 'member') return shortTitle(fullTitle.value).text
    // 会话名就是代号时不再重复一遍，只留角色与状态。
    const label = sessionTreeLabel(props.session)
    return label === (props.group.codename || props.group.name) ? '' : label
  }
  if (props.group.codename && props.role !== 'member') return props.group.codename
  return shortTitle(fullTitle.value).text
})
const roleText = computed(() =>
  props.role === 'main' ? t('tasks.main.chip') : props.role === 'former' ? t('tasks.former.tag') : t('tasks.member.chip'),
)
const statusText = computed(() => t(`agentWork.status.${status.value}` as MessageKey))
const notice = computed(() => props.session.lastNotice?.text?.trim() || '')
// 行动页里「最近进展」挪到页头（标题与页签那一行），元信息行不再挤它；页头没有这个位置时仍留在元信息行。
const noticeHost = inject(pageHeadNoticeKey, null)
const noticeInPage = computed(() => !!props.embedded && !!noticeHost?.value)
const noticeAgo = computed(() => (props.session.lastNotice?.at ? agoText(props.session.lastNotice.at) : ''))

// 标题浮层由 AnchoredPopover 承载：Esc、点外面、滚动都收起，焦点回到标题；高度超出视口时在浮层里滚动。
const popOpen = ref(false)
const barSlot = ref<HTMLElement | null>(null)
defineExpose({ barSlot })
const trigger = ref<HTMLButtonElement | null>(null)
function togglePop() {
  popOpen.value = !popOpen.value
}
watch(() => props.session.id, () => { popOpen.value = false })

async function copyDir() {
  try {
    await navigator.clipboard.writeText(dir.value)
    toast(sh.value.copied, 2200, 'success')
  } catch {
    toast(sh.value.copyFailed, 4000, 'error')
  }
}

// 轻量行动（还没有代号）里只有一个对话时，不必挂「主对话」角色标：它就是这场行动本身。
const light = computed(() => isLightGroup(props.group))
const alone = computed(() => light.value && props.group.sessions.length <= 1)
// 单纯会话只有会话级操作：交接与「开成员前」都是行动级入口，升级为行动或派出第一个成员后才出现。
const plain = computed(() => isPlainSession(props.group))
const canHandoff = computed(() => props.role === 'main' && !!props.group.taskId && !plain.value)
const canBack = computed(() => props.role !== 'main' && !!props.group.main)
// 成员对话的「关闭对话」：两种模式同一处入口，只关这一路，主持与其它成员不受影响；结果以对话列表快照 / 结束通知为准。
const canClose = computed(() => props.role === 'member' && !ended.value)
const killPhase = computed(() => sessionStore.killStates[props.session.id]?.phase)
const closeOffline = computed(() => status.value === 'offline')
const closeBusy = computed(() => killPhase.value === 'sending' || killPhase.value === 'waiting' || killPhase.value === 'completed')
const closeDisabled = computed(() => closeOffline.value || closeBusy.value)
const closeLabel = computed(() => (killPhase.value ? t(`session.killState.${killPhase.value}` as MessageKey) : t('tasks.member.close')))
const closeTitle = computed(() => {
  if (closeOffline.value) return t('tasks.member.closeOffline')
  if (killPhase.value === 'unconfirmed') return t('tasks.member.closeRetryHint')
  if (killPhase.value === 'failed') return sessionStore.killStates[props.session.id]?.message || t('tasks.member.closeTitle')
  return t('tasks.member.closeTitle')
})
const confirmClose = ref(false)
watch(() => props.session.id, () => { confirmClose.value = false })
function doClose() {
  confirmClose.value = false
  kite.killSession(props.session.id)
}
const showGrant = computed(() => props.role === 'main' && !ended.value && !!props.group.taskId && !plain.value)
// 还没有代号、只有一个对话的轻量行动用不着「同时几路」：没有第二路可派时，这个数只是噪音。
const showConcurrency = computed(() => showGrant.value && (!!props.group.codename || props.group.sessions.length > 1))
</script>

<template>
  <header class="ch" :class="{ notitle: !title, side: role === 'member' && showMetrics }" :data-status="status" data-testid="companion-head">
    <div class="ch-in">
      <div class="ch-title">
        <span v-if="!(alone && role === 'main')" class="ch-role" :class="`role-${role}`">{{ roleText }}</span>
        <i class="ch-dot" :class="{ holding: mark }" :data-status="status" role="img" :aria-label="dotText" :title="dotText" data-testid="companion-head-status"><HoldMark v-if="mark" :key="session.id" class="ch-hold" :kind="mark" /></i>
        <button
          ref="trigger"
          type="button"
          class="ch-name"
          :class="{ bare: !title }"
          :title="fullTitle"
          :aria-label="title ? undefined : sh.goalTitle"
          :aria-expanded="popOpen"
          aria-haspopup="dialog"
          data-testid="companion-head-title"
          @click="togglePop"
        >
          <SessionLaneTag :session="session" />
          <span v-if="title" class="ch-name-t">{{ title }}</span>
          <i class="wb-ico ch-caret" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></i>
        </button>
        <span v-if="ended" class="ch-ended">{{ statusText }}</span>
      </div>

      <div class="ch-meta" :class="{ 'has-state': !!effortStateText }" data-testid="companion-head-meta">
        <span v-if="machine" class="ch-mi" :title="`${sh.machine}${sh.colon}${machine}`">
          <i class="wb-ico" style="--src: url(/icons/wb/monitor.svg)" aria-hidden="true"></i>{{ machine }}
        </span>
        <span v-if="agent" class="ch-mi" :title="isShell ? agentText : `${sh.agent}${sh.colon}${agent}`">
          <i class="wb-ico" style="--src: url(/icons/wb/agent.svg)" aria-hidden="true"></i>{{ agentText }}
        </span>
        <span v-if="agent && optionsText" class="ch-mi ch-model" :title="modelTitle" data-testid="companion-head-model">
          <i class="wb-ico" style="--src: url(/icons/wb/model.svg)" aria-hidden="true"></i><span class="ch-model-t">{{ optionsText }}</span>
        </span>
        <span v-if="agent && effortStateText" class="ch-mi ch-state" :class="`es-${session.effortState}`" :title="effortStateText" data-testid="companion-head-effort-state">{{ effortStateText }}</span>
        <button v-if="dir" type="button" class="ch-mi ch-dir" :title="`${dir}\n${sh.copyDir}`" :aria-label="`${sh.copyDir}${sh.colon}${dir}`" data-testid="companion-head-dir" @click="copyDir">
          <i class="wb-ico" style="--src: url(/icons/wb/folder.svg)" aria-hidden="true"></i><span class="ch-dir-t">{{ dirTail }}</span>
        </button>
        <router-link v-for="x in inGroups" :key="x.groupId" class="ch-mi ch-group" :to="{ path: '/actions', query: { group: x.groupId } }" :title="t('groups.head.inGroup', { name: x.name })" data-testid="companion-head-group">
          <i class="wb-ico" style="--src: url(/icons/wb/group.svg)" aria-hidden="true"></i><span class="ch-group-t">{{ t('groups.head.inGroup', { name: x.name }) }}</span>
        </router-link>
        <WatchHoldsChip v-if="showHolds" :watchlist="watchlist!" :session-id="session.id" />
        <ActionGrantChip v-if="showGrant" :task-id="group.taskId!" :member-count="group.sessions.length" />
        <ActionConcurrencyChip v-if="showConcurrency" :task-id="group.taskId!" :running="group.runningMembers" :starting="group.startingMembers" :member-count="group.sessions.length" />
        <span v-if="notice && !noticeInPage" class="ch-notice" :title="notice" data-testid="companion-notice">
          <span class="ch-notice-k">{{ sh.latest }}<template v-if="noticeAgo"> · {{ noticeAgo }}</template></span>{{ notice }}
        </span>
        <!-- 云鸢工具没接上：排在这一行最后，只用剩下的空间，不够就自己省略，前面的常驻项不让位。 -->
        <span v-if="agent && toolsDetached" class="ch-tools">
          <span class="ch-state es-warn" :title="sh.toolsDetached" data-testid="companion-head-tools-detached">{{ sh.toolsDetached }}</span>
        </span>
      </div>
      <Teleport v-if="notice && noticeInPage" :to="noticeHost!">
        <span class="ch-notice" :title="notice" data-testid="companion-notice">
          <span class="ch-notice-k">{{ sh.latest }}<template v-if="noticeAgo"> · {{ noticeAgo }}</template></span>{{ notice }}
        </span>
      </Teleport>

      <div class="ch-act">
        <!-- 会话舞台把接入其他机 / 关闭会话并进这里（终端上方不再单占一行）。 -->
        <div ref="barSlot" class="ch-bar" data-testid="companion-bar"></div>
        <div v-if="showMetrics" class="ch-metrics" data-testid="companion-metrics">
          <AgentQuotaChip :session="session" />
          <span
            v-if="ratio !== null"
            class="ch-ctx"
            :class="`lv-${level}`"
            :title="t('tasks.context.title', { pct, used: formatTokens(session.context!.used), window: formatTokens(session.context!.window) })"
            data-testid="companion-context"
          >
            <MeterRing :used="pct" :level="level" />
            <span class="ch-ctx-full">{{ t('tasks.context.chip', { pct }) }}</span>
            <span class="ch-ctx-short" aria-hidden="true">{{ pct }}%</span>
          </span>
        </div>
        <button
          v-if="canClose"
          type="button"
          class="ch-btn"
          :disabled="closeDisabled"
          :title="closeTitle"
          data-testid="companion-close"
          @click="confirmClose = true"
        >{{ closeLabel }}</button>
        <button v-if="canHandoff" type="button" class="ch-btn" :class="{ warn: level !== 'ok' || ended }" data-testid="companion-handoff" @click="handoff.open(group.key)">
          {{ t('tasks.handoff.entry') }}
        </button>
        <button v-else-if="canBack" type="button" class="ch-btn" data-testid="companion-back" @click="emit('select', group.main!.id)">
          {{ t('tasks.member.backToMain') }}
        </button>
        <button v-if="group.taskId && !embedded" type="button" class="ch-btn" :title="t('actionCodename.rename.entryTitle')" data-testid="companion-rename" @click="emit('rename')">{{ t('actionCodename.rename.entry') }}</button>
      </div>
    </div>

    <DispatcherNoticeToggle v-if="role === 'member' && !ended && session.notifyDispatcher" class="ch-dispatch" :session-id="session.id" :notice="session.notifyDispatcher" />

    <!-- 页头是容器查询的包含块，fixed 的遮罩会被它框住：确认框送到 body 上。 -->
    <Teleport to="body">
      <ConfirmDialog
        :open="confirmClose"
        danger
        :title="t('tasks.member.closeConfirm.title')"
        :message="t('tasks.member.closeConfirm.desc')"
        :confirm-label="t('tasks.member.closeConfirm.ok')"
        @confirm="doClose"
        @cancel="confirmClose = false"
      />
    </Teleport>

    <AnchoredPopover :open="popOpen" :anchor="trigger" :width="460" :label="sh.goalTitle" testid="companion-head-pop" @close="popOpen = false">
      <div class="ch-pop">
        <div class="ch-pop-k">{{ sh.goal }}</div>
        <p class="ch-pop-goal">{{ fullTitle }}</p>
        <dl class="ch-pop-dl">
          <template v-if="machine"><dt>{{ sh.machine }}</dt><dd>{{ machine }}</dd></template>
          <template v-if="agent && !isShell"><dt>{{ sh.agent }}</dt><dd>{{ agent }}</dd></template>
          <template v-if="agent && !isShell">
            <dt>{{ sh.model }}</dt>
            <dd v-if="modelRaw" data-testid="companion-head-pop-model">{{ modelText }}</dd>
            <dd v-else data-testid="companion-head-pop-model" :title="snap.title">{{ t('modelSnap.modelUnknown') }}</dd>
          </template>
          <template v-if="agent && !isShell && (effortRaw || snap.effortUnknown)">
            <dt>{{ sh.effort }}</dt>
            <dd v-if="effortRaw" data-testid="companion-head-pop-effort" :title="effortRaw">{{ effortText }}</dd>
            <dd v-else data-testid="companion-head-pop-effort" :title="snap.title">{{ t('modelSnap.effortUnknown') }}</dd>
          </template>
          <template v-if="dir">
            <dt>{{ sh.dir }}</dt>
            <dd class="ch-pop-dir">
              <span class="mono">{{ dir }}</span>
              <button type="button" class="ch-copy" :title="sh.copyDir" :aria-label="sh.copyDir" data-testid="companion-head-copy" @click="copyDir">
                <i class="wb-ico" style="--src: url(/icons/wb/copy.svg)" aria-hidden="true"></i>
              </button>
            </dd>
          </template>
          <template v-if="notice"><dt>{{ sh.latest }}</dt><dd class="ch-pop-notice">{{ notice }}<span v-if="noticeAgo" class="ch-faint"> · {{ noticeAgo }}</span></dd></template>
        </dl>
      </div>
    </AnchoredPopover>
  </header>
</template>

<style scoped>
.ch {
  position: relative;
  flex: none;
  min-width: 0;
  border-bottom: 1px solid var(--line);
  /* ctp-line：额度小件（AgentQuotaChip）按这个容器宽度收短。 */
  container-type: inline-size;
  container-name: ch ctp-line;
}
/* 两行：标题行 26px + 细元信息行 18px；容器够宽时元信息并进标题行。 */
.ch-in {
  display: grid;
  align-items: center;
  min-width: 0;
  padding: 5px 16px;
  /* 标题至少留 14em（容器的六成封顶），不让按钮把它挤成两三个字。 */
  grid-template-columns: minmax(min(14em, 60cqw), 1fr) auto;
  grid-template-areas: 'title act' 'meta meta';
  column-gap: 12px;
  row-gap: 1px;
}
.ch-title { grid-area: title; height: 26px; display: flex; align-items: center; gap: 7px; min-width: 0; }
.ch-bar { display: contents; }
.ch-act { grid-area: act; display: flex; align-items: center; justify-content: flex-end; gap: 6px; min-width: 0; }
.ch-meta {
  grid-area: meta; height: 18px; padding-left: 2px;
  display: flex; align-items: center; gap: 10px; min-width: 0;
  font-size: 12px; color: var(--ink-2); white-space: nowrap;
}
@container ch (min-width: 1480px) {
  .ch-in { grid-template-columns: auto minmax(0, 1fr) auto; grid-template-areas: 'title meta act'; padding: 6px 16px; }
  .ch-title { max-width: 44cqw; }
  .ch-meta { padding-left: 4px; }
  .ch-meta::before { content: ''; flex: none; width: 1px; height: 14px; background: var(--line); margin-right: 2px; }
}
/* 代号页里主对话不重复代号：标题位只剩角色与状态，够宽时（≥ 1280px）元信息直接并进同一行；
   再窄就仍按两行排，免得元信息被挤得只剩几个字。 */
@container ch (min-width: 1280px) {
  .notitle .ch-in { grid-template-columns: auto minmax(0, 1fr) auto; grid-template-areas: 'title meta act'; padding: 6px 16px; }
  .notitle .ch-meta::before { content: none; }
}

.ch-role {
  flex: none; font-size: 11px; font-weight: 700; line-height: 1; padding: 4px 6px; border-radius: 5px;
  color: var(--azure-strong); background: var(--azure-wash); white-space: nowrap;
}
.ch-role.role-main { color: var(--on-accent); background: var(--azure-strong); }
.ch-role.role-former { color: var(--ink-2); background: color-mix(in srgb, var(--ink) 10%, transparent); }
.ch-dot { flex: none; position: relative; width: 7px; height: 7px; border-radius: 50%; background: var(--azure); }
.ch-dot[data-status='working'],
.ch-dot[data-status='starting'] { animation: wb-breathe 1.6s ease-in-out infinite; }
/* 等待图标比点大：居中叠在原来 7px 的位置上，名字不动。 */
.ch-dot.holding { background: none; animation: none; }
.ch-hold { position: absolute; left: -3px; top: -3px; width: 13px; height: 13px; }
.ch-dot[data-status='waiting'] { background: var(--gold); }
.ch-dot[data-status='stopped'],
.ch-dot[data-status='failed'] { background: var(--verm-ink); }
.ch-dot[data-status='offline'] { background: var(--ink-faint); }
.ch-dot[data-status='ended'] { background: none; border: 1.5px solid var(--ink-faint); box-sizing: border-box; }
.ch-name {
  display: inline-flex; align-items: center; gap: 3px; min-width: 0; max-width: 100%;
  margin: 0; padding: 2px 4px 2px 2px; border: 0; border-radius: 6px; background: none; cursor: pointer;
  font: inherit; font-size: 15px; font-weight: 600; color: var(--ink); line-height: 1.3;
}
.ch-name.bare { padding: 4px; }
.ch-name:hover, .ch-name[aria-expanded='true'] { background: color-mix(in srgb, var(--ink) 6%, transparent); }
.ch-name:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.ch-name-t { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ch-caret { flex: none; width: 12px; height: 12px; color: var(--ink-faint); transition: transform .18s; }
.ch-name[aria-expanded='true'] .ch-caret { transform: rotate(180deg); }
.ch-ended { flex: none; font-size: 11.5px; color: var(--ink-2); border: 1px solid var(--line); border-radius: 9px; padding: 1px 7px; white-space: nowrap; }

.ch-mi { flex: none; display: inline-flex; align-items: center; gap: 4px; min-width: 0; max-width: 100%; }
.ch-mi .wb-ico { width: 12px; height: 12px; opacity: .85; }
.ch-dir { font: inherit; color: inherit; background: none; border: 0; padding: 1px 3px; margin: 0 -3px; border-radius: 4px; cursor: copy; flex: 0 4 auto; }
.ch-dir:hover { color: var(--azure); background: var(--azure-wash); }
.ch-dir:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.ch-group { color: inherit; text-decoration: none; }
.ch-group:hover { color: var(--ink); }
.ch-group-t { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 24ch; }
.ch-dir-t { min-width: 0; overflow: hidden; text-overflow: ellipsis; max-width: 28ch; }
/* 模型与思考深度：窄处先于目录收短，省略号截断，悬停看全称。 */
.ch-model { flex: 0 4 auto; min-width: 7em; }
.ch-model-t { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
/* 深度确认状态与工具没接上（页头窄时模型与目录先收短，这两个标签后收）：小标签，永远一行（页头元信息行高度固定）；太窄时用省略号收短，完整的话在悬停提示里。
   没接上 / 不支持用金色提醒，确认中与已生效保持中性。 */
.ch-state { display: block; flex: 0 1 auto; min-width: 5em; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 11.5px; line-height: 1.4; padding: 0 7px; border: 1px solid var(--line); border-radius: 9px; color: var(--ink-2); }
.ch-state.es-confirmed { color: var(--azure-ink); border-color: var(--azure); }
.ch-state.es-rejected, .ch-state.es-warn { color: var(--gold-ink); border-color: var(--gold); background: var(--gold-wash); }
:root[data-theme='dark'] .ch-state.es-rejected, :root[data-theme='dark'] .ch-state.es-warn { color: var(--gold); background: var(--gold-wash); border-color: var(--gold-line); }
.mono-s { font-family: var(--mono, ui-monospace, monospace); font-size: 11.5px; }
/* 基础宽度 0：只分剩下的空间；负外边距抵掉它带来的那一段间距，出现与消失时前面各项的位置与宽度不变。 */
.ch-tools { flex: 1 1 0; min-width: 0; display: flex; align-items: center; margin-left: -10px; padding-left: 10px; overflow: hidden; }
.ch-tools .ch-state { min-width: 0; }
.ch-notice { flex: 1 1 0; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 12px; color: var(--azure-strong); }
.ch-pop-notice { color: var(--azure-strong); }
.ch-notice-k { color: var(--ink-2); margin-right: 6px; }
:root[data-theme='dark'] .ch-notice, :root[data-theme='dark'] .ch-pop-notice { color: var(--azure-ink); }

.ch-metrics { flex: none; display: inline-flex; align-items: center; gap: 2px; }
/* 上下文与额度同一套紧凑指标：24px 高、小环 + 12px 文字、同样的水位配色（MeterRing）。 */
.ch-ctx { display: inline-flex; align-items: center; gap: 6px; height: 24px; padding: 0 7px 0 5px; font-size: 12px; font-variant-numeric: tabular-nums; color: var(--ink-2); white-space: nowrap; }
.ch-ctx.lv-low { color: var(--gold-ink); }
.ch-ctx.lv-critical { color: var(--verm-ink); font-weight: 600; }
.ch-ctx-short { display: none; }
.ch-btn {
  flex: none; display: inline-flex; align-items: center; justify-content: center; height: 25px; box-sizing: border-box;
  font: inherit; font-size: 12px; font-weight: 500; padding: 0 10px; border-radius: 7px; white-space: nowrap;
  border: 1px solid var(--line); background: none; color: var(--ink-2); cursor: pointer;
}
.ch-btn:hover:not(:disabled) { color: var(--ink); border-color: var(--ink-faint); }
.ch-btn:disabled { opacity: .55; cursor: default; }
/* 提醒态：仍是描边按钮，只把描边与文字换成金色系（暗色下 --gold-ink 自动提亮）。 */
.ch-btn.warn { border-color: var(--gold); color: var(--gold-ink); }
.ch-btn.warn:hover { color: var(--gold-ink); border-color: var(--gold-ink); }
.ch-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
:root[data-theme='dark'] .ch-role:not(.role-main):not(.role-former) { color: var(--azure-ink); }
:root[data-theme='dark'] .ch-role.role-main { background: var(--azure-ink); border-color: var(--azure-ink); color: var(--paper); }
.ch-dispatch { padding: 0 16px 6px; }

/* 窄处：上下文去掉字只留百分比，目录尾段收得更短。 */
@container ch (max-width: 900px) {
  /* 带深度状态标签的元信息行仍是一行 18px：标签不缩，目录让出宽度（可截断），群组收起。 */
  .ch-meta.has-state .ch-state { flex: none; }
  .ch-meta.has-state .ch-dir { flex: 0 1 auto; min-width: 0; }
  .ch-meta.has-state .ch-group { display: none; }
  .ch-ctx-full { display: none; }
  .ch-ctx-short { display: inline; }
  .ch-ctx { padding: 0 4px; gap: 4px; }
  .ch-dir-t { max-width: 16ch; }
}
/* 很窄（< 560px）：折成三行（标题 / 按钮 / 元信息），不截按钮。 */
@container ch (max-width: 560px) {
  .ch-role { display: none; }
  .ch-in { grid-template-areas: 'title' 'act' 'meta'; grid-template-columns: minmax(0, 1fr); row-gap: 3px; }
  .ch-act { justify-content: flex-start; flex-wrap: wrap; row-gap: 4px; }
  /* 成员：额度与上下文放到名字那一行的右端，按钮行照旧，页头不变高。 */
  .side .ch-in { position: relative; }
  .side .ch-title { padding-right: 88px; }
  .side .ch-metrics { position: absolute; right: 12px; top: 6px; height: 26px; }
}

/* ── 标题浮层 ── */
/* 外壳（圆角 / 描边 / 阴影 / 落位 / 层级 / 超高滚动）由 AnchoredPopover 给；这里只管里面的排版。 */
.ch-pop { padding: 6px 8px 4px; }
.ch-pop-k { font-size: 11.5px; color: var(--ink-faint); margin-bottom: 4px; }
.ch-pop-goal { margin: 0 0 10px; font-size: 14px; line-height: 1.65; color: var(--ink); text-wrap: pretty; line-break: strict; word-break: normal; overflow-wrap: anywhere; }
.ch-pop-dl { display: grid; grid-template-columns: auto minmax(0, 1fr); gap: 4px 12px; margin: 0; font-size: 12.5px; }
.ch-pop-dl dt { color: var(--ink-faint); white-space: nowrap; }
.ch-pop-dl dd { margin: 0; color: var(--ink-2); min-width: 0; line-height: 1.55; overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.ch-pop-dir { display: flex; align-items: flex-start; gap: 6px; }
.ch-pop-dir .mono { min-width: 0; font-family: var(--mono, ui-monospace, monospace); font-size: 12px; overflow-wrap: anywhere; }
.ch-copy { flex: none; display: inline-grid; place-items: center; width: 22px; height: 22px; padding: 0; border: 1px solid var(--line); border-radius: 6px; background: none; color: var(--ink-2); cursor: pointer; }
.ch-copy:hover { color: var(--azure); border-color: var(--azure-soft); }
.ch-copy:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.ch-copy .wb-ico { width: 12px; height: 12px; }
.ch-faint { color: var(--ink-2); }
@media (prefers-reduced-motion: reduce) {
  .ch-caret { transition: none; }
  .ch-dot[data-status='working'],
  .ch-dot[data-status='starting'] { animation: none; }
}
</style>
