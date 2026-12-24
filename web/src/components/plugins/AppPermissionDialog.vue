<script setup lang="ts">
// 权限弹框：应用里点「去允许」打开，与插件详情里的是同一块内容。标题与说明都由云鸢写，应用带不进来。
// 弹出后 500 毫秒内点选无效：应用不能趁用户正要点那个位置时把它弹出来。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { t } from '../../i18n'
import { pluginsApi } from '../../api/plugins'
import { useAppsStore } from '../../stores/apps'
import AppPermissionsLive from './AppPermissionsLive.vue'

const props = defineProps<{ installId: string }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const apps = useAppsStore()
const app = computed(() => apps.byInstall(props.installId))
// 应用没了（在别处卸载），弹框跟着关。
watch(app, (a) => { if (!a) emit('close') }, { immediate: true })
const armed = ref(false)
let timer: ReturnType<typeof setTimeout> | undefined
function guard(e: Event) {
  if (armed.value) return
  e.stopPropagation()
  e.preventDefault()
}
const onKey = (e: KeyboardEvent) => { if (e.key === 'Escape') emit('close') }
onMounted(() => {
  timer = setTimeout(() => { armed.value = true }, 500)
  window.addEventListener('keydown', onKey)
  // 别处（插件详情、另一台设备）可能刚改过：先用手里的画，读到最新的再换。
  pluginsApi.get(props.installId).then(apps.replacePlugin, () => undefined)
})
onBeforeUnmount(() => { clearTimeout(timer); window.removeEventListener('keydown', onKey) })
</script>

<template>
  <Teleport to="body">
    <div v-if="app" class="apd-mask" data-testid="app-permission-dialog" @click.self="emit('close')">
      <div class="apd-box" role="dialog" aria-modal="true" :aria-label="t('apps.perm.title', { app: app.title })" :data-armed="armed">
        <h2 class="apd-title">{{ t('apps.perm.title', { app: app.title }) }}</h2>
        <p class="apd-lead">{{ t('apps.perm.instant') }}</p>
        <div @click.capture="guard"><AppPermissionsLive :plugin="app.plugin" @changed="(p) => { apps.replacePlugin(p); emit('changed') }" /></div>
        <div class="apd-acts"><button type="button" class="wb-btn" data-testid="app-permission-close" @click="emit('close')">{{ t('common.close') }}</button></div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.apd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.apd-box { box-sizing: border-box; width: min(560px, 94vw); max-height: calc(100dvh - 40px); overflow-y: auto; padding: 22px 24px; border: 1px solid var(--line); border-radius: 14px; background: var(--paper-2); box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.apd-title { margin: 0; color: var(--ink); font-size: 16px; font-weight: 600; overflow-wrap: anywhere; }
.apd-lead { margin: 6px 0 14px; color: var(--ink-2); font-size: 13px; line-height: 1.65; }
.apd-acts { display: flex; justify-content: flex-end; margin-top: 18px; }
</style>
