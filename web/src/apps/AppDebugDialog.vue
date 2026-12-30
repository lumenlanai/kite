<script setup lang="ts">
// 应用请用户新开一个调试页：应用没说是哪台电脑时先选一台，接着就是设备页那个「打开调试页」弹框。
import { computed, ref } from 'vue'
import DebugTunnelDialog from '../components/DebugTunnelDialog.vue'
import MachineSelect from '../components/MachineSelect.vue'
import GroupModal from '../components/groups/GroupModal.vue'
import { useFleetStore } from '../stores/fleet'
import { t } from '../i18n'

const props = defineProps<{ machineId: string; port?: number }>()
/** opened：到了能开、能关调试页的那一步，应用据此重读。 */
const emit = defineEmits<{ opened: []; close: [] }>()
const fleet = useFleetStore()
const choice = ref('')
const picked = ref(props.machineId)
const machine = computed(() => fleet.machines.find((m) => m.id === picked.value))
if (picked.value) emit('opened')
function next() {
  picked.value = choice.value
  emit('opened')
}
</script>

<template>
  <DebugTunnelDialog
    v-if="machine" open :machine-id="machine.id" :machine-label="machine.displayName || machine.hostname || ''" :online="machine.online"
    :initial-port="port" @close="emit('close')"
  />
  <GroupModal v-else open :title="t('apps.page.pick')" @close="emit('close')">
    <MachineSelect v-model="choice" data-testid="app-debug-machine" />
    <template #actions>
      <button type="button" class="wb-btn" data-testid="app-debug-cancel" @click="emit('close')">{{ t('common.cancel') }}</button>
      <button type="button" class="wb-btn primary" :disabled="!choice" data-testid="app-debug-next" @click="next">{{ t('apps.page.next') }}</button>
    </template>
  </GroupModal>
</template>
