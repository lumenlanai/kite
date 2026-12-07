<script setup lang="ts">
// 「已下班」弹框：点门边的挂钩打开。列出已经结束的成员（含交接前的主持），分页加载；能打开的对话直接带过去。
import { computed, ref } from 'vue'
import type { LeftMember } from './sceneModel'
import SceneDialog from './SceneDialog.vue'
import { t } from '../../../i18n'

const props = defineProps<{ members: LeftMember[]; openable: ReadonlySet<string> }>()
const emit = defineEmits<{ close: []; openSession: [sessionId: string] }>()
const PAGE = 20
const shown = ref(PAGE)
const rows = computed(() => props.members.slice(0, shown.value))
const more = computed(() => Math.max(0, props.members.length - shown.value))
</script>

<template>
  <SceneDialog :title="t('actionCodename.scene.left.dialog')" testid="scene-left-dialog" @close="emit('close')">
    <p v-if="!members.length" class="scene-faint">{{ t('actionCodename.scene.left.empty') }}</p>
    <ul v-else class="scene-list">
      <li v-for="m in rows" :key="m.key" data-testid="scene-left-row">
        <span class="scene-name">{{ m.name }}<small v-if="m.hostBefore"> · {{ t('actionCodename.scene.left.hostBefore') }}</small></span>
        <button v-if="m.sessionId && openable.has(m.sessionId)" type="button" class="scene-link" @click="emit('openSession', m.sessionId)">{{ t('actionCodename.overview.openTalk') }}</button>
      </li>
      <li v-if="more"><button type="button" class="scene-link" data-testid="scene-left-more" @click="shown += PAGE">{{ t('actionCodename.scene.left.more', { n: more }) }}</button></li>
    </ul>
  </SceneDialog>
</template>
