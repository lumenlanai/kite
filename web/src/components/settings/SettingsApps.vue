<script setup lang="ts">
// 设置 · 应用：与独立路由 /apps 复用同一套应用管理视图（全部应用目录 + 已下载应用）。
// 版式、滚动、弹框与流程动作栏沿用 SettingsPlugins.vue；这里只固定 mode=app。
import SettingsPlugins from './SettingsPlugins.vue'

defineProps<{ page?: boolean }>()
const emit = defineEmits<{ summary: [v: { total: number; need: number } | 'error']; vaultChanged: [] }>()
</script>

<template>
  <SettingsPlugins mode="app" :page="page" @summary="(v) => emit('summary', v)" @vault-changed="emit('vaultChanged')" />
</template>
