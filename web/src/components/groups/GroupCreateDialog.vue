<script setup lang="ts">
// 建群弹框：从「新建」菜单里的「群聊」打开（与「终端」放在一起）。群名、群的目的、第一个话题，
// 成员用拉人那一套（默认新开对话：电脑 → 智能体 → 模型 → 思考深度 + 角色与要求；也可从进行中的对话里选），最后是发言规则。
// 弹框里只有成员那一块会变长，所以只有它自己滚动。
import { computed, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { useGroupsStore } from '../../stores/groups'
import { groupToastOk } from './groupToast'
import { g } from './groupsModel'
import GroupModal from './GroupModal.vue'
import GroupMemberPicker from './GroupMemberPicker.vue'
import { blankPick, memberAdd, memberCount, type MemberPick } from './memberDraft'

const emit = defineEmits<{ created: [groupId: string] }>()
const groups = useGroupsStore()
const { createOpen } = storeToRefs(groups)

const blankForm = () => ({ name: '', purpose: '', topic: '', maxChars: 200, maxRounds: 5, budget: 5 })
const form = ref(blankForm())
const pick = ref<MemberPick>(blankPick(2))
const busy = ref(false)
watch(createOpen, (open) => {
  if (!open) return
  form.value = blankForm()
  pick.value = blankPick(2)
})
const count = computed(() => memberCount(pick.value))
const ok = computed(() => !!form.value.name.trim() && !!form.value.topic.trim() && count.value >= 2 && !busy.value)

async function submit() {
  if (!ok.value) return
  busy.value = true
  const f = form.value
  const id = await groups.create({
    name: f.name.trim(),
    topic: f.topic.trim(),
    purpose: f.purpose.trim(),
    members: memberAdd(pick.value),
    maxChars: f.maxChars,
    maxRounds: f.maxRounds,
    budgetUsd: f.budget,
  })
  busy.value = false
  if (!id) return
  createOpen.value = false
  groupToastOk(g('groups.create.done2', { name: f.name.trim(), n: count.value }))
  emit('created', id)
}
</script>

<template>
  <GroupModal :open="createOpen" :title="g('groups.create.title')" wide tall @close="createOpen = false">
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
      <button type="button" class="btn" @click="createOpen = false">{{ g('groups.create.cancel') }}</button>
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
