<script setup lang="ts">
// 「等你决定」里的权限卡：应用想看哪些内容，由你逐项选「不允许 / 允许」，选完才能保存。
// 不走同意 / 不同意，也没有一次全部允许；先不决定就是撤下这张卡，权限照旧没有允许。
import { computed, onMounted, ref } from 'vue'
import { t } from '../../i18n'
import { toast, toastError } from '../../composables/useToast'
import { pluginsApi, PluginApiError, type PluginView } from '../../api/plugins'
import { useAppsStore } from '../../stores/apps'
import { useDecisionsStore } from '../../stores/decisions'
import type { PluginPermissionChoices } from '../../wire/plugins'
import type { DecisionView } from '../../wire/events'
import AppPermissionChoices from '../plugins/AppPermissionChoices.vue'
import { permissionChoices, undecided } from '../plugins/appPermissions'

const props = defineProps<{ decision: DecisionView; asker: string }>()
const decisions = useDecisionsStore()
const apps = useAppsStore()
const c = computed(() => props.decision.opsCall!)
const plugin = ref<PluginView | null>(null)
const failed = ref(false)
const busy = ref(false)
const choices = ref<PluginPermissionChoices['choices']>({})
const items = computed(() => plugin.value?.permissions.app ?? [])
const left = computed(() => undecided(items.value, choices.value))
const code = (e: unknown) => (e instanceof PluginApiError ? e.code : '')

function gone() {
  toastError(t('apps.perm.gone'))
  decisions.forget(props.decision.id)
}
async function load() {
  failed.value = false
  try {
    plugin.value = await pluginsApi.get(c.value.installId ?? '')
    choices.value = permissionChoices(items.value)
  } catch (e) {
    if (code(e) === 'not_found') gone()
    else failed.value = true
  }
}
onMounted(load)

async function save() {
  if (busy.value || !plugin.value || left.value) return
  busy.value = true
  try {
    apps.replacePlugin(await pluginsApi.setPermissions(plugin.value.installId, choices.value))
    toast(t('plugins.toast.saved'))
    decisions.forget(props.decision.id)
  } catch (e) {
    if (code(e) === 'not_found') gone()
    else if (code(e) === 'mcp_input_invalid') {
      // 应用刚更新过，想看的内容变了：换成现在的，请人再选一次。
      toastError(t('apps.perm.changed'))
      await load()
    } else toastError(t('plugins.toast.failed'))
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <article class="dc" data-testid="decision-card" data-kind="ops_call" data-variant="app_permission">
    <div class="dc-meta"><span class="dc-asker">{{ asker }}</span></div>
    <p class="dc-question">{{ t('apps.perm.ask', { app: c.serviceName }) }}</p>
    <div class="pc-body">
      <AppPermissionChoices v-if="plugin" v-model="choices" :items="items" :reach="plugin.permissions.reach" :disabled="busy" />
      <p v-else-if="!failed" class="pc-wait" role="status">{{ t('plugins.loading') }}</p>
      <div v-else class="pc-wait" role="alert"><span>{{ t('apps.perm.loadFailed') }}</span><button type="button" class="wb-btn" data-testid="app-permission-retry" @click="load">{{ t('plugins.act.retry') }}</button></div>
    </div>
    <div class="pc-foot">
      <span class="pc-faint" data-testid="app-permission-left">{{ plugin && left ? t('apps.perm.left', { n: left }) : '' }}</span>
      <button type="button" class="dc-opt" :disabled="busy" data-testid="app-permission-later" @click="decisions.dismiss(decision.id)">{{ t('decision.ops.notNow') }}</button>
      <button type="button" class="dc-opt dc-yes" :disabled="busy || !plugin || left > 0" data-testid="app-permission-save" @click="save">{{ t('common.save') }}</button>
    </div>
  </article>
</template>

<style scoped>
.dc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; height: 100%; max-height: 100%; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); min-width: 0; }
.dc-meta { display: flex; min-width: 0; font-size: 11px; }
.dc-asker { flex: 1 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; color: var(--ask-accent); font-weight: 600; }
.dc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.dc-question { flex: none; margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); overflow-wrap: anywhere; }
.pc-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; scrollbar-width: thin; }
/* 牌高是定死的，窄屏要滚：去处排在最前，不滚也看得到；没滚到的选项由「还有几项没选」拦着。 */
.pc-body :deep(.apc-reach) { order: -1; }
.pc-wait { display: flex; align-items: center; justify-content: space-between; gap: 10px; margin: 0; color: var(--ink-2); font-size: 13px; line-height: 1.7; }
.pc-foot { flex: none; display: flex; align-items: center; gap: 8px; }
.pc-faint { flex: 1 1 auto; min-width: 0; color: var(--ink-faint); font-size: 12px; }
.dc-opt { font: inherit; font-size: 12.5px; line-height: 1.4; color: var(--azure-strong); background: var(--azure-wash); border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; padding: 7px 14px; cursor: pointer; white-space: nowrap; }
.dc-opt:disabled { opacity: 0.5; cursor: not-allowed; }
.dc-yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
</style>
