<script setup lang="ts">
// 带「{mode}」的一句话：模式名整块不折行（窄屏上不会断成「极客 / 模式」），其余照常折行。
import { computed } from 'vue'
import { interpolate, locale } from '../../i18n'
import { uiModeMessages } from '../../i18n/uiMode'

const props = defineProps<{ tpl: string; vars?: Record<string, string | number> }>()
const parts = computed(() => {
  const name = uiModeMessages[locale.value].geekName
  return props.tpl.split('{mode}').flatMap((seg, i) => [...(i ? [{ t: name, keep: true }] : []), { t: interpolate(seg, props.vars), keep: false }])
})
</script>

<template>
  <template v-for="(p, i) in parts" :key="i"><span v-if="p.keep" class="cmt-keep">{{ p.t }}</span><template v-else>{{ p.t }}</template></template>
</template>

<style scoped>
.cmt-keep { white-space: nowrap; }
</style>
