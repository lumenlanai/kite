<script setup lang="ts">
// 没有任何对话的未结束行动（对话没能启动：电脑离线、额度用完……）：后台仍在进行中，
// 页面如实说明，并给「结束行动」——走结束预览 → 确认，不必先造一个对话。
import { computed, ref } from 'vue'
import EndActionDialog from './EndActionDialog.vue'
import PlainSessionEnd from './PlainSessionEnd.vue'
import { isPlainSession, useAgentWorkStore, type WorkGroup } from '../../stores/agentWork'
import { t } from '../../i18n'

const props = defineProps<{ group: WorkGroup }>()
const emit = defineEmits<{ ended: [] }>()
const store = useAgentWorkStore()
const ending = ref(false)
// 单纯会话只说「会话」、一步结束；带代号或派过成员的行动走结束行动弹框。
const plain = computed(() => isPlainSession(props.group))

function onEnded() {
  ending.value = false
  void store.refreshRecords()
  emit('ended')
}
</script>

<template>
  <section class="zsp" data-testid="zero-session-panel">
    <h3 class="zsp-title">{{ t(plain ? 'actionNav.session.zeroTitle' : 'actionNav.zero.title') }}</h3>
    <p class="zsp-body">{{ t('actionNav.zero.body') }}</p>
    <PlainSessionEnd v-if="plain && props.group.taskId" class="zsp-end" :task-id="props.group.taskId" @ended="onEnded" />
    <button v-else-if="props.group.taskId" type="button" class="wb-btn zsp-end" data-testid="zero-session-end" @click="ending = true">{{ t('actionNav.zero.end') }}</button>
    <EndActionDialog v-if="ending && props.group.taskId" :task-id="props.group.taskId" :dossier-revision="props.group.dossierRev" :light="!props.group.codename" @close="ending = false" @ended="onEnded" />
  </section>
</template>

<style scoped>
.zsp { flex: 1 1 auto; min-height: 0; display: flex; flex-direction: column; align-items: flex-start; justify-content: center; gap: 10px; max-width: 520px; margin: 0 auto; padding: 32px 24px; box-sizing: border-box; }
.zsp-title { margin: 0; font-size: 16px; font-weight: 700; color: var(--ink); }
.zsp-body { margin: 0; font-size: 13.5px; line-height: 1.7; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.zsp-end { margin-top: 6px; }
</style>
