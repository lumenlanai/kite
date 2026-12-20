<script setup lang="ts">
// 读取失败：替换内容本身，带一个重试。
import KButton from './KButton.vue'

defineProps<{ message: string; retryLabel?: string }>()
const emit = defineEmits<{ retry: [] }>()
</script>

<template>
  <div class="k-failed" role="status" data-testid="k-failed">
    <span>{{ message }}</span>
    <KButton v-if="retryLabel" size="sm" @click="emit('retry')">{{ retryLabel }}</KButton>
  </div>
</template>
