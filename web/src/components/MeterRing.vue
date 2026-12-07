<script setup lang="ts">
// 紧凑指标的小环：上下文用量与智能体额度共用同一种形态与配色——
// 已用的部分按水位上色（充足=长空青 / 不足=牵丝金 / 即将到限=丹砂），没有数字可看时画一圈虚线。
// 各处的阈值各自定（上下文 70%/90%，额度 80%/90%，见 @/util/quotaLevel），颜色语言只有这一套。
import { computed } from 'vue'

const props = withDefaults(
  defineProps<{ used?: number; level?: 'ok' | 'low' | 'critical'; empty?: boolean; dim?: boolean; size?: number }>(),
  { used: 0, level: 'ok', empty: false, dim: false, size: 13 },
)
const style = computed(() => ({
  '--mr-used': `${Math.max(0, Math.min(100, Math.round(props.used)))}%`,
  '--mr-size': `${props.size}px`,
}))
</script>

<template>
  <span class="mr" :class="[`lv-${level}`, { 'mr-empty': empty, 'mr-dim': dim }]" :style="style" aria-hidden="true"></span>
</template>

<style scoped>
.mr {
  --mr-fill: var(--azure);
  flex: none;
  display: inline-block;
  width: var(--mr-size);
  height: var(--mr-size);
  border-radius: 50%;
  background: conic-gradient(var(--mr-fill) var(--mr-used), color-mix(in srgb, var(--ink) 14%, transparent) 0);
  /* 环宽约为直径的 0.23：13px 时约 3px，11px 时约 2.5px。 */
  -webkit-mask: radial-gradient(circle, transparent calc(var(--mr-size) * 0.26), #000 calc(var(--mr-size) * 0.28));
  mask: radial-gradient(circle, transparent calc(var(--mr-size) * 0.26), #000 calc(var(--mr-size) * 0.28));
  transition: opacity 0.2s;
}
.mr.lv-low {
  --mr-fill: var(--gold);
}
.mr.lv-critical {
  --mr-fill: var(--vermilion);
}
.mr.mr-dim {
  opacity: 0.55;
}
.mr.mr-empty {
  background: none;
  -webkit-mask: none;
  mask: none;
  box-sizing: border-box;
  border: 1.5px dashed color-mix(in srgb, var(--ink) 30%, transparent);
}
</style>
