<script setup lang="ts">
// 状态胶囊：正常 / 提醒 / 出错 / 信息 / 中性，四种语气与全站一致。
defineProps<{ tone?: 'ok' | 'warn' | 'bad' | 'info' | 'neutral'; small?: boolean }>()
</script>

<template>
  <span class="k-tag" :class="[tone && tone !== 'neutral' ? `is-${tone}` : '', small ? 'is-sm' : '']" data-testid="k-tag"><slot /></span>
</template>
