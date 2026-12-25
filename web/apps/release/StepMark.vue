<script setup lang="ts">
// 一步的状态图标：大小固定，换状态不挪位。
import type { FlowStepState } from '../../src/wire/flows'
import { iconSrc, STEP } from './view'
import { t } from './i18n'
defineProps<{ state: FlowStepState }>()
</script>
<template>
  <span class="k-ico release-mark" :data-tone="STEP[state].tone" :data-state="state" :style="iconSrc(STEP[state].icon)" role="img" :aria-label="t(`release.step.${state}`)"></span>
</template>
