<script setup lang="ts">
// 应用请用户开一个对话：就是平时的新建对话框。应用填了内容的（app、prefill），全部显示出来，用户自己点开始。
import { ref } from 'vue'
import { useRouter } from 'vue-router'
import GroupModal from '../components/groups/GroupModal.vue'
import NewWorkComposer from '../components/NewWorkComposer.vue'
import { updateMachineLocation } from '../composables/useGoUpdateMachine'
import { t } from '../i18n'

defineProps<{ app?: string; prefill?: string; machineId?: string }>()
const emit = defineEmits<{ started: [sessionId: string]; close: [] }>()
const router = useRouter()
const composer = ref<{ holding: boolean } | null>(null)
// 正在开、或上面还开着选目录的窗口时不关：关早了，开好的对话就没法关联了。
function close() { if (!composer.value?.holding) emit('close') }
function onAction(_task: string, sessionId: string) {
  if (sessionId) emit('started', sessionId)
  else emit('close')
}
</script>

<template>
  <GroupModal open wide :title="t('apps.start.title')" @close="close">
    <div class="as-body" data-testid="app-start">
      <p v-if="app" class="as-by" data-testid="app-start-by">{{ t('apps.start.by', { app }) }}</p>
      <NewWorkComposer
        ref="composer" :for-app="!!app" :prefill="prefill" :initial-machine-id="machineId"
        @started="(id: string) => emit('started', id)" @action-started="onAction" @draft-saved="emit('close')"
        @show-list="router.push('/actions')" @update-machine="(id: string) => router.push(updateMachineLocation(id))"
      />
    </div>
    <template #actions><button type="button" class="wb-btn" data-testid="app-start-cancel" @click="close">{{ t('common.cancel') }}</button></template>
  </GroupModal>
</template>

<style scoped>
.as-body { min-height: 0; margin: 0 -20px; padding: 0 20px 4px; overflow-y: auto; scrollbar-width: thin; }
.as-by { margin: 0 0 12px; color: var(--ink-2); font-size: 13px; line-height: 1.6; overflow-wrap: anywhere; }
.as-body :deep(.nwc) { width: 100%; padding: 0; }
.as-body :deep(.nwc-title) { display: none; }
/* 应用填的内容要全部看得到：输入框随内容长高，由弹框统一滚动。 */
.as-body :deep(.nwc-input) { field-sizing: content; }
</style>
