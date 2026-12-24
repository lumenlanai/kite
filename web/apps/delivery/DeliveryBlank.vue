<script setup lang="ts">
// 一页没有内容时：一句话加一个动作。
import { ENTRY } from './home'
import { iconSrc } from './icon'
import type { Place } from './types'
defineProps<{ page: Place; text: string }>()
</script>
<template>
  <section class="db" data-testid="delivery-blank"><i class="k-ico" :style="iconSrc(ENTRY[page])" aria-hidden="true"></i><p>{{ text }}</p><div><slot /></div></section>
</template>
<style scoped>
.db { flex: 1 1 0; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 14px; min-height: 0; padding: 24px 24px 84px; text-align: center; }
.db .k-ico { width: 44px; height: 44px; color: var(--k-accent-soft); }
.db p { max-width: 420px; margin: 0; color: var(--k-text-2); font-size: 15px; line-height: 23px; text-wrap: balance; }
.db div { display: flex; flex-wrap: wrap; justify-content: center; gap: 8px; min-height: 32px; }
@media (max-width: 680px) { .db { min-height: 380px; } }
</style>
