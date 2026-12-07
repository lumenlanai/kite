<script setup lang="ts">
// 「没生效的设置」几行字：挂在「模型 · 深度」浮卡的末尾。没有未生效项就不画；
// 晚到的项只会追加在后面（按文字作 key，已有的行保持原位），浮卡只向下长。
defineProps<{ lines: readonly string[] }>()
</script>

<template>
  <div v-if="lines.length" class="uar" data-testid="unapplied-rows">
    <p v-for="line in lines" :key="line" class="uar-row" data-testid="unapplied-row">{{ line }}</p>
  </div>
</template>

<style scoped>
.uar { margin-top: 6px; padding: 6px 2px 0; border-top: 1px solid var(--line-2); }
.uar-row { margin: 0; padding: 2px 4px; font-size: 12.5px; line-height: 1.5; color: var(--gold-ink); text-wrap: pretty; overflow-wrap: anywhere; line-break: strict; }
</style>
