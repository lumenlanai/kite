<script setup lang="ts">
// 两步开群：在「新建」里选「群聊」（或在对话页头点「拉进群聊」）→ 写话题、回车。
// 成员以小标签预填（上次那组；第一次用按派活分档推荐的三位），可以删、可以加；
// 群名取话题、发言规则用默认（每条 200 字 · 最多 5 轮 · 用量上限 $5），进群后都能改。
// 要一次设全（群名、目的、规则）时点「更多设置」打开完整的建群弹框。
// 外形与新建输入框同一套：大输入框 + 下面一条选项条。
import './groupsTone.css'
import { computed, nextTick, onMounted, ref } from 'vue'
import { useDispatchPolicyStore } from '../../stores/dispatchPolicy'
import { useFleetStore } from '../../stores/fleet'
import { useGroupsStore } from '../../stores/groups'
import { agentDisplayOf } from '../../util/agentDisplay'
import { sessionLabel } from '../../util/format'
import GroupAvatar from './GroupAvatar.vue'
import GroupMemberPicker from './GroupMemberPicker.vue'
import GroupModal from './GroupModal.vue'
import { groupToastOk } from './groupToast'
import { g } from './groupsModel'
import { blankPick, draftReady, type MemberPick } from './memberDraft'
import { chipsFromGroup, chipsFromTiers, chipsToMembers, groupNameOf, withSeed, type QuickChip } from './quickGroup'

const emit = defineEmits<{ created: [groupId: string]; back: [] }>()
const groups = useGroupsStore()
const fleet = useFleetStore()
const policy = useDispatchPolicyStore()

const machineLabel = (id: string) => fleet.machineLabel(id) || id
const agentLabel = (id: string) => agentDisplayOf(id) ?? id

// 预填：有群时取最近一个群的成员配置；第一次按派活分档推荐（分档读回来后补上，用户已经动过就不再改）。
const last = groups.list[0]
const chips = ref<QuickChip[]>(withSeed(groups.quickSeed, last ? chipsFromGroup(last, machineLabel, agentLabel) : []))
let touched = false
onMounted(async () => {
  void nextTick(() => input.value?.focus())
  if (last) return
  await policy.load()
  if (!touched) chips.value = withSeed(groups.quickSeed, chipsFromTiers(policy.tiers, machineLabel, agentLabel))
})

const topic = ref('')
const input = ref<HTMLTextAreaElement | null>(null)
const busy = ref(false)
const ok = computed(() => !!topic.value.trim() && chips.value.length >= 2 && !busy.value)
const hint = computed(() => (chips.value.length < 2 ? g('groups.quick.needTwo') : g('groups.quick.rules')))

function remove(key: string) {
  touched = true
  chips.value = chips.value.filter((c) => c.key !== key)
}

// 「+ 成员」：同一个拉人弹框（新开对话 / 从进行中的对话里选）。
const pickOpen = ref(false)
const pick = ref<MemberPick>(blankPick())
const pickCount = computed(() => (pick.value.mode === 'new' ? pick.value.drafts.filter(draftReady).length : pick.value.picked.length))
function openPick() {
  pick.value = blankPick()
  pickOpen.value = true
}
function submitPick() {
  touched = true
  const stamp = Date.now()
  const add: QuickChip[] = pick.value.mode === 'new'
    ? pick.value.drafts.filter(draftReady).map((d, i) => ({ key: `new_${stamp}_${i}`, label: `${agentLabel(d.agent)} · ${machineLabel(d.machineId)}`, vendor: d.agent, machine: machineLabel(d.machineId), draft: { ...d } }))
    : pick.value.picked.flatMap((sid) => {
      const s = fleet.sessions.find((x) => x.id === sid)
      return s ? [{ key: `s_${sid}`, label: sessionLabel(s), vendor: s.vendor || s.agent || '', machine: machineLabel(s.machineId), sessionId: sid }] : []
    })
  chips.value = [...chips.value, ...add]
  pickOpen.value = false
}

async function start() {
  if (!ok.value) return
  busy.value = true
  const title = topic.value.trim()
  const id = await groups.create({ name: groupNameOf(title), topic: title, purpose: '', members: chipsToMembers(chips.value), maxChars: 200, maxRounds: 5, budgetUsd: 5 })
  busy.value = false
  if (!id) return
  groups.quickOpen = false
  groupToastOk(g('groups.create.done2', { name: groupNameOf(title), n: chips.value.length }))
  emit('created', id)
}

function onKeydown(e: KeyboardEvent) {
  if (e.key !== 'Enter' || e.shiftKey || e.isComposing) return
  e.preventDefault()
  void start()
}
function more() {
  groups.createOpen = true
}
</script>

<template>
  <section class="gq" data-testid="group-quick">
    <h1 class="gq-title">{{ g('groups.quick.title') }}</h1>
    <div class="gq-box">
      <div class="gq-chips" data-testid="group-quick-chips">
        <span v-for="c in chips" :key="c.key" class="gq-chip" data-testid="group-quick-chip" :title="c.sessionId ? g('groups.quick.chipSession') : g('groups.quick.chipNew', { machine: c.machine })">
          <GroupAvatar :vendor="c.vendor" :size="18" round />
          <span class="gq-chip-t">{{ c.label }}</span>
          <button type="button" class="gq-x" :aria-label="g('groups.quick.removeChip', { name: c.label })" @click="remove(c.key)">×</button>
        </span>
        <button type="button" class="gq-add" data-testid="group-quick-add" @click="openPick">+ {{ g('groups.quick.add') }}</button>
      </div>
      <textarea
        ref="input"
        v-model="topic"
        class="gq-input"
        rows="2"
        :placeholder="g('groups.quick.placeholder')"
        data-testid="group-quick-topic"
        @keydown="onKeydown"
      ></textarea>
      <div class="gq-row">
        <span class="gq-hint" :class="{ warn: chips.length < 2 }" data-testid="group-quick-hint">{{ hint }}</span>
        <span class="gq-gap"></span>
        <button type="button" class="gq-send" :disabled="!ok" :aria-label="g('groups.quick.start')" :title="g('groups.quick.start')" data-testid="group-quick-start" @click="start">
          <i class="wb-ico" style="--src: url(/icons/wb/arrow-up.svg)" aria-hidden="true"></i>
        </button>
      </div>
    </div>
    <div class="gq-bar">
      <button type="button" class="gq-mode" data-testid="group-quick-mode" :title="g('groups.quick.back')" @click="emit('back')">
        <i class="wb-ico" style="--src: url(/icons/wb/group.svg)" aria-hidden="true"></i>{{ g('groups.quick.mode') }}<span class="gq-mode-x">{{ g('groups.quick.back') }}</span>
      </button>
      <span class="gq-gap"></span>
      <button type="button" class="gq-more" data-testid="group-quick-more" @click="more">{{ g('groups.quick.more') }}</button>
    </div>

    <GroupModal :open="pickOpen" :title="g('groups.pick.title')" wide tall @close="pickOpen = false">
      <GroupMemberPicker v-model="pick" />
      <template #actions>
        <button type="button" class="btn" @click="pickOpen = false">{{ g('groups.create.cancel') }}</button>
        <button type="button" class="btn primary" :disabled="!pickCount" @click="submitPick">{{ g('groups.quick.addN', { n: pickCount }) }}</button>
      </template>
    </GroupModal>
  </section>
</template>

<style scoped>
.gq { box-sizing: border-box; width: min(720px, 100%); margin: 0 auto; padding: 16vh 16px 24px; }
.gq-title { margin: 0 0 18px; text-align: center; font-size: 24px; font-weight: 600; color: var(--ink); }
.gq-box { position: relative; z-index: 3; padding: 10px 12px 8px; background: var(--paper); border: 1px solid var(--line); border-radius: 18px; box-shadow: 0 10px 30px -14px rgba(var(--shadow-rgb), .35); }
.gq-box:focus-within { border-color: var(--azure); }
.gq-chips { display: flex; flex-wrap: wrap; gap: 6px; margin-bottom: 6px; }
.gq-chip { display: inline-flex; align-items: center; gap: 6px; max-width: 240px; height: 26px; padding: 0 4px; border: 1px solid var(--line-2); border-radius: 13px; background: var(--paper-2); font-size: 12.5px; color: var(--ink); }
.gq-chip-t { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.gq-x { width: 18px; height: 18px; padding: 0; border: 0; border-radius: 50%; background: none; color: var(--ink-2); font: inherit; font-size: 14px; line-height: 1; cursor: pointer; }
.gq-x:hover { background: var(--paper-3); color: var(--ink); }
.gq-add { height: 26px; padding: 0 10px; border: 1px dashed var(--line-2); border-radius: 13px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; cursor: pointer; }
.gq-add:hover { color: var(--ink); border-color: var(--ink-2); }
.gq-input { display: block; width: 100%; box-sizing: border-box; min-height: 64px; padding: 4px 6px; resize: none; font: inherit; font-size: 15px; line-height: 1.6; color: var(--ink); background: transparent; border: 0; outline: 0; }
.gq-input::placeholder { color: var(--ink-2); }
.gq-row { display: flex; align-items: center; gap: 6px; }
.gq-gap { flex: 1; }
.gq-hint { padding-left: 6px; font-size: 12px; color: var(--gt-meta); }
.gq-hint.warn { color: var(--gt-warn); }
.gq-send { flex: none; display: inline-flex; align-items: center; justify-content: center; width: 32px; height: 32px; padding: 0; color: #fff; background: var(--azure); border: 0; border-radius: 50%; cursor: pointer; }
.gq-send .wb-ico { width: 16px; height: 16px; color: #fff; }
.gq-send:disabled { opacity: .45; cursor: default; }
.gq-bar { position: relative; z-index: 2; display: flex; align-items: center; gap: 2px; margin: -10px 14px 0; padding: 16px 8px 6px; background: var(--paper-2); border: 1px solid var(--line-2); border-top: 0; border-radius: 0 0 14px 14px; }
.gq-mode, .gq-more { display: inline-flex; align-items: center; gap: 6px; padding: 4px 9px; border: 0; border-radius: 8px; background: transparent; font: inherit; font-size: 13px; color: var(--ink-2); cursor: pointer; }
.gq-mode { color: var(--ink); background: var(--paper-3); }
.gq-mode .wb-ico { width: 14px; height: 14px; }
.gq-mode-x { margin-left: 4px; color: var(--gt-meta); font-size: 12px; }
.gq-mode:hover .gq-mode-x, .gq-more:hover { color: var(--ink); }
.btn { display: inline-flex; align-items: center; gap: 6px; height: 30px; padding: 0 12px; border-radius: 8px; border: 1px solid var(--line-2); background: var(--paper); color: var(--ink); cursor: pointer; font: inherit; font-size: 13px; }
.btn.primary { background: var(--btn-primary-bg); color: var(--btn-primary-ink); border-color: var(--btn-primary-line); }
.btn:disabled { opacity: .45; cursor: default; }
</style>
