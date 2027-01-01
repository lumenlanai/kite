<script setup lang="ts">
// 应用请用户给一台云电脑开机：直接开得了就不出弹框；要先确认费用，或另一台正开着，才在这里问。
// 开机、报价、关掉另一台都走 useContainerPower 与部署自己的费用卡，这里只接起来。
import { computed, onBeforeUnmount, ref, shallowRef } from 'vue'
import { containerApprovalHook, type ContainerConfirmation } from '@lumenlanai/kite-web/hooks'
import { ContainerError, containerErrorText } from '../api/containers'
import GroupModal from '../components/groups/GroupModal.vue'
import { useContainerPower, type PowerResult } from '../composables/useContainerPower'
import { toastError } from '../composables/useToast'
import { useContainersStore } from '../stores/containers'
import { t } from '../i18n'

const props = defineProps<{ containerId: string; name: string }>()
const emit = defineEmits<{ started: []; close: [] }>()
const power = useContainerPower()
const containers = useContainersStore()
const approval = containerApprovalHook()
const quote = shallowRef<ContainerConfirmation | null>(null)
const otherId = ref('')
const busy = ref(false)
let gone = false
onBeforeUnmount(() => { gone = true })
const title = computed(() => (otherId.value ? t('apps.ctr.busy', { other: containers.get(otherId.value)?.name ?? '' }) : t('apps.ctr.start', { name: props.name })))

async function run(step: () => Promise<PowerResult>) {
  if (busy.value) return
  busy.value = true
  const r = await step()
  busy.value = false
  if (gone) return
  if (r.ok) emit('started')
  else if ('confirmation' in r && approval) { otherId.value = ''; quote.value = r.confirmation; return }
  else if ('busyId' in r && containers.get(r.busyId)) { quote.value = null; otherId.value = r.busyId; return }
  else toastError(containerErrorText(new ContainerError(r.code), { name: ('busyId' in r && containers.get(r.busyId)?.name) || props.name }))
  emit('close')
}
async function confirmQuote() {
  const pending = quote.value
  if (!pending || busy.value) return
  busy.value = true
  try {
    await pending.confirm()
  } catch (e) {
    toastError(containerErrorText(e))
    return
  } finally {
    busy.value = false
  }
  if (!gone) await run(() => power.startOne(props.containerId))
}
const takeOver = () => run(() => power.stopOtherThenStart(otherId.value, props.containerId))
/** 正在关或正在开时不关弹框：关早了就看不到接下来要确认的事。 */
function close() { if (!busy.value) emit('close') }
void run(() => power.startOne(props.containerId))
</script>

<template>
  <GroupModal v-if="quote || otherId" open :title="title" @close="close">
    <component :is="approval?.card" v-if="quote" v-bind="quote.props" :busy="busy" data-testid="app-power-quote" @confirm="confirmQuote" />
    <p v-else class="cs-effect" data-testid="app-power-busy">{{ t('apps.ctr.busyEffect') }}</p>
    <template #actions>
      <button type="button" class="wb-btn" :disabled="busy" data-testid="app-power-cancel" @click="close">{{ t('common.cancel') }}</button>
      <button v-if="otherId" type="button" class="wb-btn primary" :disabled="busy" data-testid="app-power-takeover" @click="takeOver">{{ t('ctr.pw.stopOther') }}</button>
    </template>
  </GroupModal>
</template>

<style scoped>
.cs-effect { margin: 0; color: var(--ink-2); font-size: 13.5px; line-height: 1.6; }
</style>
