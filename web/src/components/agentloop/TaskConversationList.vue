<script setup lang="ts">
// 「陪同」行动的对话树：主对话 → 任务对话 → 交接前的主对话，一行一个会话。
// 挂在行动页左栏选中的那一条行动下面；点一行，右栏原地换成那个会话的终端（不跳页、不经中转）。
// 主对话行带「主」标识与上下文用量；用量过线或主对话已结束时，「交接」按钮常显，否则悬停才显。
import { computed, onMounted, ref, watch } from 'vue'
import {
  agentWorkLabel,
  agentWorkStatus,
  agentWorkTip,
  contextRatio,
  contextLevel,
  formatTokens,
  CONTEXT_HANDOFF_HINT,
  stoppedStopOf,
  type WorkGroup,
} from '../../stores/agentWork'
import { describeModelStopStatus } from '../../i18n/modelStop'
import MeterRing from '../MeterRing.vue'
import SessionLaneTag from './SessionLaneTag.vue'
import AgentMark from './AgentMark.vue'
import { fetchSupportedAgents } from '../../api/supportedAgents'
import { agentDisplayOf, setAgentLooks } from '../../util/agentDisplay'
import { useFleetStore } from '../../stores/fleet'
import { useModelLabels } from '../../composables/useModelLabels'
import { modelDisplayName } from '../../util/modelLabel'
import { choiceLabels } from '../../util/sessionChoices'
import { useHandoffStore } from '../../stores/handoff'
import { sessionTreeLabel } from '../../util/format'
import { locale, t } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import { useSessionDraftsStore } from '../../stores/sessionDrafts'
import { watchlistOf } from '../../stores/sessionWatchlist'
import { holdChipText, holdKind, holdTip } from '../../util/watchHolds'
import type { Session } from '../../wire/view'

const props = defineProps<{ group: WorkGroup; selectedId: string }>()
const emit = defineEmits<{ select: [Session] }>()
const fleet = useFleetStore()
const handoff = useHandoffStore()
const drafts = useSessionDraftsStore()
// 行首的智能体标识按登记表取图标与动作；接口有一小时缓存，同页只请求一次，没返回之前先用通用图标。
onMounted(() => {
  void fetchSupportedAgents().then(setAgentLooks).catch(() => {})
})
const draftWord = computed(() => chatMessages[locale.value].draftBadge)
// 输入框里留着没发出的话、而且不是现在打开的这个对话：行尾挂「草稿」小标。
const hasDraft = (s: Session) => s.id !== props.selectedId && drafts.has(s.id)

// 活跃的任务对话直接列；已结束的（含交接前的主对话）折进「已结束」小组，默认收起——
// 它们是次要信息，有需要时才点开（用户 2026-10-03）。选中的那个在里面时自动展开。
const activeMembers = computed(() => props.group.members.filter((s) => agentWorkStatus(s) !== 'ended'))
const endedRows = computed(() => [
  ...props.group.members.filter((s) => agentWorkStatus(s) === 'ended').map((s) => ({ s, former: false })),
  ...props.group.former.map((s) => ({ s, former: true })),
])
const endedOpen = ref(false)
watch(
  () => props.selectedId,
  (id) => {
    if (endedRows.value.some((r) => r.s.id === id)) endedOpen.value = true
  },
  { immediate: true },
)

// 成员答完了一轮、却在等观察结果或定时回来：「后台在跑」那一格改说它在等什么（等观察结果 / 等它决定 / 观察已结束，待它接手 / 定时 HH:mm）。
function holdsOf(s: Session) {
  const st = agentWorkStatus(s)
  return st === 'background' || st === 'roundDone' ? watchlistOf(s) : undefined
}
function statusChip(s: Session): string {
  // 结束行动时选了要收起它：正在收起 / 机器离线待上线收起，比一般状态更要紧。
  if (s.task?.tidy === 'tidying') return t('tasks.chip.tidying')
  if (s.task?.tidy === 'offline') return t('tasks.chip.tidyOffline')
  const holds = holdChipText(holdsOf(s))
  if (holds) return holds
  switch (agentWorkStatus(s)) {
    case 'waiting':
      return t('agentWork.status.waiting')
    case 'stopped': {
      const stop = stoppedStopOf(s)
      return stop ? describeModelStopStatus(stop, locale.value) : t('agentWork.status.stopped')
    }
    case 'failed':
      return t('tasks.chip.failed')
    case 'background':
      return t('agentWork.status.background')
    case 'roundDone':
      // 答完一轮是常态，行尾不加小标：行首 logo 旁的 zzZ 就是它；完整说法在悬停提示与读屏里。
      return ''
    case 'offline':
      return t('agentWork.status.offline')
    case 'ended':
      return t('agentWork.status.ended')
  }
  return ''
}
function dotClass(s: Session): string {
  return `st-${agentWorkStatus(s)}`
}
function pct(s: Session): number | null {
  const r = contextRatio(s)
  return r === null ? null : Math.round(r * 100)
}
function ctxLevel(s: Session): 'ok' | 'low' | 'critical' {
  return contextLevel(contextRatio(s))
}
function ctxTitle(s: Session): string {
  const c = s.context
  if (!c) return ''
  return t('tasks.context.title', { pct: pct(s) ?? 0, used: formatTokens(c.used), window: formatTokens(c.window) })
}
// 交接按钮常显：主对话已结束（任务没人主持了），或上下文过线。
function handoffProminent(g: WorkGroup): boolean {
  const m = g.main
  if (!m) return false
  return !m.running || (contextRatio(m) ?? 0) >= CONTEXT_HANDOFF_HINT
}
// 主对话行：任务名已经在上一行，这里只说是哪个智能体（机器等细节在悬停提示与右栏里）。
function mainLabel(s: Session): string {
  return s.agent
}
// 悬停提示：名称 · 状态 · 智能体名 · 模型 · 电脑，有最近进展再接在后面。模型读不到就不写这一段。
const { labelsFor } = useModelLabels()
// 悬停里的模型写显示名：会话自己带的名字优先，其次这台电脑上报的名字表，都没有才是取值本身（去掉服务商前缀）。
function rowModel(s: Session): string {
  const raw = s.model?.trim() ?? ''
  if (!raw) return ''
  return s.runtimeOptions?.modelLabel?.trim() || modelDisplayName(raw, { ...labelsFor(s.machineId, s.agent), ...choiceLabels(s.runtimeOptions?.choices) })
}
function rowTitle(s: Session, role: 'main' | 'member' | 'former'): string {
  const st = role === 'former' ? 'ended' : agentWorkStatus(s)
  let state: string
  if (s.task?.tidy === 'tidying') state = t('tasks.chip.tidying')
  else if (s.task?.tidy === 'offline') state = t('tasks.end.waitingOnline')
  else if (st === 'stopped') state = statusChip(s)
  else if (holdChipText(holdsOf(s))) state = holdTip(holdsOf(s)).split('\n').join(' · ') || holdChipText(holdsOf(s))
  else state = agentWorkTip(st)
  const parts = [role === 'main' || role === 'former' ? sessionTreeLabel(s) : agentWorkLabel(s), state, agentDisplayOf(s.agent) ?? s.agent]
  if (rowModel(s)) parts.push(rowModel(s))
  parts.push(fleet.machineLabel(s.machineId))
  if (s.lastNotice?.text?.trim()) parts.push(s.lastNotice.text.trim())
  return parts.filter(Boolean).join(' · ')
}
</script>

<template>
  <div class="tt-rows" data-testid="task-conversations">
    <!-- 主对话：你和它商量这个任务，它派出、协调下面的任务对话。 -->
    <div
      v-if="group.main"
      class="tt-row role-main"
      :class="[dotClass(group.main), { sel: selectedId === group.main.id, ended: !group.main.running }]"
      role="button"
      tabindex="0"
      data-testid="task-main"
      :data-session-row="group.main.id"
      :title="rowTitle(group.main, 'main')"
      @click="emit('select', group.main)"
      @keydown.enter="emit('select', group.main)"
    >
      <AgentMark :session="group.main" :status="agentWorkStatus(group.main)" :hold="holdKind(holdsOf(group.main))" :hold-text="holdChipText(holdsOf(group.main))" />
      <span class="tt-main-tag" :title="t('tasks.main.hint')">{{ t('tasks.main.tag') }}</span>
      <span class="tt-row-name">{{ mainLabel(group.main) }}</span>
      <span
        v-if="pct(group.main) !== null && group.main.running"
        class="tt-ctx"
        :class="`lv-${ctxLevel(group.main)}`"
        :title="ctxTitle(group.main)"
        data-testid="task-main-context"
      >
        <MeterRing :used="pct(group.main) ?? 0" :level="ctxLevel(group.main)" :size="11" />
        {{ pct(group.main) }}%
      </span>
      <span v-else-if="statusChip(group.main)" class="tt-chip">{{ statusChip(group.main) }}</span>
      <span v-if="hasDraft(group.main)" class="tt-draft" :data-testid="`tcl-draft-${group.main.id}`"><i class="wb-ico" style="--src: url(/icons/chat/pencil.svg)" aria-hidden="true"></i>{{ draftWord }}</span>
      <button
        v-if="group.taskId"
        type="button"
        class="tt-handoff"
        :class="{ prominent: handoffProminent(group) }"
        :title="t('tasks.handoff.entryTitle')"
        data-testid="task-handoff"
        @click.stop="handoff.open(group.key)"
      >
        {{ t('tasks.handoff.entry') }}
      </button>
    </div>
    <!-- 任务对话：一行一个，点了右栏就是那个会话。 -->
    <div
      v-for="s in activeMembers"
      :key="s.id"
      class="tt-row role-member"
      :class="[dotClass(s), { sel: selectedId === s.id, indent: !!group.main, ended: !s.running }]"
      role="button"
      tabindex="0"
      data-testid="task-member"
      :data-status="agentWorkStatus(s)"
      :data-session-row="s.id"
      :title="rowTitle(s, 'member')"
      @click="emit('select', s)"
      @keydown.enter="emit('select', s)"
    >
      <AgentMark :session="s" :status="agentWorkStatus(s)" :hold="holdKind(holdsOf(s))" :hold-text="holdChipText(holdsOf(s))" />
      <span
        v-if="s.task?.coordinator"
        class="tt-coord-tag"
        :title="t('tree.badge.coordTitle', { task: group.name })"
        data-testid="task-coord-tag"
      >{{ t('tasks.coord.tag') }}</span>
      <SessionLaneTag :session="s" />
      <span class="tt-row-name">{{ agentWorkLabel(s) }}</span>
      <span v-if="statusChip(s)" class="tt-chip">{{ statusChip(s) }}</span>
      <span v-if="hasDraft(s)" class="tt-draft" :data-testid="`tcl-draft-${s.id}`"><i class="wb-ico" style="--src: url(/icons/chat/pencil.svg)" aria-hidden="true"></i>{{ draftWord }}</span>
    </div>
    <!-- 已结束：一行折叠头，点开才列（已结束的任务对话 + 交接前的主对话）。 -->
    <template v-if="endedRows.length">
      <button
        type="button"
        class="tt-ended-head"
        :class="{ indent: !!group.main }"
        :aria-expanded="endedOpen"
        :aria-label="t('tasks.endedGroupToggle', { action: endedOpen ? t('tasks.hide') : t('tasks.show'), n: endedRows.length })"
        data-testid="task-ended-toggle"
        @click="endedOpen = !endedOpen"
      >
        <span class="tt-ended-caret" :class="{ open: endedOpen }" aria-hidden="true">▸</span>
        <span>{{ t('tasks.endedGroup') }}</span>
        <span class="tt-ended-n">{{ endedRows.length }}</span>
      </button>
      <template v-if="endedOpen">
        <div
          v-for="r in endedRows"
          :key="r.s.id"
          class="tt-row ended-row indent"
          :class="{ sel: selectedId === r.s.id, 'role-former': r.former }"
          role="button"
          tabindex="0"
          :data-testid="r.former ? 'task-former' : 'task-ended'"
          :data-session-row="r.s.id"
          :title="rowTitle(r.s, r.former ? 'former' : 'member')"
          @click="emit('select', r.s)"
          @keydown.enter="emit('select', r.s)"
        >
          <AgentMark :session="r.s" :status="r.former ? 'ended' : agentWorkStatus(r.s)" />
          <SessionLaneTag :session="r.s" />
          <span class="tt-row-name">{{ r.former ? sessionTreeLabel(r.s) : agentWorkLabel(r.s) }}</span>
          <span v-if="r.former" class="tt-chip">{{ t('tasks.former.tag') }}</span>
        </div>
      </template>
    </template>
  </div>
</template>

<style scoped>
.tt-rows {
  display: flex;
  flex-direction: column;
  gap: 1px;
  margin: 1px 0 6px 12px;
  min-width: 0;
  position: relative;
}
.tt-row {
  display: flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
  padding: 3px 6px;
  border-radius: 6px;
  font-size: 12px;
  color: var(--ink-2);
  cursor: pointer;
  position: relative;
}
.tt-row:hover {
  background: var(--paper-3);
}
.tt-row:focus-visible {
  outline: 2px solid var(--azure);
  outline-offset: -2px;
}
.tt-row.sel {
  color: var(--azure);
  background: var(--azure-wash);
  font-weight: 600;
}
/* 任务对话挂在主对话下面：缩进 + 一道竖向引导线，层级一眼看得出。 */
.tt-row.indent {
  margin-left: 12px;
}
.tt-row.indent::before {
  content: '';
  position: absolute;
  left: -7px;
  top: 0;
  bottom: 0;
  border-left: 1px solid var(--line);
}
.tt-row.role-main {
  color: var(--ink);
}
.tt-row-name {
  flex: 1 1000 auto;
  min-width: 0;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.tt-row.ended .tt-row-name,
.tt-row.ended-row .tt-row-name,
.tt-row.role-former .tt-row-name {
  color: var(--ink-faint);
}
.tt-main-tag {
  flex: none;
  font-size: 10px;
  font-weight: 700;
  line-height: 1;
  padding: 2px 4px;
  border-radius: 4px;
  color: var(--on-accent);
  background: var(--azure);
}
/* 分路标签在行里收成与「主」「协」同一尺寸的小徽标：不撑高行、不越出到相邻行。 */
.tt-row :deep(.session-lane .otg-row) {
  height: auto;
}
.tt-row :deep(.session-lane .otg-tag) {
  font-size: 10px;
  line-height: 1;
  padding: 2px 4px;
  border-radius: 4px;
}
.tt-coord-tag {
  flex: none;
  font-size: 10px;
  font-weight: 700;
  line-height: 1;
  padding: 2px 4px;
  border-radius: 4px;
  color: color-mix(in srgb, var(--teal-ink) 65%, var(--ink));
  background: var(--teal-wash);
  border: 1px solid color-mix(in srgb, var(--teal) 55%, transparent);
}
.tt-row.role-main.ended .tt-main-tag {
  color: var(--ink-2);
  background: color-mix(in srgb, var(--ink) 12%, transparent);
}
/* zzZ 的描边与行底同色：悬停、选中时跟着换。 */
.tt-row {
  --zz-halo: var(--paper-2);
}
.tt-row:hover {
  --zz-halo: var(--paper-3);
}
.tt-row.sel {
  --zz-halo: var(--azure-wash);
}
/* 🔴 行尾这几块（状态胶囊 / 草稿 / 上下文 / 交接）原先都是 flex:none：名字缩到 0 之后它们的总宽还能超出行宽，
   把侧栏滚动容器撑出横向滚动条——交接按钮悬停才出现、或主对话结束后常显时尤其明显。
   现在都允许收缩（min-width:0 + 裁切），而名字的收缩系数拉到 1000：先由名字吃掉全部不足，
   缩到 0 才轮到它们，所以宽度够用时这几块一像素都不会被裁。
   （系数不能写成 0.01 这类小数：flex 规范规定未冻结项的系数之和小于 1 时只吸收对应比例的溢出，名字冻结后它们几乎不缩。） */
.tt-chip {
  flex: 0 1 auto;
  min-width: 0;
  overflow: hidden;
  white-space: nowrap;
  text-overflow: ellipsis;
  font-size: 10px;
  line-height: 1;
  border-radius: 4px;
  padding: 3px 5px;
  color: var(--ink-2);
  background: color-mix(in srgb, var(--ink) 8%, transparent);
}
.st-waiting .tt-chip {
  color: var(--gold-ink);
  background: var(--gold-wash);
}
.st-stopped .tt-chip,
.st-failed .tt-chip {
  color: var(--verm-ink);
  background: color-mix(in srgb, var(--verm-ink) 10%, transparent);
}
/* 「草稿」小标：输入框里留着没发出的话；不截断、不变色。 */
.tt-draft { flex: 0 1 auto; min-width: 0; overflow: hidden; display: inline-flex; align-items: center; gap: 3px; margin-left: auto; font-size: 11.5px; color: var(--ink-2); white-space: nowrap; }
.tt-draft .wb-ico { width: 10px; height: 10px; }
.tt-ctx {
  flex: 0 1 auto;
  min-width: 0;
  overflow: hidden;
  white-space: nowrap;
  display: inline-flex;
  align-items: center;
  gap: 4px;
  font-size: 10.5px;
  font-variant-numeric: tabular-nums;
  color: var(--ink-2);
}
/* 与主对话页头的上下文 / 额度同一套小环与水位配色（MeterRing）。 */
.tt-ctx.lv-low {
  color: var(--gold-ink);
}
.tt-ctx.lv-critical {
  color: var(--verm-ink);
  font-weight: 600;
}
.tt-ended-head {
  display: flex;
  align-items: center;
  gap: 5px;
  margin-top: 2px;
  padding: 3px 6px;
  font: inherit;
  font-size: 11px;
  color: var(--ink-faint);
  background: none;
  border: 0;
  border-radius: 6px;
  cursor: pointer;
  text-align: left;
  position: relative;
}
.tt-ended-head.indent {
  margin-left: 12px;
}
.tt-ended-head:hover {
  color: var(--ink-2);
  background: var(--paper-3);
}
.tt-ended-caret {
  font-size: 9px;
  transition: transform 0.15s;
}
.tt-ended-caret.open {
  transform: rotate(90deg);
}
.tt-ended-n {
  font-variant-numeric: tabular-nums;
}
.ended-row .tt-row-name {
  font-size: 11.5px;
}
/* 交接按钮：平时悬停才出现；需要时（主对话结束 / 上下文过线）常显。 */
.tt-handoff {
  flex: 0 1 auto;
  min-width: 0;
  overflow: hidden;
  white-space: nowrap;
  text-overflow: ellipsis;
  display: none;
  font: inherit;
  font-size: 10.5px;
  font-weight: 600;
  line-height: 1;
  padding: 3px 6px;
  border-radius: 4px;
  border: 1px solid var(--line-2);
  color: var(--ink-2);
  background: var(--paper-2);
  cursor: pointer;
}
.tt-row.role-main:hover .tt-handoff,
.tt-row.role-main:focus-within .tt-handoff,
.tt-handoff.prominent {
  display: inline-block;
}
.tt-handoff.prominent {
  color: var(--gold-ink);
  border-color: color-mix(in srgb, var(--gold) 45%, transparent);
  background: var(--gold-wash);
}
.tt-handoff:hover {
  color: var(--ink);
  border-color: var(--ink-faint);
}
</style>
