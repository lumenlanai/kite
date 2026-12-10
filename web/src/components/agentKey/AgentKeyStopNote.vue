<script setup lang="ts">
// 点了「停止使用」之后在原位说一句结果。停止立即生效，所以这里没有撤销按钮；
// 要恢复，走「填写密钥」→ 框里默认的「继续使用……」，值还在，不用重新粘贴。
import { useAgentKeyWords } from '../../composables/useAgentKeyWords'

const props = defineProps<{ agent: string; failed?: boolean }>()
const words = useAgentKeyWords(() => props.agent)
</script>

<template>
  <p class="aks" :class="{ failed }" role="status" data-testid="agent-key-stopped">{{ failed ? words.stopFailed : words.stopped }}</p>
</template>

<style scoped>
.aks { margin: 0; font-size: 12.5px; line-height: 1.6; color: var(--teal-ink); text-wrap: pretty; line-break: strict; }
.aks.failed { color: var(--gold-ink); }
</style>
