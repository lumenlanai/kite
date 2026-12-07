<script setup lang="ts">
// 行动页「概览」：一间有人在忙的办公室（场景见 scene/ActionScene.vue）。
// 先看有没有人等你，再看目标、谁在干什么、交上来了什么。场景里每样东西读的都是本页已经拿到的数据：档案、机群会话、「等你决定」。
// 要你答复的事只在统一的「等你决定」弹框里（汇流 UX，用户 10-14），这里的「你的工位」、成员浮层里的「去决定」、
// 窄屏的整行按钮三处都打开同一个弹框，且只列本行动的（用户 U6 定：入口不再只在顶栏一处，弹框仍只有一个）。
import ActionScene from './scene/ActionScene.vue'
import type { DossierView } from '../../api/actionDossier'
import type { WorkGroup } from '../../stores/agentWork'

defineProps<{ dossier: DossierView; group?: WorkGroup }>()
const emit = defineEmits<{ openSession: [sessionId: string]; openGoal: []; openDoc: [path: string]; openDecisions: []; changed: [] }>()
</script>

<template>
  <div class="aov" data-testid="action-overview">
    <ActionScene
      :dossier="dossier"
      :group="group"
      @open-session="emit('openSession', $event)"
      @open-goal="emit('openGoal')"
      @open-doc="emit('openDoc', $event)"
      @open-decisions="emit('openDecisions')"
      @changed="emit('changed')"
    />
  </div>
</template>

<style scoped>
/* 占满概览内容区，场景按这块的宽和高缩放。 */
.aov { height: 100%; }
</style>
