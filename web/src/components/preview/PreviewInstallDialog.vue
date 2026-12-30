<script setup lang="ts">
// 未装预览应用时在弹框里按需安装：读取用现成的官方插件安装确认流程，装好后原位刷新预览。
import { computed, onBeforeUnmount, onMounted } from 'vue'
import { locale, t } from '../../i18n'
import type { PluginListing } from '../../wire/plugins'
import PluginAddFlow from '../plugins/PluginAddFlow.vue'

const props = defineProps<{ listing: PluginListing }>()
const emit = defineEmits<{ close: []; installed: [installId: string] }>()
const appTitle = computed(() => {
  const name = props.listing.displayName
  return (locale.value === 'en' ? name?.en || name?.zh : name?.zh || name?.en) || props.listing.name
})

function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape') emit('close')
}
onMounted(() => window.addEventListener('keydown', onKey, true))
onBeforeUnmount(() => window.removeEventListener('keydown', onKey, true))
</script>

<template>
  <Teleport to="body">
    <div class="pid-mask" data-testid="preview-install-dialog" @click.self="emit('close')">
      <div class="pid-card" role="dialog" aria-modal="true" :aria-label="t('preview.app.installTitle', { app: appTitle })">
        <header class="pid-head">
          <b>{{ t('preview.app.installTitle', { app: appTitle }) }}</b>
          <button type="button" class="pid-close" :aria-label="t('preview.close')" data-testid="preview-install-close" @click="emit('close')">×</button>
        </header>
        <div class="pid-body">
          <PluginAddFlow :listing="props.listing" confirm="official" @back="emit('close')" @installed="(id) => emit('installed', id)" />
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.pid-mask {
  position: fixed;
  inset: 0;
  z-index: 80;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px;
  background: rgb(15 23 42 / 42%);
}
.pid-card {
  display: flex;
  flex-direction: column;
  width: min(680px, 100%);
  max-height: min(760px, calc(100dvh - 48px));
  overflow: hidden;
  border: 1px solid var(--line);
  border-radius: 12px;
  background: var(--paper);
  box-shadow: 0 18px 48px rgb(15 23 42 / 22%);
}
.pid-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 12px 16px;
  border-bottom: 1px solid var(--line-2);
  font-size: 14px;
}
.pid-close {
  border: 0;
  background: none;
  color: var(--ink-2);
  font-size: 20px;
  line-height: 1;
  cursor: pointer;
}
.pid-body {
  min-height: 0;
  overflow-y: auto;
}
</style>
