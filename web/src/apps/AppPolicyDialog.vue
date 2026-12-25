<script setup lang="ts">
// 改一个运维服务允许做什么（kite/host.open 的 ops.policy，以及「已关闭」提示上的「改权限」）。
// 与插件详情里的是同一组选项；保存走云鸢自己的接口，应用只知道有没有改。
import { computed, onMounted, ref } from 'vue'
import { t } from '../i18n'
import { toast, toastError } from '../composables/useToast'
import { opsErrorText } from '../api/ops'
import { pluginsApi } from '../api/plugins'
import { useAppsStore } from '../stores/apps'
import { lt } from '../util/opsFormat'
import type { OpsPolicy } from '../wire/events'
import GuardedDialog from '../components/plugins/GuardedDialog.vue'
import OpsTierPicker from '../components/ops/OpsTierPicker.vue'
import { policyEdit, type PolicyEdit } from '../components/plugins/policyQueue'

const props = defineProps<{ installId: string }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const apps = useAppsStore()
const plugin = computed(() => apps.plugins?.find((p) => p.installId === props.installId))
/** 只记改了的那几项：打开后才读到的最新设置不会被旧的盖掉。 */
const picked = ref<PolicyEdit>({})
const policy = computed<OpsPolicy>({ get: () => ({ ...plugin.value!.policy!, ...picked.value }), set: (v) => { picked.value = policyEdit(plugin.value?.policy, v) } })
const dirty = computed(() => !!plugin.value?.policy && Object.keys(policyEdit(plugin.value.policy, policy.value)).length > 0)
const readonly = computed(() => !plugin.value?.editable || plugin.value.state === 'revoked')
const busy = ref(false)
onMounted(() => { pluginsApi.get(props.installId).then(apps.replacePlugin, () => undefined) })

async function save() {
  if (busy.value || !dirty.value || !plugin.value) return
  busy.value = true
  try {
    apps.replacePlugin(await pluginsApi.setPolicy(plugin.value, policy.value))
    toast(t('plugins.toast.policy', { name: lt(plugin.value.displayName) }))
    emit('changed')
    emit('close')
  } catch (e) {
    toastError(opsErrorText(e))
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <GuardedDialog v-if="plugin?.policy" :title="t('apps.policy.title', { name: lt(plugin.displayName) })" data-testid="app-policy-dialog" @close="!busy && emit('close')">
    <OpsTierPicker v-model="policy" :tools="plugin.permissions.tools" :readonly="readonly || busy" />
    <template #acts>
      <template v-if="readonly">
        <span class="apd-note">{{ t('ops.err.policyForbidden') }}</span>
        <button type="button" class="wb-btn" data-testid="app-policy-close" @click="emit('close')">{{ t('common.close') }}</button>
      </template>
      <template v-else>
        <button type="button" class="wb-btn" :disabled="busy" data-testid="app-policy-close" @click="emit('close')">{{ t('common.cancel') }}</button>
        <button type="button" class="wb-btn primary" :disabled="busy || !dirty" data-testid="app-policy-save" @click="save">{{ t('common.save') }}</button>
      </template>
    </template>
  </GuardedDialog>
</template>
