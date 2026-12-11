<script setup lang="ts">
// 左栏里的群聊卡片：与会话、行动、终端并列，一眼能分出来——
// 行首是群聊图标（状态点压在图标右下角，与其它卡片的状态点同一套颜色语义）；
// 卡片是「叠起来的两层」（下面露出一道边），只有群聊是这个形态；
// 第二行是成员头像组（各自智能体的标识）+ 话题状态，第三行是未读条数和最新一条发言（还没读到发言时写话题名）。
// 状态只改这几处已有位置的颜色与文字，不在卡片外加条。
import './groupsTone.css'
import { computed } from 'vue'
import { useGroupsStore } from '../../stores/groups'
import { listTime } from '../../views/actionCenter/timeText'
import type { GroupView } from '../../wire/events'
import GroupAvatar from './GroupAvatar.vue'
import { g, isJoinFailed, isJoining } from './groupsModel'

const props = defineProps<{ group: GroupView; selected: boolean; past?: boolean }>()
const emit = defineEmits<{ pick: [] }>()
const groups = useGroupsStore()

// 状态点：在讨论 = 蓝（有人在想时呼吸）；用量或轮数到上限 = 金（要你来定）；你暂停的 = 灰；话题已结束 = 空心。
const dot = computed(() => {
  const tp = props.group.topic
  if (!tp || tp.state === 'ended') return 'done'
  if (tp.state === 'paused') return tp.pauseReason === 'owner' ? 'idle' : 'waiting'
  return 'running'
})
const thinking = computed(() => props.group.members.some((m) => m.state === 'thinking'))
const stateText = computed(() => {
  const tp = props.group.topic
  if (!tp) return g('groups.list.idle')
  if (tp.state === 'paused') return g(tp.pauseReason === 'budget' ? 'groups.state.pausedBudget' : tp.pauseReason === 'rounds' ? 'groups.state.pausedRounds' : 'groups.list.paused')
  if (tp.state === 'ending') return g('groups.state.ending')
  if (tp.state === 'ended') return g('groups.list.ended')
  return g('groups.card.round', { n: tp.round, max: tp.maxRounds })
})
const unread = computed(() => (props.selected ? 0 : props.group.unread ?? 0))
const lastText = computed(() => groups.lastSpeech(props.group.groupId)?.text ?? props.group.topic?.title ?? props.group.purpose)
</script>

<template>
  <div class="gc-row" :class="{ on: selected, past }" data-testid="ac-group-card" :data-state="dot">
    <button type="button" class="gc-item" :class="{ on: selected }" @click="emit('pick')">
      <span class="gc-name">
        <span class="gc-kind" role="img" :aria-label="`${g('groups.card.kind')} · ${stateText}`">
          <i class="wb-ico" style="--src: url(/icons/wb/group.svg)" aria-hidden="true"></i>
          <i class="gc-dot" :class="{ still: dot === 'running' && !thinking }" :data-state="dot" aria-hidden="true"></i>
        </span>
        <b>{{ group.name }}</b>
        <small class="gc-time">{{ listTime(group.latestAt) }}</small>
      </span>
      <span class="gc-meta">
        <span class="gc-avs" :aria-label="g('groups.list.members', { n: group.members.length })" role="img">
          <GroupAvatar v-for="m in group.members.slice(0, 4)" :key="m.memberId" :vendor="m.vendor" :size="18" round :dim="m.offline || isJoining(m) || isJoinFailed(m)" />
        </span>
        <span class="gc-state" :data-state="dot">{{ stateText }}</span>
      </span>
      <span class="gc-last"><b v-if="unread" class="gc-unread">{{ g('groups.card.unread', { n: unread }) }}</b>{{ lastText }}</span>
    </button>
  </div>
</template>

<style scoped>
/* 尺寸、选中态与左栏其它卡片一致（.ac-item / .ts-item）；形态是「叠起的两层」。 */
.gc-row { position: relative; margin-bottom: 8px; padding-bottom: 4px; }
.gc-row::after { content: ''; position: absolute; left: 8px; right: 8px; bottom: 0; height: 10px; border: 1px solid var(--line-2); border-top: 0; border-radius: 0 0 9px 9px; background: var(--paper-3); }
.gc-item { position: relative; z-index: 1; display: block; width: 100%; padding: 8px 9px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper-2); font: inherit; text-align: left; cursor: pointer; color: inherit; box-shadow: 0 1px 2px rgba(var(--shadow-rgb), .08); }
.gc-row:hover > .gc-item { background: var(--paper-3); }
.gc-item.on, .gc-row:hover > .gc-item.on { border-color: var(--azure-soft); background: var(--azure-wash); }
.gc-row.on::after { border-color: var(--azure-soft); }
.gc-row.past:not(.on) .gc-item { box-shadow: none; }
.gc-name { display: flex; align-items: center; gap: 7px; min-width: 0; color: var(--ink); font-size: 13px; font-weight: 600; }
.gc-name b { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-weight: inherit; }
.gc-row.past:not(.on) .gc-name b { color: var(--ink-2); }
.gc-kind { position: relative; flex: none; width: 14px; height: 14px; }
.gc-kind .wb-ico { width: 14px; height: 14px; color: var(--ink-2); }
.gc-time { flex: none; margin-left: auto; padding-left: 6px; color: var(--gt-meta); font-size: 11.5px; font-weight: 400; white-space: nowrap; }
.gc-meta { display: flex; align-items: center; gap: 6px; min-width: 0; margin-top: 4px; padding-left: 21px; font-size: 12px; color: var(--ink-2); }
.gc-avs { flex: none; display: inline-flex; }
.gc-avs > * + * { margin-left: -5px; }
.gc-avs :deep(.gav) { box-shadow: 0 0 0 1.5px var(--paper-2); }
.gc-state { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.gc-state[data-state='waiting'] { color: var(--gt-warn); }
.gc-state[data-state='done'], .gc-state[data-state='idle'] { color: var(--gt-meta); }
.gc-unread { margin-right: 6px; color: var(--gt-accent); font-weight: 600; }
.gc-last { display: block; margin-top: 2px; padding-left: 21px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 12px; color: var(--gt-meta); }
/* 状态点：与左栏 .ac-dot 同一套语义，压在图标右下角。 */
.gc-dot { position: absolute; right: -3px; bottom: -3px; box-sizing: border-box; width: 7px; height: 7px; border-radius: 50%; background: var(--azure); box-shadow: 0 0 0 1.5px var(--paper-2); animation: gc-breathe 1.6s ease-in-out infinite; }
.gc-dot.still { animation: none; }
.gc-dot[data-state='idle'] { background: var(--ink-faint); animation: none; }
.gc-dot[data-state='waiting'] { background: var(--gold); animation: none; }
.gc-dot[data-state='done'] { background: var(--paper-2); border: 1.5px solid var(--ink-2); animation: none; }
.gc-item.on .gc-dot, .gc-row:hover .gc-dot { box-shadow: 0 0 0 1.5px var(--paper-3); }
@keyframes gc-breathe { 0%, 100% { opacity: 1; } 50% { opacity: .45; } }
@media (prefers-reduced-motion: reduce) { .gc-dot { animation: none; } }
@media (max-width: 760px) { .gc-row { flex: 0 0 auto; width: 216px; margin: 0; } }
</style>
