<script setup lang="ts">
// 应用的权限弹框，与插件详情里的是同一块内容。应用里点「去允许」打开时，点一下就保存；
// first：第一次打开应用时由云鸢来问，每一项都选过才能保存，保存之前应用的内容不加载。
import { computed, onMounted, ref, watch } from 'vue'
import { t } from '../../i18n'
import { toastError } from '../../composables/useToast'
import { PluginApiError, pluginsApi } from '../../api/plugins'
import { useAppsStore } from '../../stores/apps'
import type { PluginPermissionChoices } from '../../wire/plugins'
import AppPermissionChoices from './AppPermissionChoices.vue'
import AppPermissionsLive from './AppPermissionsLive.vue'
import GuardedDialog from './GuardedDialog.vue'
import { undecided } from './appPermissions'

const props = defineProps<{ installId: string; first?: boolean }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const apps = useAppsStore()
const app = computed(() => apps.byInstall(props.installId))
// 应用没了（在别处卸载），弹框跟着关。
watch(app, (a) => { if (!a) emit('close') }, { immediate: true })
const items = computed(() => app.value?.plugin.permissions.app ?? [])
const choices = ref<PluginPermissionChoices['choices']>({})
const left = computed(() => undecided(items.value, choices.value))
const busy = ref(false)
// 别处（插件详情、另一台设备）可能刚改过：先用手里的画，读到最新的再换。
const refresh = () => pluginsApi.get(props.installId).then(apps.replacePlugin, () => undefined)
onMounted(refresh)

async function save() {
  if (busy.value || left.value) return
  busy.value = true
  try {
    apps.replacePlugin(await pluginsApi.setPermissions(props.installId, choices.value))
    emit('changed')
  } catch (e) {
    if (e instanceof PluginApiError && e.code === 'mcp_input_invalid') {
      // 应用刚更新过，要的权限变了：换成现在的，请人再选一次。
      toastError(t('apps.perm.changed'))
      choices.value = {}
      await refresh()
    } else toastError(t('plugins.toast.failed'))
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <GuardedDialog v-if="app" :title="t(first ? 'apps.perm.ask' : 'apps.perm.title', { app: app.title })" data-testid="app-permission-dialog" @close="emit('close')">
    <AppPermissionChoices v-if="first" v-model="choices" :items="items" :reach="app.plugin.permissions.reach" :disabled="busy" />
    <AppPermissionsLive v-else :plugin="app.plugin" @changed="(p) => { apps.replacePlugin(p); emit('changed') }" />
    <template #acts>
      <template v-if="first">
        <span class="apd-note">{{ left ? t('apps.perm.left', { n: left }) : '' }}</span>
        <button type="button" class="wb-btn" data-testid="app-permission-later" @click="emit('close')">{{ t('decision.ops.notNow') }}</button>
        <button type="button" class="wb-btn primary" :disabled="busy || left > 0" data-testid="app-permission-save" @click="save">{{ t('common.save') }}</button>
      </template>
      <button v-else type="button" class="wb-btn" data-testid="app-permission-close" @click="emit('close')">{{ t('common.close') }}</button>
    </template>
  </GuardedDialog>
</template>
