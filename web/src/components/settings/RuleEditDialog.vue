<script setup lang="ts">
// 新建 / 编辑一条守则：一句话（超 60 字标红）、什么时候带上（场景卡片多选）、补充说明（选填）、出处（至少一处）。
// 撞上相近的守则时，弹框里出一块金色提示，每个候选三个去处：合并进它 / 改写这一条 / 不是一回事（说一句为什么）。
import { computed, nextTick, onMounted, ref } from 'vue'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import SettingsDialogShell from './SettingsDialogShell.vue'
import RuleScenePicker from './RuleScenePicker.vue'
import {
  RULE_DETAIL_MAX, RULE_LINE_MAX, RULE_SCENES_MAX, RulesError, createRule, fetchRuleSources, mergeRules, ruleErrorText, ruleFieldText, updateRule,
  type RuleCandidate, type RuleSource, type RuleSourceChoice, type RuleView,
} from '../../api/rules'
import { t } from '../../i18n'

const props = defineProps<{ rule?: RuleView; rules: RuleView[] }>()
const emit = defineEmits<{ close: []; saved: [] }>()

const line = ref(props.rule?.oneLine ?? '')
const detail = ref(props.rule?.detail ?? '')
const scenes = ref<string[]>([...(props.rule?.scenes ?? [])])
const sources = ref<RuleSource[]>((props.rule?.sources ?? []).map((s) => ({ ...s })))
const busy = ref(false)
const banner = ref('')
const fieldErr = ref<Partial<Record<'oneLine' | 'detail' | 'scenes' | 'sources', string>>>({})
const candidates = ref<RuleCandidate[]>([])
// 每个候选的处置：distinct = 说明了不是一回事（要写理由）。
const distinct = ref<Record<string, string | null>>({})
const lineInput = ref<HTMLInputElement>()

const lineLen = computed(() => [...line.value.trim()].length)
const lineOver = computed(() => lineLen.value > RULE_LINE_MAX)
const conflictOpen = computed(() => candidates.value.length > 0)
const conflictsResolved = computed(() => candidates.value.every((c) => (distinct.value[c.id] ?? '').trim().length >= 4))
const canSave = computed(
  () => !busy.value && lineLen.value > 0 && !lineOver.value && scenes.value.length > 0 && scenes.value.length <= RULE_SCENES_MAX && sources.value.length > 0 && (!conflictOpen.value || conflictsResolved.value),
)

// 「选一个会话」：打开时才读最近的会话；已选过的不再列。
const pickerOpen = ref(false)
const choices = ref<RuleSourceChoice[] | null>(null)
const pickValue = ref('')
onMounted(() => {
  void nextTick(() => lineInput.value?.focus())
})
async function openPicker() {
  pickerOpen.value = true
  if (choices.value) return
  try {
    choices.value = await fetchRuleSources()
  } catch (e) {
    choices.value = []
    banner.value = ruleErrorText(e, 'rules.err.load')
  }
}
const pickOptions = computed<KOption[]>(() =>
  (choices.value ?? []).filter((c) => !sources.value.some((s) => s.id === c.id)).map((c) => ({ value: c.id, label: c.codename || c.id })),
)
function pick(id: string) {
  const c = choices.value?.find((x) => x.id === id)
  if (c) sources.value = [...sources.value, { kind: 'action', id: c.id, label: c.codename }]
  pickValue.value = ''
  pickerOpen.value = false
  fieldErr.value = { ...fieldErr.value, sources: undefined }
}
function removeSource(id: string) {
  sources.value = sources.value.filter((s) => s.id !== id)
}

function fields(distinctFrom: boolean) {
  return {
    oneLine: line.value.trim(),
    detail: detail.value.trim(),
    scenes: scenes.value,
    sources: sources.value.map((s) => ({ kind: s.kind, id: s.id, ...(s.label ? { label: s.label } : {}) })),
    ...(distinctFrom
      ? { distinctFrom: candidates.value.filter((c) => (distinct.value[c.id] ?? '').trim()).map((c) => ({ ruleId: c.id, reason: (distinct.value[c.id] ?? '').trim() })) }
      : {}),
  }
}

async function save() {
  if (!canSave.value) return
  busy.value = true
  banner.value = ''
  fieldErr.value = {}
  try {
    if (props.rule) await updateRule(props.rule.id, props.rule.version, fields(conflictOpen.value))
    else await createRule(fields(conflictOpen.value))
    emit('saved')
  } catch (e) {
    onError(e)
  } finally {
    busy.value = false
  }
}

function onError(e: unknown) {
  if (e instanceof RulesError && e.code === 'rule_conflict') {
    candidates.value = e.candidates
    distinct.value = {}
    return
  }
  if (e instanceof RulesError && e.code === 'rule_version_conflict') {
    banner.value = ruleErrorText(e)
    // 别处刚改过：交给上层重新读，输入留着。
    emit('saved')
    return
  }
  const f = ruleFieldText(e)
  if (f) fieldErr.value = { [f.field]: f.text }
  else banner.value = ruleErrorText(e, 'rules.err.save')
}

function rewrite() {
  candidates.value = []
  distinct.value = {}
  void nextTick(() => lineInput.value?.focus())
}

// 合并进候选：把这一条的时机与出处并进它，句子沿用它的；编辑已有守则时则把两条合成一条。
async function mergeInto(c: RuleCandidate) {
  const target = props.rules.find((r) => r.id === c.id)
  if (!target || busy.value) return
  busy.value = true
  banner.value = ''
  try {
    const union = [...new Set([...target.scenes, ...scenes.value])]
    const srcs = [...new Map([...target.sources, ...sources.value].map((s) => [`${s.kind}:${s.id}`, s])).values()]
    const scenesOut = union.length <= RULE_SCENES_MAX ? union : target.scenes
    if (props.rule) {
      await mergeRules([target.id, props.rule.id], { [target.id]: target.version, [props.rule.id]: props.rule.version }, { oneLine: target.oneLine, scenes: scenesOut })
    } else {
      await updateRule(target.id, target.version, { scenes: scenesOut, sources: srcs.map((s) => ({ kind: s.kind, id: s.id, ...(s.label ? { label: s.label } : {}) })) })
    }
    emit('saved')
  } catch (e) {
    onError(e)
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <SettingsDialogShell :title="rule ? t('rules.edit.titleEdit') : t('rules.edit.title')" :busy="busy" testid="rule-edit-dialog" @close="emit('close')">
    <label class="rds-f">
      <span>
        {{ t('rules.edit.line') }}
        <i class="rds-count" :class="{ bad: lineOver }" data-testid="rule-line-count">{{ t('rules.edit.lineCount', { n: lineLen }) }}</i>
      </span>
      <input ref="lineInput" v-model="line" type="text" class="rds-input" :class="{ bad: lineOver || fieldErr.oneLine }" autocomplete="off" spellcheck="false" data-testid="rule-line" />
      <p v-if="fieldErr.oneLine" class="rds-err" role="alert">{{ fieldErr.oneLine }}</p>
    </label>

    <section v-if="conflictOpen" class="red-conflict" role="alert" data-testid="rule-conflict">
      <b>{{ t('rules.conflict.title') }}</b>
      <ul>
        <li v-for="c in candidates" :key="c.id" :data-testid="`rule-conflict-${c.seq}`">
          <span class="red-cand"><i>#{{ c.seq }}</i> {{ c.oneLine }}</span>
          <span class="red-acts">
            <button type="button" class="rds-btn small" :disabled="busy" data-testid="rule-conflict-merge" @click="mergeInto(c)">{{ t('rules.conflict.merge', { n: c.seq }) }}</button>
            <button type="button" class="rds-btn small" :disabled="busy" data-testid="rule-conflict-rewrite" @click="rewrite">{{ t('rules.conflict.rewrite') }}</button>
            <button type="button" class="rds-btn small" :disabled="busy" :aria-pressed="distinct[c.id] != null" data-testid="rule-conflict-distinct" @click="distinct[c.id] = distinct[c.id] == null ? '' : null">{{ t('rules.conflict.distinct') }}</button>
          </span>
          <input v-if="distinct[c.id] != null" v-model="distinct[c.id]" type="text" class="rds-input" :placeholder="t('rules.conflict.reason')" :aria-label="t('rules.conflict.reason')" data-testid="rule-conflict-reason" />
        </li>
      </ul>
    </section>

    <div class="rds-f">
      <span>{{ t('rules.edit.scenes') }}</span>
      <RuleScenePicker v-model="scenes" :invalid="!!fieldErr.scenes" />
      <p v-if="fieldErr.scenes" class="rds-err" role="alert">{{ fieldErr.scenes }}</p>
    </div>

    <label class="rds-f">
      <span>
        {{ t('rules.edit.detail') }}
      </span>
      <textarea v-model="detail" class="rds-area" :class="{ bad: fieldErr.detail }" :maxlength="RULE_DETAIL_MAX" rows="3" data-testid="rule-detail"></textarea>
      <p v-if="fieldErr.detail" class="rds-err" role="alert">{{ fieldErr.detail }}</p>
    </label>

    <div class="rds-f">
      <span>{{ t('rules.edit.sources') }}</span>
      <ul class="red-src" data-testid="rule-sources">
        <li v-for="s in sources" :key="s.id">
          <span>{{ s.label || s.id }}</span>
          <button type="button" :aria-label="t('rules.edit.removeSource')" :title="t('rules.edit.removeSource')" @click="removeSource(s.id)">×</button>
        </li>
        <li v-if="sources.length === 0" class="empty">{{ t('rules.edit.noSource') }}</li>
      </ul>
      <div v-if="pickerOpen" class="red-pick">
        <KSelect v-model="pickValue" :options="pickOptions" :label="t('rules.edit.pickSource')" :placeholder="t('rules.edit.pickSource')" testid="rule-source-pick" @update:model-value="pick($event as string)" />
      </div>
      <button v-else type="button" class="rds-btn small red-add" data-testid="rule-source-add" @click="openPicker">{{ t('rules.edit.pickSource') }}</button>
      <p v-if="fieldErr.sources" class="rds-err" role="alert">{{ fieldErr.sources }}</p>
    </div>

    <p v-if="banner" class="rds-err" role="alert" data-testid="rule-edit-error">{{ banner }}</p>

    <template #foot>
      <button type="button" class="rds-btn" :disabled="busy" @click="emit('close')">{{ t('common.cancel') }}</button>
      <button type="button" class="rds-btn primary" :disabled="!canSave" data-testid="rule-edit-save" @click="save">{{ t('rules.edit.save') }}</button>
    </template>
  </SettingsDialogShell>
</template>

<style scoped>
.red-conflict { display: grid; gap: 8px; padding: 10px 12px; border: 1px solid var(--gold-line); border-radius: 9px; background: var(--gold-wash); color: var(--gold-ink); font-size: 12.5px; }
.red-conflict ul { display: grid; gap: 10px; margin: 0; padding: 0; list-style: none; }
.red-conflict li { display: grid; gap: 6px; min-width: 0; }
.red-cand { overflow-wrap: anywhere; line-height: 1.5; }
.red-cand i { font-style: normal; font-weight: 600; margin-right: 4px; }
.red-acts { display: flex; flex-wrap: wrap; gap: 6px; }
.red-src { display: flex; flex-wrap: wrap; gap: 6px; margin: 0; padding: 0; list-style: none; }
.red-src li { display: inline-flex; align-items: center; gap: 4px; max-width: 100%; padding: 3px 4px 3px 10px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper-2); color: var(--ink); font-size: 12.5px; }
.red-src li span { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.red-src li button { flex: none; width: 20px; height: 20px; border: 0; border-radius: 50%; background: none; color: var(--ink-faint); font-size: 14px; line-height: 1; cursor: pointer; }
.red-src li button:hover { background: var(--paper-3); color: var(--ink); }
.red-src li.empty { padding: 3px 0; border: 0; background: none; color: var(--ink-faint); }
.red-add { justify-self: start; }
.red-pick { min-width: 0; }
</style>
