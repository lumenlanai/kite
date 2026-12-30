<script setup lang="ts">
// 改一个运维服务允许做什么（kite/host.open 的 ops.policy，以及「已关闭」提示上的「改权限」）。
// 与插件详情里的是同一组选项；保存走云鸢自己的接口，应用只知道有没有改。
import { computed, onMounted, ref, watch } from 'vue'
import { t } from '../i18n'
import { toast, toastError } from '../composables/useToast'
import { opsErrorText } from '../api/ops'
import { pluginsApi, type PluginView } from '../api/plugins'
import { useAppsStore } from '../stores/apps'
import { lt } from '../util/opsFormat'
import type { OpsPolicy } from '../wire/events'
import GuardedDialog from '../components/plugins/GuardedDialog.vue'
import OpsTierPicker from '../components/ops/OpsTierPicker.vue'
import { policyEdit, type PolicyEdit } from '../components/plugins/policyQueue'
import { cachedOpsPlugin, clearOpsPluginCache, lookupOpsPlugin } from './hostOpen'

const props = defineProps<{ installId: string }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const plugin = ref<PluginView | null>(cachedOpsPlugin(props.installId) ?? null)
/** 只记改了的那几项：打开后才读到的最新设置不会被旧的盖掉。 */
const picked = ref<PolicyEdit>({})
const policy = computed<OpsPolicy>({ get: () => ({ ...(plugin.value?.policy as OpsPolicy), ...picked.value }), set: (v) => { picked.value = policyEdit(plugin.value?.policy, v) } })
const dirty = computed(() => !!plugin.value?.policy && Object.keys(policyEdit(plugin.value.policy, policy.value)).length > 0)
const readonly = computed(() => !plugin.value?.editable || plugin.value.state === 'revoked')
const busy = ref(false)
/** 缓存只垫首帧：每次打开、换目标都重读，别处收紧过的权限不能被旧值写回去。
 *  读到之前不让改；读不到就提示并关掉。 */
const fresh = ref(false)
async function load(id: string) {
  fresh.value = false
  const found = await lookupOpsPlugin(id, true)
  // 换了目标以后，更早发出的查询回来不能盖掉现在这一项。
  if (props.installId !== id) return
  if (!found) { toast(t('apps.open.missing')); emit('close'); return }
  plugin.value = found
  fresh.value = true
}
onMounted(() => void load(props.installId))
watch(() => props.installId, (id) => { picked.value = {}; plugin.value = cachedOpsPlugin(id) ?? null; void load(id) })

async function save() {
  if (busy.value || !fresh.value || !dirty.value || !plugin.value) return
  busy.value = true
  try {
    plugin.value = await pluginsApi.setPolicy(plugin.value, policy.value)
    clearOpsPluginCache()
    // 应用自己带运维权限时，下次首帧从这里取。
    useAppsStore().replacePlugin(plugin.value)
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
    <OpsTierPicker v-model="policy" :tools="plugin.permissions.tools" :readonly="readonly || busy || !fresh" />
    <template #acts>
      <template v-if="readonly">
        <span class="apd-note">{{ t('ops.err.policyForbidden') }}</span>
        <button type="button" class="wb-btn" data-testid="app-policy-close" @click="emit('close')">{{ t('common.close') }}</button>
      </template>
      <template v-else>
        <button type="button" class="wb-btn" :disabled="busy" data-testid="app-policy-close" @click="emit('close')">{{ t('common.cancel') }}</button>
        <button type="button" class="wb-btn primary" :disabled="busy || !fresh || !dirty" data-testid="app-policy-save" @click="save">{{ t('common.save') }}</button>
      </template>
    </template>
  </GuardedDialog>
</template>
