<script setup lang="ts">
// 已装应用「可以看到什么」：点一下就保存，立即生效；结果走浮层。插件详情与权限弹框共用。
import { computed, ref } from 'vue'
import { t } from '../../i18n'
import { pluginsApi, type PluginView } from '../../api/plugins'
import type { PluginPermissionChoices } from '../../wire/plugins'
import AppPermissionChoices from './AppPermissionChoices.vue'
import { permissionChoices } from './appPermissions'
import { pluginSay } from './pluginToast'

const props = defineProps<{ plugin: PluginView }>()
const emit = defineEmits<{ changed: [plugin: PluginView] }>()
const busy = ref(false)
const items = computed(() => props.plugin.permissions.app ?? [])
const choices = computed({ get: () => permissionChoices(items.value), set: (v) => void save(v) })

async function save(next: PluginPermissionChoices['choices']) {
  if (busy.value) return
  const before = choices.value
  const x = items.value.find((i) => next[i.id] !== before[i.id])
  if (!x) return
  busy.value = true
  try {
    emit('changed', await pluginsApi.setPermissions(props.plugin.installId, { [x.id]: next[x.id] }))
    pluginSay(t(next[x.id] === 'allow' ? 'apps.perm.allowed' : 'apps.perm.denied'))
  } catch {
    pluginSay(t('plugins.toast.failed'), 'error')
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <AppPermissionChoices v-model="choices" :items="items" :reach="plugin.permissions.reach" :disabled="busy || plugin.state === 'revoked'" />
</template>
