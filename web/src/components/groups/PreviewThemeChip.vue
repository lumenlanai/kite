<script setup lang="ts">
// 只在预览里有：左下角一个小开关，直接切产品自己的主题（与「设置 → 外观」是同一个开关），方便同屏对比深浅色。固定定位，不占布局。
import './groupsTone.css'
import { t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { useThemeStore } from '../../stores/theme'

const theme = useThemeStore()
const g = (key: string, p?: TParams) => t(key as MessageKey, p)
</script>

<template>
  <div class="ptc" data-testid="preview-theme">
    <span>{{ g('groups.preview.label') }}</span>
    <button type="button" :class="{ on: theme.resolved === 'light' }" @click="theme.set('light')">{{ g('groups.preview.light') }}</button>
    <button type="button" :class="{ on: theme.resolved === 'dark' }" @click="theme.set('dark')">{{ g('groups.preview.dark') }}</button>
  </div>
</template>

<style scoped>
.ptc { position: fixed; right: 16px; bottom: 10px; z-index: 50; display: flex; gap: 4px; align-items: center; padding: 3px 6px; border-radius: 10px; background: var(--paper); border: 1px dashed var(--gold-line); font-size: 12px; color: var(--ink-2); }
.ptc button { border: 1px solid var(--line); background: none; color: var(--ink-2); border-radius: 6px; padding: 1px 8px; cursor: pointer; font: inherit; }
.ptc button.on { color: var(--ink); border-color: var(--gold-line); background: var(--gold-wash); }
</style>
