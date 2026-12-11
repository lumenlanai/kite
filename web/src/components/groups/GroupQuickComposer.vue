<script setup lang="ts">
// 两步开群：在「新建」里选「群聊」（或在对话页头点「拉进群聊」）→ 写话题、回车。
// 成员以小标签预填（上次那组；第一次用按派活分档推荐的三位），可以删、可以加；
// 群名取话题、发言规则用默认（每条 200 字 · 最多 5 轮 · 用量上限 $5），进群后都能改。
// 要一次设全（群名、目的、规则）时点「更多设置」打开完整的建群弹框。
// 外形与新建输入框同一套：大输入框 + 下面一条选项条。
import './groupsTone.css'
import { computed, nextTick, onMounted, ref } from 'vue'
import { t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { toast } from '../../composables/useToast'
import GroupAvatar from './GroupAvatar.vue'
import GroupModal from './GroupModal.vue'
import GroupMemberPicker from './GroupMemberPicker.vue'
import { candidateSessions, type GroupMember } from './groupsMock'
import { blankDraft, createGroupOpen, groupList, newMemberLook, quickGroup, uniqueMemberName, type MemberPick, type QuickChip } from './groupsPreview'

const emit = defineEmits<{ created: [groupId: string]; back: [] }>()
const g = (key: string, p?: TParams) => t(key as MessageKey, p)

const chips = ref<QuickChip[]>(quickGroup.seed.map((c) => ({ ...c })))
const topic = ref('')
const input = ref<HTMLTextAreaElement | null>(null)
onMounted(() => void nextTick(() => input.value?.focus()))

const ok = computed(() => !!topic.value.trim() && chips.value.length >= 2)
const hint = computed(() => (chips.value.length < 2 ? g('groups.quick.needTwo') : g('groups.quick.rules')))

function remove(key: string) {
  chips.value = chips.value.filter((c) => c.key !== key)
}

// 「+ 成员」：同一个拉人弹框（新开对话 / 从进行中的对话里选）。
const pickOpen = ref(false)
const pick = ref<MemberPick>({ mode: 'new', drafts: [blankDraft()], picked: [], filter: '' })
const pickCount = computed(() => (pick.value.mode === 'new' ? pick.value.drafts.filter((d) => d.machineId && d.agent).length : pick.value.picked.length))
function openPick() {
  pick.value = { mode: 'new', drafts: [blankDraft()], picked: [], filter: '' }
  pickOpen.value = true
}
function submitPick() {
  const add: QuickChip[] = pick.value.mode === 'new'
    ? pick.value.drafts.filter((d) => d.machineId && d.agent).map((d, i) => {
      const look = newMemberLook(d.machineId, d.agent)
      return { key: `new_${Date.now()}_${i}`, label: `${d.agent} · ${look.machine}`, vendor: look.vendor, agent: d.agent, machine: look.machine, tier: d.tier || undefined }
    })
    : pick.value.picked.map((sid) => {
      const c = candidateSessions.find((x) => x.sessionId === sid)!
      return { key: `s_${sid}`, label: c.title, vendor: c.vendor, agent: c.agent, machine: c.machine, sessionId: sid }
    })
  chips.value = [...chips.value, ...add]
  pickOpen.value = false
}

function start() {
  if (!ok.value) return
  const title = topic.value.trim()
  const id = `grp_${Date.now()}`
  const members = chips.value.reduce<GroupMember[]>((acc, c, i) => {
    acc.push({
      memberId: `gm_${id}_${i}`, sessionId: c.sessionId ?? '', vendor: c.vendor, agent: c.agent, machine: c.machine,
      name: c.sessionId ? c.label : uniqueMemberName(c.label, acc.map((x) => x.name)),
      state: c.sessionId ? 'thinking' : 'joining',
    })
    return acc
  }, [])
  groupList.unshift({
    groupId: id, name: title.length > 18 ? `${title.slice(0, 18)}…` : title, purpose: '', members,
    topic: { topicId: `gt_${id}`, title, state: 'discussing', pauseReason: '', round: 1, maxRounds: 5, usedUsd: 0, budgetUsd: 5, usageComplete: true },
    lastText: title, lastAt: '', latest: new Date().toISOString(), maxChars: 200, files: [], pastTopics: [],
    messages: [{ seq: 1, kind: 'system', from: 'owner', text: 'topicStart', at: '' }],
  })
  const created = groupList[0]!
  for (const m of created.members) {
    if (m.state !== 'joining') continue
    window.setTimeout(() => { const live = created.members.find((x) => x.memberId === m.memberId); if (live?.state === 'joining') live.state = 'thinking' }, 1800)
  }
  quickGroup.open = false
  toast(g('groups.create.done2', { name: created.name, n: members.length }), 3500, 'success')
  emit('created', id)
}

function onKeydown(e: KeyboardEvent) {
  if (e.key !== 'Enter' || e.shiftKey || e.isComposing) return
  e.preventDefault()
  start()
}
function more() {
  createGroupOpen.value = true
}
</script>

<template>
  <section class="gq" data-testid="group-quick">
    <h1 class="gq-title">{{ g('groups.quick.title') }}</h1>
    <div class="gq-box">
      <div class="gq-chips" data-testid="group-quick-chips">
        <span v-for="c in chips" :key="c.key" class="gq-chip" :title="c.sessionId ? g('groups.quick.chipSession') : g('groups.quick.chipNew', { machine: c.machine })">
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
        <span class="gq-hint" :class="{ warn: chips.length < 2 }">{{ hint }}</span>
        <span class="gq-gap"></span>
        <button type="button" class="gq-send" :disabled="!ok" :aria-label="g('groups.quick.start')" :title="g('groups.quick.start')" data-testid="group-quick-start" @click="start">
          <i class="wb-ico" style="--src: url(/icons/wb/arrow-up.svg)" aria-hidden="true"></i>
        </button>
      </div>
    </div>
    <div class="gq-bar">
      <button type="button" class="gq-mode" data-testid="group-quick-mode" :title="g('groups.quick.backTip')" @click="emit('back')">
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
.gq-chip { display: inline-flex; align-items: center; gap: 6px; max-width: 240px; height: 26px; padding: 0 4px 0 4px; border: 1px solid var(--line-2); border-radius: 13px; background: var(--paper-2); font-size: 12.5px; color: var(--ink); }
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
