<script setup lang="ts">
// 合并守则：从这条出发，勾上几条相近的（最多共 5 条）并成一条。合并后的一句话沿用这一条、可改；
// 时机已取并集（最多 3 个）、可改；被并入的那几条自动退役，出处合计。
import { computed, ref } from 'vue'
import SettingsDialogShell from './SettingsDialogShell.vue'
import RuleScenePicker from './RuleScenePicker.vue'
import { RULE_LINE_MAX, RULE_MERGE_MAX, RULE_SCENES_MAX, mergeRules, ruleErrorText, type RuleView } from '../../api/rules'
import { t } from '../../i18n'

const props = defineProps<{ rule: RuleView; others: RuleView[] }>()
const emit = defineEmits<{ close: []; saved: [] }>()

const picked = ref<string[]>([])
const line = ref(props.rule.oneLine)
const scenes = ref<string[]>([...props.rule.scenes].slice(0, RULE_SCENES_MAX))
const busy = ref(false)
const error = ref('')

const chosen = computed(() => [props.rule, ...props.others.filter((r) => picked.value.includes(r.id))])
const sourceCount = computed(() => new Set(chosen.value.flatMap((r) => r.sources.map((s) => `${s.kind}:${s.id}`))).size)
const lineLen = computed(() => [...line.value.trim()].length)
const canSave = computed(() => !busy.value && picked.value.length > 0 && lineLen.value > 0 && lineLen.value <= RULE_LINE_MAX && scenes.value.length > 0)

function toggle(id: string) {
  const has = picked.value.includes(id)
  if (!has && picked.value.length + 1 >= RULE_MERGE_MAX) return
  picked.value = has ? picked.value.filter((x) => x !== id) : [...picked.value, id]
  // 时机跟着勾选取并集（用户改过之前）；超过 3 个时保留前 3 个，让用户自己再调。
  scenes.value = [...new Set(chosen.value.flatMap((r) => r.scenes))].slice(0, RULE_SCENES_MAX)
}

async function save() {
  if (!canSave.value) return
  busy.value = true
  error.value = ''
  try {
    const rs = chosen.value
    await mergeRules(rs.map((r) => r.id), Object.fromEntries(rs.map((r) => [r.id, r.version])), { oneLine: line.value.trim(), scenes: scenes.value })
    emit('saved')
  } catch (e) {
    error.value = ruleErrorText(e, 'rules.err.save')
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <SettingsDialogShell :title="t('rules.merge.title')" :busy="busy" testid="rule-merge-dialog" @close="emit('close')">
    <div class="rds-f">
      <span>{{ t('rules.merge.pick') }}</span>
      <ul class="rmd-list">
        <li class="rmd-self"><i>#{{ rule.seq }}</i> {{ rule.oneLine }}</li>
        <li v-for="r in others" :key="r.id">
          <label>
            <input type="checkbox" :checked="picked.includes(r.id)" :disabled="!picked.includes(r.id) && picked.length + 1 >= RULE_MERGE_MAX" :data-testid="`rule-merge-pick-${r.seq}`" @change="toggle(r.id)" />
            <span><i>#{{ r.seq }}</i> {{ r.oneLine }}</span>
          </label>
        </li>
      </ul>
    </div>
    <label class="rds-f">
      <span>
        {{ t('rules.merge.line') }}
        <i class="rds-count" :class="{ bad: lineLen > RULE_LINE_MAX }">{{ t('rules.edit.lineCount', { n: lineLen }) }}</i>
      </span>
      <input v-model="line" type="text" class="rds-input" :class="{ bad: lineLen > RULE_LINE_MAX }" autocomplete="off" spellcheck="false" data-testid="rule-merge-line" />
    </label>
    <div class="rds-f">
      <span>{{ t('rules.edit.scenes') }}</span>
      <RuleScenePicker v-model="scenes" />
    </div>
    <p class="rds-note" data-testid="rule-merge-sources">{{ t('rules.merge.sources', { n: sourceCount }) }}</p>
    <p v-if="error" class="rds-err" role="alert">{{ error }}</p>
    <template #foot>
      <button type="button" class="rds-btn" :disabled="busy" @click="emit('close')">{{ t('common.cancel') }}</button>
      <button type="button" class="rds-btn primary" :disabled="!canSave" data-testid="rule-merge-save" @click="save">{{ t('rules.merge.save') }}</button>
    </template>
  </SettingsDialogShell>
</template>

<style scoped>
.rmd-list { display: grid; gap: 4px; margin: 0; padding: 0; list-style: none; max-height: 220px; overflow-y: auto; }
.rmd-list li { min-width: 0; padding: 6px 8px; border-radius: 8px; background: var(--paper-2); color: var(--ink); font-size: 13px; line-height: 1.5; overflow-wrap: anywhere; }
.rmd-list label { display: flex; align-items: flex-start; gap: 8px; cursor: pointer; }
.rmd-list input { flex: none; margin: 3px 0 0; accent-color: var(--azure); }
.rmd-list i { font-style: normal; font-weight: 600; color: var(--ink-2); margin-right: 3px; }
.rmd-self { border: 1px solid var(--azure-soft); }
</style>
