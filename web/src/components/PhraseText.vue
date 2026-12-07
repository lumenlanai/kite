<script setup lang="ts">
// 一段文字按词断行：中文词内不换行，词与词之间照常换行；非中文原样输出。
import { computed } from 'vue'
import { splitPhrases } from '../util/phraseSplit'

const props = defineProps<{ text: string }>()
const parts = computed(() => splitPhrases(props.text))
</script>

<template>
  <template v-for="(p, i) in parts" :key="i"><span v-if="p.keep" class="phrase-keep">{{ p.text }}</span><template v-else>{{ p.text }}</template></template>
</template>

<style scoped>
.phrase-keep {
  white-space: nowrap;
}
</style>
