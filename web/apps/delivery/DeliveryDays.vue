<script setup lang="ts">
// 最近七天每天达成几条：一排小柱，最后一根是今天。
import { computed } from 'vue'
import { t } from './i18n'
const props = defineProps<{ days: number[] }>()
const top = computed(() => Math.max(1, ...props.days))
</script>
<template>
  <span class="dd" role="img" :aria-label="t('delivery.home.days', { list: days.join(', ') })" data-testid="home-days"><i v-for="(n, i) in days" :key="i" :class="{ 'is-today': i === days.length - 1 }" :style="{ height: `${Math.max(8, (n / top) * 100)}%` }"></i></span>
</template>
<style scoped>
.dd { display: flex; align-items: flex-end; gap: 3px; }
.dd i { flex: 1 1 0; max-width: 18px; border-radius: 2px; background: var(--k-accent-soft); transition: height .7s ease; }
.dd .is-today { background: var(--k-accent-solid); }
</style>
