<script setup lang="ts">
// 合并守则：从这一条出发勾上相近的，最多一共 5 条；一句话沿用这一条，可改。
import { computed, ref } from 'vue'
import { KButton, KDialog, toast, type KiteApp } from '../../../../packages/kite-app-ui/src'
import { errorCode, readTool } from '../api'
import { conflictsOf, LINE_MAX, lineLength, MERGE_MAX, ruleError, SCENES_MAX, type Rule } from '../rules'
import { t } from '../i18n'
import ScenePicker from './ScenePicker.vue'

const props = defineProps<{ app: KiteApp; rule: Rule; others: Rule[] }>()
const emit = defineEmits<{ close: []; saved: []; stale: [] }>()

const picked = ref<string[]>([])
const line = ref(props.rule.oneLine)
const scenes = ref(props.rule.scenes.slice(0, SCENES_MAX))
const busy = ref(false)
const status = ref('')
const chosen = computed(() => [props.rule, ...props.others.filter((r) => picked.value.includes(r.id))])
const full = computed(() => chosen.value.length >= MERGE_MAX)
const length = computed(() => lineLength(line.value))
const canSave = computed(() => !busy.value && chosen.value.length > 1 && length.value > 0 && length.value <= LINE_MAX && scenes.value.length > 0)

function toggle(id: string) {
  picked.value = picked.value.includes(id) ? picked.value.filter((x) => x !== id) : [...picked.value, id]
  scenes.value = [...new Set(chosen.value.flatMap((r) => r.scenes))].slice(0, SCENES_MAX)
}
async function save() {
  if (!canSave.value) return
  busy.value = true
  status.value = ''
  const ruleIds = chosen.value.map((r) => r.id)
  try {
    await readTool(props.app, 'kite_merge_rules', { ruleIds, expectedVersions: Object.fromEntries(chosen.value.map((r) => [r.id, r.version])), oneLine: line.value.trim(), scenes: scenes.value })
    toast(t('dispatch.saved'))
    emit('saved')
  } catch (error) {
    status.value = ruleError(error, 'rules.err.save')
    if (errorCode(error) === 'rule_version_conflict') emit('stale')
    if (errorCode(error) === 'rule_conflict') {
      const [first] = await conflictsOf(props.app, error, { oneLine: line.value, scenes: scenes.value }, ruleIds).catch(() => [])
      if (first) status.value = t('rules.merge.conflict', { n: first.seq })
    }
  } finally {
    busy.value = false
  }
}
const close = () => { if (!busy.value) emit('close') }
</script>

<template>
  <KDialog :open="true" :title="t('rules.merge.title')" :close-label="t('dispatch.close')" @close="close">
    <div class="rg" data-testid="rule-merge-dialog">
      <div class="rg-field"><span>{{ t('rules.merge.pick') }}</span>
        <ul>
          <li>#{{ rule.seq }} {{ rule.oneLine }}</li>
          <li v-for="r in others" :key="r.id"><label><input type="checkbox" :checked="picked.includes(r.id)" :disabled="full && !picked.includes(r.id)" :data-testid="`rule-merge-pick-${r.seq}`" @change="toggle(r.id)" /><span>#{{ r.seq }} {{ r.oneLine }}</span></label></li>
        </ul>
      </div>
      <label class="rg-field"><span class="rg-line">{{ t('rules.merge.line') }}<i :class="{ 'is-bad': length > LINE_MAX }">{{ length }}/{{ LINE_MAX }}</i></span>
        <input v-model="line" class="rg-input" autocomplete="off" :aria-invalid="length > LINE_MAX" data-testid="rule-merge-line" @keydown.enter.prevent="$event.isComposing || save()" />
      </label>
      <div class="rg-field"><span>{{ t('rules.edit.scenes') }}</span><ScenePicker v-model="scenes" /></div>
      <p class="rg-status" role="status" data-testid="rule-merge-status">{{ status }}</p>
    </div>
    <template #footer>
      <KButton :disabled="busy" @click="close">{{ t('dispatch.cancel') }}</KButton>
      <KButton variant="primary" :disabled="!canSave" data-testid="rule-merge-save" @click="save">{{ busy ? t('dispatch.saving') : t('rules.menu.merge') }}</KButton>
    </template>
  </KDialog>
</template>

<style scoped>
.rg { display: grid; gap: 12px; }
.rg-field { display: grid; gap: 5px; min-width: 0; color: var(--k-text-2); font-size: 12.5px; }
.rg-line { display: flex; justify-content: space-between; }
.rg i { color: var(--k-text-3); font-style: normal; font-variant-numeric: tabular-nums; }
.rg i.is-bad { color: var(--k-bad); }
.rg ul { max-height: 210px; margin: 0; padding: 0; overflow-y: auto; border: var(--k-bw) solid var(--k-line); border-radius: 8px; list-style: none; }
.rg li { padding: 7px 10px; color: var(--k-text); font-size: 13px; line-height: 1.5; overflow-wrap: anywhere; }
.rg li + li { border-top: var(--k-bw) solid var(--k-line-2); }
.rg li label { display: flex; align-items: flex-start; gap: 8px; cursor: pointer; }
.rg li input { flex: none; margin: 3px 0 0; }
.rg-input { width: 100%; padding: 7px 10px; border: var(--k-bw) solid var(--k-line); border-radius: 8px; background: var(--k-bg); color: var(--k-text); font: inherit; font-size: 13px; }
.rg-input[aria-invalid='true'] { border-color: var(--k-bad-solid); }
.rg-status { height: 38px; margin: 0; overflow: hidden; color: var(--k-bad); font-size: 12.5px; line-height: 19px; }
</style>
