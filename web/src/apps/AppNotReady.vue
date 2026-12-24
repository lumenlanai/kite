<script setup lang="ts">
// 应用要用到的插件还没准备好：云鸢在内容区画这一页，逐项写原因与下一步。准备好后由应用页自己打开应用。
// 只列必需而没准备好的；缺可选的插件不拦应用打开。
import { computed, ref } from 'vue'
import { useRouter } from 'vue-router'
import { t } from '../i18n'
import { toastError } from '../composables/useToast'
import { pluginsApi, type PluginView } from '../api/plugins'
import type { PluginDependency } from '../wire/plugins'
import PluginDependencyRows from '../components/plugins/PluginDependencyRows.vue'
import { depQuery, type DepAct } from '../components/plugins/dependency'
import { pluginsLink } from '../components/plugins/pluginsLink'

const props = defineProps<{ app: string; plugin: PluginView; here: () => { path: string; query: Record<string, string> } }>()
const emit = defineEmits<{ look: [] }>()
const router = useRouter()
const items = computed(() => (props.plugin.dependencies ?? []).filter((d) => !d.optional && d.state !== 'ready'))
const busy = ref('')

async function go(d: PluginDependency, act: DepAct) {
  if (act !== 'enable') return void router.push(pluginsLink(depQuery(d, act), props.here()))
  if (busy.value) return
  busy.value = d.plugin
  try {
    await pluginsApi.setState(d.installId!, 'active')
    emit('look')
  } catch {
    toastError(t('plugins.toast.failed'))
  } finally {
    busy.value = ''
  }
}
</script>

<template>
  <div class="anr" data-testid="app-not-ready">
    <div class="anr-in">
      <h1>{{ t('apps.blocked.title') }}</h1>
      <p>{{ t('apps.blocked.lead', { app }) }}</p>
      <PluginDependencyRows :items="items" :busy="busy" @go="go" />
    </div>
  </div>
</template>

<style scoped>
/* 从上往下排（不垂直居中）：某一项好了从清单里消失时，标题与上面的行不动。 */
.anr { box-sizing: border-box; height: 100%; overflow-y: auto; scrollbar-width: thin; padding: min(14vh, 120px) 16px 32px; }
.anr-in { width: min(560px, 100%); margin: 0 auto; }
.anr h1 { margin: 0; color: var(--ink); font-size: 18px; font-weight: 600; }
.anr p { margin: 6px 0 16px; color: var(--ink-2); font-size: 13px; line-height: 1.7; text-wrap: pretty; line-break: strict; }
</style>
