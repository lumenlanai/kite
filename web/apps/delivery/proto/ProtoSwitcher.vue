<script setup lang="ts">
// 只在原型里出现：右下角选状态、换语言与主题。正式版删掉。
import { locale } from '../i18n'
import { GROUPS } from './scenes'
defineProps<{ scene: string; theme: 'light' | 'dark' }>()
const emit = defineEmits<{ scene: [key: string]; theme: []; locale: [] }>()
</script>

<template>
  <div class="ps" data-testid="proto-switcher">
    <select :value="scene" :aria-label="locale === 'en' ? 'State' : '状态'" @change="emit('scene', ($event.target as HTMLSelectElement).value)">
      <optgroup v-for="g in GROUPS" :key="g.zh" :label="g[locale]"><option v-for="s in g.scenes" :key="s.key" :value="s.key">{{ s[locale] }}</option></optgroup>
    </select>
    <button type="button" @click="emit('locale')">{{ locale === 'en' ? '中文' : 'EN' }}</button>
    <button type="button" @click="emit('theme')">{{ theme === 'dark' ? (locale === 'en' ? 'Light' : '浅色') : locale === 'en' ? 'Dark' : '深色' }}</button>
  </div>
</template>

<style scoped>
.ps { position: fixed; right: 10px; bottom: 6px; z-index: 150; display: flex; gap: 2px; padding: 3px; border-radius: 9px; background: #18222e; box-shadow: 0 6px 20px rgba(0, 0, 0, .3); color: #fff; font: 12px/1.4 system-ui, sans-serif; }
.ps select, .ps button { height: 26px; padding: 0 8px; border: 0; border-radius: 6px; background: transparent; color: inherit; font: inherit; cursor: pointer; }
.ps select { width: 156px; }
.ps select:hover, .ps button:hover { background: rgba(255, 255, 255, .14); }
.ps option, .ps optgroup { background: #18222e; color: #fff; }
</style>
