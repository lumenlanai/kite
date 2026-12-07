<script setup lang="ts">
// 键位字形（[fix·移动键条 emoji→SVG]）：按 name 渲一个内联 SVG，替换原不稳的 Unicode 符号字形。
// size + currentColor 契约同 FolderIcon/FileIcon（随 :active/.danger 变色）。path 见 icons/keyGlyph.ts。
import { KEY_GLYPH_PATHS, type KeyGlyphName } from './keyGlyph'
withDefaults(defineProps<{ name: KeyGlyphName; size?: number | string }>(), { size: 16 })
</script>

<template>
  <svg
    class="ki"
    :width="size"
    :height="size"
    viewBox="0 0 24 24"
    fill="none"
    stroke="currentColor"
    stroke-width="1.7"
    stroke-linecap="round"
    stroke-linejoin="round"
    aria-hidden="true"
  >
    <path :d="KEY_GLYPH_PATHS[name]" />
  </svg>
</template>

<style scoped>
.ki {
  display: inline-block;
  vertical-align: middle;
  flex: none;
}
</style>
