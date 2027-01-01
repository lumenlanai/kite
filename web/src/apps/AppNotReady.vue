<script setup lang="ts">
// 应用要用到的插件还没准备好：云鸢在内容区画这一页，逐项写原因与下一步。准备好后由应用页自己打开应用。
// 只列必需而没准备好的；缺可选的插件不拦应用打开。
import { computed, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { t } from '../i18n'
import { toastError } from '../composables/useToast'
import { pluginsApi, type PluginView } from '../api/plugins'
import type { PluginDependency } from '../wire/plugins'
import PluginDependencyRows from '../components/plugins/PluginDependencyRows.vue'
import { depQuery, withInstalledState, type CatalogState, type DepAct } from '../components/plugins/dependency'
import { useAppsStore } from '../stores/apps'
import { pluginsLink } from '../components/plugins/pluginsLink'

const props = defineProps<{ app: string; plugin: PluginView; here: () => { path: string; query: Record<string, string> } }>()
const emit = defineEmits<{ look: [] }>()
const router = useRouter()
const apps = useAppsStore()
const items = computed(() => withInstalledState(props.plugin.dependencies ?? [], apps.plugins ?? []).filter((d) => !d.optional && d.state !== 'ready'))
const busy = ref('')
// 目录里没找到的那几项：看一眼目录是没设置、读不到，还是真的没有，三种情况的下一步不同。
const lost = computed(() => items.value.find((d) => d.state === 'not_in_catalog')?.plugin)
const catalog = ref<CatalogState | null>(null)
watch(lost, async (q) => {
  if (!q) return
  catalog.value = await pluginsApi.catalog({ q }).then((page) => (page.unconfigured ? 'none' : 'ok'), () => 'down')
}, { immediate: true })
const next = computed(() => (lost.value && catalog.value ? t(catalog.value === 'none' ? 'apps.blocked.next.none' : catalog.value === 'down' ? 'apps.blocked.next.down' : 'apps.blocked.next.missing') : ''))
const browse = () => void router.push(pluginsLink({ add: 'find' }, props.here()))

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
      <PluginDependencyRows :items="items" :busy="busy" :catalog="catalog ?? 'ok'" @go="go" />
      <div v-if="next" class="anr-next" data-testid="app-not-ready-next">
        <p>{{ next }}</p>
        <button type="button" class="wb-btn" data-testid="app-not-ready-browse" @click="browse">{{ t('apps.blocked.browse') }}</button>
      </div>
    </div>
  </div>
</template>

<style scoped>
/* 从上往下排（不垂直居中）：某一项好了从清单里消失时，标题与上面的行不动。 */
.anr { box-sizing: border-box; height: 100%; overflow-y: auto; scrollbar-width: thin; padding: min(14vh, 120px) 16px 32px; }
.anr-in { width: min(560px, 100%); margin: 0 auto; }
.anr h1 { margin: 0; color: var(--ink); font-size: 18px; font-weight: 600; }
.anr p { margin: 6px 0 16px; color: var(--ink-2); font-size: 13px; line-height: 1.7; text-wrap: pretty; line-break: strict; }
.anr-next { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-top: 14px; }
.anr-next p { min-width: 0; margin: 0; }
.anr-next .wb-btn { flex: none; }
</style>
