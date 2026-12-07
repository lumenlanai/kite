<script setup lang="ts">
// 单纯会话的「结束会话」：行内确认一次就结束，不弹框、不问原因与收尾记录（那是行动级的事）。
import { ref } from 'vue'
import InlineConfirm from '../ui/InlineConfirm.vue'
import { endPlainSession } from '../../api/tasks'
import { toast } from '../../composables/useToast'
import { t } from '../../i18n'

const props = defineProps<{ taskId: string }>()
const emit = defineEmits<{ ended: [] }>()
const busy = ref(false)

async function end() {
  if (busy.value) return
  busy.value = true
  try {
    await endPlainSession(props.taskId)
    emit('ended')
  } catch {
    toast(t('actionNav.session.endFailed'), 5000, 'error')
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <InlineConfirm
    :label="t('actionNav.session.end')"
    :confirm-label="t('actionNav.session.endConfirm')"
    :cancel-label="t('actionNav.session.endKeep')"
    :busy="busy"
    :busy-label="t('actionNav.session.ending')"
    testid="plain-session-end"
    @confirm="end"
  />
</template>
