<script setup lang="ts">
// 「目标与达成条件」弹框：点目标板打开。简介与目标第一段在上，下面是完整的达成条件（可改、可排序，写法同原来的概览）。
// 完整目标正文在「查看完整目标」里，沿用原来的目标弹框。
import { ref, watch } from 'vue'
import { readDoc, type DossierView } from '../../../api/actionDossier'
import ActionOverviewCriteria from '../ActionOverviewCriteria.vue'
import SceneDialog from './SceneDialog.vue'
import { t } from '../../../i18n'

const props = defineProps<{ dossier: DossierView }>()
const emit = defineEmits<{ close: []; openGoal: []; changed: [] }>()
const DEFAULT_GOAL_PATH = '目标.md' // i18n-allow: 档案里固定的文件名，不是界面文案
const paragraph = ref('')

function firstParagraph(md: string): string {
  for (const block of md.split(/\n\s*\n/)) {
    const b = block.trim()
    if (!b || b.startsWith('#') || b.startsWith('|') || b.startsWith('```')) continue
    return b.replace(/^[-*]\s+/gm, '').replace(/\s*\n\s*/g, ' ')
  }
  return ''
}
watch(
  () => props.dossier.action.id,
  async (id) => {
    const path = props.dossier.action.goalDoc || DEFAULT_GOAL_PATH
    if (!props.dossier.keyDocs.some((d) => d.path === path)) return
    try {
      paragraph.value = firstParagraph((await readDoc(id, path, { limit: 4000 })).text)
    } catch {
      paragraph.value = ''
    }
  },
  { immediate: true },
)
</script>

<template>
  <SceneDialog :title="t('actionCodename.scene.goal.dialog')" testid="scene-goal-dialog" @close="emit('close')">
    <p v-if="dossier.action.brief" class="scene-brief">{{ dossier.action.brief }}</p>
    <p v-if="paragraph" class="scene-text">{{ paragraph }}</p>
    <p v-if="!dossier.action.brief && !paragraph" class="scene-faint">{{ t('actionCodename.scene.goal.none') }}</p>
    <button type="button" class="scene-link" data-testid="scene-goal-full" @click="emit('openGoal')">{{ t('actionCodename.overview.goalFull') }}</button>
    <ActionOverviewCriteria :task-id="dossier.action.id" :criteria="dossier.criteria ?? []" :binding="dossier.bindingView" :writable="dossier.action.state !== 'ended'" @changed="emit('changed')" />
  </SceneDialog>
</template>
