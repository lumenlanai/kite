<script setup lang="ts">
// 首页占位：机器列表（或账号的默认模式）还没到时先停在这里，到了就 replace 到会话页 / 设备页（见 router/home.ts）。
import { watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { t } from '../i18n'
import { useAppsStore } from '../stores/apps'
import { useFleetStore } from '../stores/fleet'
import { useUiModeStore } from '../stores/uiMode'
import { homeLocation } from '../router/home'

const route = useRoute()
const router = useRouter()
const fleet = useFleetStore()
const prefs = useUiModeStore()
const apps = useAppsStore()

watch(
  () => [fleet.synced, prefs.settled, apps.loaded] as const,
  () => {
    if (route.name !== 'home') return
    const to = homeLocation(route.query)
    if (to) void router.replace(to)
  },
  { immediate: true },
)
</script>

<template>
  <div class="home-gate" data-testid="home-gate" role="status" aria-live="polite">
    <span class="home-gate-dot" aria-hidden="true" />
    <span>{{ t('home.loading') }}</span>
  </div>
</template>

<style scoped>
.home-gate {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 10px;
  min-height: 60vh;
  font-size: 13px;
  color: var(--ink-faint);
}
.home-gate-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: var(--azure);
  animation: home-gate-pulse 1.2s ease-in-out infinite;
}
@keyframes home-gate-pulse {
  0%, 100% { opacity: 0.35; }
  50% { opacity: 1; }
}
@media (prefers-reduced-motion: reduce) {
  .home-gate-dot { animation: none; }
}
</style>
