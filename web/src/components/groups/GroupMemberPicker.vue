<script setup lang="ts">
// 拉人进群的两种方式：默认「新开对话入群」（每位一栏：电脑 → 智能体 → 模型 → 思考深度 + 角色与要求，可一次加几位）；
// 次要的「从进行中的对话里选」保留——手上已经有聊到一半的对话时，直接带着它的上下文进群，比新开再交代一遍省事。
// 整个弹框只有这一块会变长，所以只有它自己滚动。
import './groupsTone.css'
import { computed } from 'vue'
import { t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import GroupAvatar from './GroupAvatar.vue'
import GroupMemberForm from './GroupMemberForm.vue'
import { blankDraft, type MemberPick, type NewMemberDraft } from './memberDraft'
import { useFleetStore } from '../../stores/fleet'
import { sessionLabel } from '../../util/format'
import { agentName } from './groupsModel'

const props = defineProps<{ inGroup?: (sessionId: string) => boolean }>()
const pick = defineModel<MemberPick>({ required: true })
const g = (key: string, p?: TParams) => t(key as MessageKey, p)

// 「从进行中的对话里选」的候选：这个账号下在跑的智能体对话（终端、记忆整理除外）；忙的等这一轮结束再收到，电脑离线的上线后收到。
const fleet = useFleetStore()
const candidates = computed(() =>
  fleet.sessions
    .filter((s) => s.running && (!s.kind || s.kind === 'agent') && !!s.agent && !s.purpose)
    .map((s) => ({
      sessionId: s.id,
      title: sessionLabel(s),
      machine: fleet.machineLabel(s.machineId),
      agent: agentName(s),
      vendor: s.vendor,
      busy: s.phase === 'turn_running',
      offline: fleet.machines.find((m) => m.id === s.machineId)?.online === false,
    })),
)
const list = computed(() => candidates.value.filter((c) => !pick.value.filter || `${c.title}${c.machine}${c.agent}`.toLowerCase().includes(pick.value.filter.toLowerCase())))
function toggle(sid: string) {
  const picked = pick.value.picked.includes(sid) ? pick.value.picked.filter((x) => x !== sid) : [...pick.value.picked, sid]
  pick.value = { ...pick.value, picked }
}
function setDraft(i: number, d: NewMemberDraft) {
  const drafts = pick.value.drafts.slice()
  drafts[i] = d
  pick.value = { ...pick.value, drafts }
}
</script>

<template>
  <div class="gmp">
    <div class="gmp-tabs" role="tablist">
      <button type="button" role="tab" :aria-selected="pick.mode === 'new'" :class="{ on: pick.mode === 'new' }" data-testid="gmp-tab-new" @click="pick = { ...pick, mode: 'new' }">{{ g('groups.join.tabNew') }}</button>
      <button type="button" role="tab" :aria-selected="pick.mode === 'pick'" :class="{ on: pick.mode === 'pick' }" data-testid="gmp-tab-pick" @click="pick = { ...pick, mode: 'pick' }">{{ g('groups.join.tabPick') }}</button>
    </div>
    <template v-if="pick.mode === 'new'">
      <div class="gmp-scroll">
        <GroupMemberForm
          v-for="(d, i) in pick.drafts"
          :key="i"
          :model-value="d"
          :index="i"
          :removable="pick.drafts.length > 1"
          @update:model-value="(v) => setDraft(i, v)"
          @remove="pick = { ...pick, drafts: pick.drafts.filter((_, j) => j !== i) }"
        />
        <button type="button" class="gmp-add" @click="pick = { ...pick, drafts: [...pick.drafts, blankDraft()] }">+ {{ g('groups.join.addRow') }}</button>
      </div>
      <small class="gmp-hint">{{ g('groups.join.costHint') }}</small>
    </template>
    <template v-else>
      <input v-model="pick.filter" class="gmp-filter" :placeholder="g('groups.pick.search')" />
      <div class="gmp-scroll picks">
        <label v-for="c in list" :key="c.sessionId" class="pick" :class="{ dis: props.inGroup?.(c.sessionId) }">
          <input type="checkbox" :disabled="props.inGroup?.(c.sessionId)" :checked="props.inGroup?.(c.sessionId) || pick.picked.includes(c.sessionId)" @change="toggle(c.sessionId)" />
          <GroupAvatar :vendor="c.vendor" :size="22" :dim="c.offline" />
          <span class="mcol"><span class="mn">{{ c.title }}</span><span class="where">{{ c.machine }} · {{ c.agent }}</span></span>
          <span v-if="props.inGroup?.(c.sessionId)" class="note">{{ g('groups.pick.inGroup') }}</span>
          <span v-else-if="c.offline" class="note">{{ g('groups.pick.offline') }}</span>
          <span v-else-if="c.busy" class="note">{{ g('groups.pick.busy') }}</span>
        </label>
      </div>
      <small class="gmp-hint">{{ g('groups.join.pickHint') }}</small>
    </template>
  </div>
</template>

<style scoped>
.gmp { display: flex; flex-direction: column; gap: 8px; flex: 1 1 auto; min-height: 0; }
.gmp-tabs { flex: none; display: inline-flex; align-self: flex-start; gap: 2px; padding: 2px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper-2); }
.gmp-tabs button { height: 28px; padding: 0 12px; border: 0; border-radius: 7px; background: none; color: var(--ink-2); font: inherit; font-size: 13px; cursor: pointer; }
.gmp-tabs button.on { background: var(--paper); color: var(--ink); box-shadow: 0 1px 2px rgba(var(--shadow-rgb), .12); font-weight: 600; }
.gmp-scroll { flex: 1 1 auto; min-height: 140px; overflow: auto; }
.gmp-add { width: 100%; height: 34px; border: 1px dashed var(--line-2); border-radius: 10px; background: none; color: var(--gt-accent); font: inherit; font-size: 13px; cursor: pointer; }
.gmp-add:hover { background: var(--paper-2); }
.gmp-hint { flex: none; color: var(--gt-meta); font-size: 12px; line-height: 1.5; }
.gmp-filter { flex: none; height: 32px; padding: 0 10px; border: 1px solid var(--line-2); border-radius: 8px; background: var(--paper); color: var(--ink); font: inherit; }
.picks { border: 1px solid var(--line); border-radius: 8px; }
.pick { display: flex; align-items: center; gap: 10px; padding: 7px 10px; border-bottom: 1px solid var(--line); cursor: pointer; }
.pick:last-child { border-bottom: 0; }
.pick.dis { opacity: .55; }
.mcol { display: flex; flex-direction: column; min-width: 0; flex: 1; }
.mn { font-size: 13px; color: var(--ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.where, .note { font-size: 12px; color: var(--gt-meta); white-space: nowrap; }
</style>
