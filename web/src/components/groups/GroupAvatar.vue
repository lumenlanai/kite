<script setup lang="ts">
// 群成员头像：用这个智能体自己的标识（与会话页行首同一份登记 agentLookOf），不按厂商名分支。
// 单色标识按主题墨色上色，彩色标识原样显示；外面一层圆角底板在深浅色下都与页面底色拉开。
import './statusRing.css'
import { computed } from 'vue'
import { agentLookOf } from '../../util/agentDisplay'

const props = withDefaults(defineProps<{ vendor: string; size?: number; dim?: boolean; label?: string; round?: boolean; ring?: '' | 'run' | 'attn' | 'bad' }>(), { size: 28, dim: false, label: '', round: false, ring: '' })
const look = computed(() => agentLookOf(props.vendor))
</script>

<template>
  <span class="gav" :class="{ dim, round }" :style="{ '--s': `${size}px` }" :title="label || undefined" role="img" :aria-label="label || undefined">
    <i v-if="look.mono" class="lg" :style="{ '--src': `url(${look.src})` }" aria-hidden="true"></i>
    <img v-else class="lg" :src="look.src" alt="" draggable="false" />
    <i v-if="ring" class="kring thin" :data-ring="ring" aria-hidden="true"></i>
  </span>
</template>

<style scoped>
.gav { position: relative; flex: none; display: inline-flex; align-items: center; justify-content: center; box-sizing: border-box; width: var(--s); height: var(--s); border-radius: calc(var(--s) * .3); background: var(--paper-3); border: 1px solid var(--line-2); }
.gav.round { border-radius: 50%; }
.lg { display: block; width: 66%; height: 66%; object-fit: contain; }
i.lg { background: var(--ink); -webkit-mask: var(--src) center / contain no-repeat; mask: var(--src) center / contain no-repeat; }
.gav.dim .lg { opacity: .45; filter: grayscale(1); }
</style>
