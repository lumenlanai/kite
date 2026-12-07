<script setup lang="ts">
// 对话里的文件小卡：图标 + 文件名 + 所在目录缩写。正文里的路径（chatPaths 的 upgrade 直接改 DOM）与动作行里读过的文件
// 是同一种小卡——样式只有 workbench.css 里 `.md-path.ok` 这一份，这里的结构要与 upgrade 里造的那个逐项一致。
import { iconFor } from '../../util/attachmentKind'

defineProps<{ name: string; dirLabel: string; title?: string }>()
</script>

<template>
  <button type="button" class="md-path ok" :title="title">
    <i class="md-path-ic" aria-hidden="true" :style="{ '--src': `url(${iconFor(name)})` }"></i>
    <span class="md-path-name">{{ name }}</span>
    <span v-if="dirLabel" class="md-path-dir">{{ dirLabel }}</span>
  </button>
</template>
