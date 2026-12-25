<script setup lang="ts">
// 一步的状态图标：大小固定，换状态不挪位。
import { iconSrc, STEP, type Look } from './view'
import { t } from './i18n'
defineProps<{ look: Look }>()
</script>
<template>
  <span class="k-ico release-mark" :data-tone="STEP[look].tone" :data-look="look" :style="iconSrc(STEP[look].icon)" role="img" :aria-label="t(`release.step.${look}`)"></span>
</template>
