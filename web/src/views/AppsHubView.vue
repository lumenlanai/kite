<script setup lang="ts">
// /apps：应用管理的独立顶层页面。复用设置 · 应用的同一套管理视图（目录、已下载、详情与流程），
// 顶栏与页头都能打开「调整顶栏」，不要求先进设置弹框才能浏览应用。
import SettingsApps from '../components/settings/SettingsApps.vue'
</script>

<template>
  <div class="apps-hub-view" data-testid="apps-hub-page">
    <SettingsApps page />
  </div>
</template>

<style scoped>
.apps-hub-view {
  height: var(--kite-fit-h, calc(100dvh - 52px));
  min-height: 0;
  display: flex;
  flex-direction: column;
  background: var(--paper);
}
.apps-hub-view :deep(.sp) {
  flex: 1 1 auto;
  min-height: 0;
  height: 100%;
}
</style>
