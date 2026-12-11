<script setup lang="ts">
// 建群弹框：从「新建」菜单里的「群聊」打开（与「终端」放在一起）。群名、群的目的、第一个话题，
// 成员用拉人那一套（默认新开对话：电脑 → 智能体 → 模型 → 思考深度 + 角色与要求；也可从进行中的对话里选），最后是发言规则。
// 弹框里只有成员那一块会变长，所以只有它自己滚动。
import { computed, ref, watch } from 'vue'
import { t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { toast } from '../../composables/useToast'
import GroupModal from './GroupModal.vue'
import GroupMemberPicker from './GroupMemberPicker.vue'
import { candidateSessions, type GroupMember } from './groupsMock'
import { blankDraft, createGroupOpen, groupList, newMemberLook, uniqueMemberName, type MemberPick } from './groupsPreview'

const emit = defineEmits<{ created: [groupId: string] }>()
const g = (key: string, p?: TParams) => t(key as MessageKey, p)

const form = ref({ name: '', purpose: '', topic: '', maxChars: 200, maxRounds: 5, budget: 5 })
const pick = ref<MemberPick>({ mode: 'new', drafts: [blankDraft(), blankDraft()], picked: [], filter: '' })
watch(createGroupOpen, (open) => {
  if (!open) return
  form.value = { name: '', purpose: '', topic: '', maxChars: 200, maxRounds: 5, budget: 5 }
  pick.value = { mode: 'new', drafts: [blankDraft(), blankDraft()], picked: [], filter: '' }
})
const count = computed(() => (pick.value.mode === 'new' ? pick.value.drafts.filter((d) => d.machineId && d.agent).length : pick.value.picked.length))
const ok = computed(() => !!form.value.name.trim() && !!form.value.topic.trim() && count.value >= 2)

function submit() {
  const id = `grp_${Date.now()}`
  const members: GroupMember[] = pick.value.mode === 'new'
    ? pick.value.drafts.filter((d) => d.machineId && d.agent).reduce<GroupMember[]>((acc, d, i) => { const look = newMemberLook(d.machineId, d.agent); acc.push({ memberId: `gm_${id}_${i}`, sessionId: '', name: uniqueMemberName(`${d.agent} · ${look.machine}`, acc.map((x) => x.name)), machine: look.machine, agent: d.agent, vendor: look.vendor, state: 'joining' as const, role: d.role.trim() || undefined }); return acc }, [])
    : pick.value.picked.map((sid) => {
      const c = candidateSessions.find((x) => x.sessionId === sid)!
      return { memberId: `gm_${sid}`, sessionId: sid, name: c.title, machine: c.machine, agent: c.agent, vendor: c.vendor, state: 'thinking' as const }
    })
  groupList.unshift({
    groupId: id, name: form.value.name.trim(), purpose: form.value.purpose.trim(), members,
    topic: { topicId: `gt_${id}`, title: form.value.topic.trim(), state: 'discussing', pauseReason: '', round: 1, maxRounds: form.value.maxRounds, usedUsd: 0, budgetUsd: form.value.budget, usageComplete: true },
    lastText: form.value.topic.trim(), lastAt: '', latest: new Date().toISOString(), maxChars: form.value.maxChars, files: [], pastTopics: [],
    messages: [{ seq: 1, kind: 'system', from: 'owner', text: 'topicStart', at: '' }],
  })
  const created = groupList[0]!
  for (const m of created.members) {
    if (m.state !== 'joining') continue
    window.setTimeout(() => { const live = created.members.find((x) => x.memberId === m.memberId); if (live?.state === 'joining') live.state = 'thinking' }, 1800)
  }
  createGroupOpen.value = false
  toast(g('groups.create.done2', { name: created.name, n: members.length }), 3500, 'success')
  emit('created', id)
}
</script>

<template>
  <GroupModal :open="createGroupOpen" :title="g('groups.create.title')" wide tall @close="createGroupOpen = false">
    <div class="gcd-row">
      <label class="f"><span>{{ g('groups.create.name') }}</span><input v-model="form.name" :placeholder="g('groups.create.namePh')" data-testid="gcd-name" /></label>
      <label class="f"><span>{{ g('groups.create.topic') }}</span><input v-model="form.topic" :placeholder="g('groups.create.topicPh')" data-testid="gcd-topic" /></label>
    </div>
    <label class="f"><span>{{ g('groups.create.purpose') }}</span><input v-model="form.purpose" :placeholder="g('groups.create.purposePh')" /></label>
    <div class="f grow">
      <span>{{ g('groups.create.members') }}</span>
      <GroupMemberPicker v-model="pick" />
    </div>
    <div class="f">
      <span>{{ g('groups.create.rules') }}</span>
      <div class="rules">
        <label>{{ g('groups.create.maxChars') }} <input v-model.number="form.maxChars" type="number" min="50" max="1000" /> {{ g('groups.create.maxCharsUnit') }}</label>
        <label>{{ g('groups.create.maxRounds') }} <input v-model.number="form.maxRounds" type="number" min="1" max="50" /> {{ g('groups.create.maxRoundsUnit') }}</label>
        <label>{{ g('groups.create.budget') }} $ <input v-model.number="form.budget" type="number" min="0" step="0.5" /></label>
      </div>
    </div>
    <template #actions>
      <button type="button" class="btn" @click="createGroupOpen = false">{{ g('groups.create.cancel') }}</button>
      <button type="button" class="btn primary" :disabled="!ok" data-testid="gcd-submit" @click="submit">{{ g('groups.create.submit') }}</button>
    </template>
  </GroupModal>
</template>

<style scoped>
.gcd-row { display: grid; grid-template-columns: 1fr 1fr; gap: 12px; flex: none; }
.f { display: flex; flex-direction: column; gap: 6px; margin-bottom: 12px; font-size: 13px; flex: none; }
.f > span { font-weight: 600; }
.f.grow { flex: 1 1 auto; min-height: 0; }
.f input { height: 32px; border-radius: 8px; border: 1px solid var(--line-2); background: var(--paper); color: var(--ink); padding: 0 10px; box-sizing: border-box; font: inherit; }
.rules { display: flex; flex-wrap: wrap; gap: 10px 16px; font-size: 13px; color: var(--ink-2); }
.rules input { width: 64px; height: 28px; margin: 0 4px; }
.btn { display: inline-flex; align-items: center; gap: 6px; height: 30px; padding: 0 12px; border-radius: 8px; border: 1px solid var(--line-2); background: var(--paper); color: var(--ink); cursor: pointer; font: inherit; font-size: 13px; }
.btn.primary { background: var(--btn-primary-bg); color: var(--btn-primary-ink); border-color: var(--btn-primary-line); }
.btn:disabled { opacity: .45; cursor: default; }
</style>
