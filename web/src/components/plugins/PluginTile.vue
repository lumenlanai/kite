<script setup lang="ts">
// 插件的图标块：目录与清单里没有图标字段，插件包与目录条目用名字的第一个字作字标，自建服务、自建说明用各自的图形。
// 图形是 public/icons/wb/ 下的独立 SVG，按 mask 着色，深浅两套主题同一份。
import { computed } from 'vue'
import type { PluginKind } from '../../api/plugins'

const props = withDefaults(defineProps<{ name: string; kind?: PluginKind; size?: number }>(), { kind: 'package', size: 36 })
const glyph = computed(() => (props.kind === 'custom_tools' ? '/icons/wb/plug-own.svg' : props.kind === 'custom_guide' ? '/icons/wb/doc.svg' : ''))
const letter = computed(() => Array.from(props.name.trim())[0]?.toUpperCase() ?? '')
</script>

<template>
  <span class="ptl" :style="{ '--s': `${size}px` }" aria-hidden="true">
    <span v-if="glyph" class="wb-ico ptl-g" :style="{ '--src': `url(${glyph})` }"></span>
    <span v-else class="ptl-l">{{ letter }}</span>
  </span>
</template>

<style scoped>
.ptl { flex: none; display: inline-flex; align-items: center; justify-content: center; width: var(--s); height: var(--s); border: 1px solid var(--line); border-radius: calc(var(--s) * .28); background: var(--paper); color: var(--ink-2); box-sizing: border-box; }
.ptl-l { font-size: calc(var(--s) * .44); font-weight: 600; line-height: 1; }
.ptl-g { width: calc(var(--s) * .46); height: calc(var(--s) * .46); }
</style>
