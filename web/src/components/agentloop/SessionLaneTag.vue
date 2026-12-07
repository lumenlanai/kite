<script setup lang="ts">
import { computed } from 'vue'
import OverflowTags from '../ui/OverflowTags.vue'
import type { Session } from '../../wire/view'

const props = defineProps<{ session?: Pick<Session, 'task'> }>()
const lane = computed(() => props.session?.task?.role === 'member' && props.session.task.codename?.trim() ? props.session.task.lane?.trim() : '')
</script>

<template>
  <OverflowTags v-if="lane" class="session-lane" :items="[{ key: lane, label: `[${lane}]` }]" testid="session-lane" />
</template>

<style scoped>
.session-lane { flex: none; font-weight: 700; }
</style>
