<script setup lang="ts">
// 按钮：普通 / 主 / 危险，常规 / 小。
withDefaults(defineProps<{ variant?: 'default' | 'primary' | 'danger'; size?: 'md' | 'sm'; type?: 'button' | 'submit'; disabled?: boolean }>(), {
  variant: 'default',
  size: 'md',
  type: 'button',
})
</script>

<template>
  <button :type="type" class="k-btn" :class="[variant !== 'default' ? `is-${variant}` : '', size === 'sm' ? 'is-sm' : '']" :disabled="disabled"><slot /></button>
</template>
