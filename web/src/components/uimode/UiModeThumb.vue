<script setup lang="ts">
// 设置「使用方式」里两种方式的预览图：成品插画（极客 / 对话 × 浅色 / 深色，640 宽，@2x 用 srcset 给 1280 宽）。
// 浅色、深色各一张，按当前主题只显示其中一张；图是独立文件（public/illustrations/uimode），这里只引用。
// 图只是示意，模式名称和选中状态由外面的卡片承载，所以图本身对读屏是装饰（alt 为空）。
defineProps<{ kind: 'geek' | 'easy' }>()
const BASE = '/illustrations/uimode'
const file = (kind: 'geek' | 'easy') => (kind === 'geek' ? 'geek' : 'chat')
</script>

<template>
  <span class="umt" :data-testid="`uim-thumb-${kind}`">
    <img
      v-for="theme in (['light', 'dark'] as const)"
      :key="theme"
      class="umt-img"
      :class="`umt-${theme}`"
      :src="`${BASE}/${file(kind)}-${theme}.png`"
      :srcset="`${BASE}/${file(kind)}-${theme}.png 1x, ${BASE}/${file(kind)}-${theme}-2x.png 2x`"
      width="640"
      height="360"
      alt=""
      loading="lazy"
      decoding="async"
      draggable="false"
    />
  </span>
</template>

<style scoped>
.umt { display: block; width: 100%; aspect-ratio: 16 / 9; border-radius: 10px; overflow: hidden; }
.umt-img { display: block; width: 100%; height: 100%; object-fit: contain; }
.umt-dark { display: none; }
:root[data-theme='dark'] .umt-light { display: none; }
:root[data-theme='dark'] .umt-dark { display: block; }
</style>
