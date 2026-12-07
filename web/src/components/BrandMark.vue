<script setup lang="ts">
import { t } from '../i18n'
// The relay embeds this same source; both surfaces now share one brand drawing.
import mark from '../../shared/kite-mark.svg'
withDefaults(defineProps<{ size?: number | string; tail?: boolean }>(), {
  size: 22,
  tail: true,
})
</script>

<template>
  <img class="brand-mark" :class="{ 'without-tail': !tail }" :src="mark" :width="size" :height="size" :alt="t('brand.name')" />
</template>

<style scoped>
.brand-mark {
  display: inline-block;
  vertical-align: middle;
  flex: none;
}
/* The kite ends at y=21 in the 28-unit viewBox; retain the existing tailless prop. */
.without-tail { clip-path: inset(0 0 25% 0); }
</style>
