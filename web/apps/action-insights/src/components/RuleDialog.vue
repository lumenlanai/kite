<script setup lang="ts">
// 新建 / 编辑一条守则。编辑时先读这一条的最新内容再让改；保存失败弹框不关，已填的都在。
// 撞上相近的守则时，处理办法浮在下半部分字段上面，字段位置不变。
import { computed, nextTick, onMounted, ref } from 'vue'
import { KButton, KDialog, toast, type KiteApp } from '../../../../packages/kite-app-ui/src'
import { errorCode, readTool } from '../api'
import { conflictsOf, DETAIL_MAX, LINE_MAX, lineLength, readRule, ruleError, SCENES_MAX, type Candidate, type Rule, type RuleSource } from '../rules'
import { t } from '../i18n'
import ScenePicker from './ScenePicker.vue'
import SourcePicker from './SourcePicker.vue'

const props = defineProps<{ app: KiteApp; rule?: Rule }>()
const emit = defineEmits<{ close: []; saved: []; stale: [] }>()

const line = ref(props.rule?.oneLine ?? '')
const detail = ref('')
const scenes = ref<string[]>([...(props.rule?.scenes ?? [])])
const sources = ref<RuleSource[]>([...(props.rule?.sources ?? [])])
const version = ref(props.rule?.version ?? 0)
const sourcesTouched = ref(false)
const ready = ref(!props.rule)
const busy = ref(false)
const status = ref('')
const candidates = ref<Candidate[]>([])
/** 说明了不是一回事的：编号 → 理由。 */
const reasons = ref<Record<string, string>>({})
const input = ref<HTMLInputElement>()
const panel = ref<HTMLElement>()

async function open() {
  status.value = ''
  try {
    if (props.rule) {
      const now = await readRule(props.app, props.rule.id)
      if (!now) throw new Error()
      line.value = now.oneLine
      detail.value = now.detail ?? ''
      scenes.value = [...now.scenes]
      sources.value = [...(now.sources ?? [])]
      version.value = now.version
      ready.value = true
    }
    await nextTick()
    input.value?.focus()
  } catch {
    status.value = t('rules.err.load')
  }
}
onMounted(open)

const length = computed(() => lineLength(line.value))
const resolved = computed(() => candidates.value.every((c) => lineLength(reasons.value[c.id] ?? '') >= 4))
const canSave = computed(() => ready.value && !busy.value && length.value > 0 && length.value <= LINE_MAX && scenes.value.length > 0 && scenes.value.length <= SCENES_MAX && sources.value.length > 0 && resolved.value)
const sent = (list: RuleSource[]) => list.map(({ kind, id, label }) => ({ kind, id, ...(label ? { label } : {}) }))

async function run(work: () => Promise<unknown>) {
  if (busy.value) return
  busy.value = true
  status.value = ''
  try {
    await work()
    toast(t('dispatch.saved'))
    emit('saved')
  } catch (error) {
    await explain(error).catch(() => { status.value = t('rules.err.save') })
  } finally {
    busy.value = false
  }
}
async function explain(error: unknown) {
  const code = errorCode(error)
  if (code === 'rule_conflict') {
    const found = await conflictsOf(props.app, error, { oneLine: line.value, scenes: scenes.value }, props.rule ? [props.rule.id] : [])
    candidates.value = found
    if (!found.length) status.value = t('rules.conflict.title')
    await nextTick()
    panel.value?.querySelector('button')?.focus()
  } else if (code === 'rule_version_conflict') {
    // 列表换成最新的；弹框里填的留着，并说清别处改成了什么。
    emit('stale')
    const now = props.rule && await readRule(props.app, props.rule.id)
    if (now) version.value = now.version
    status.value = now ? t('rules.err.stale', { line: now.oneLine }) : t('rules.err.changed')
  } else status.value = ruleError(error, 'rules.err.save')
}

const save = () => {
  if (!canSave.value) return
  void run(() => {
    const distinctFrom = candidates.value.map((c) => ({ ruleId: c.id, reason: reasons.value[c.id].trim() }))
    const fields = { oneLine: line.value.trim(), detail: detail.value.trim(), scenes: scenes.value, ...(distinctFrom.length ? { distinctFrom } : {}) }
    return props.rule
      ? readTool(props.app, 'kite_update_rule', { ruleId: props.rule.id, expectedVersion: version.value, ...fields, ...(sourcesTouched.value ? { sources: sent(sources.value) } : {}) })
      : readTool(props.app, 'kite_write_rule', { ...fields, sources: sent(sources.value) })
  })
}

/** 合并进已有的那条：句子用它的，时机与出处并过去。编辑时两条并成一条。 */
const mergeInto = (c: Candidate) => run(async () => {
  const target = await readRule(props.app, c.id)
  if (!target) throw new Error()
  const union = [...new Set([...target.scenes, ...scenes.value])]
  const merged = union.length <= SCENES_MAX ? union : target.scenes
  if (props.rule) {
    return readTool(props.app, 'kite_merge_rules', { ruleIds: [target.id, props.rule.id], expectedVersions: { [target.id]: target.version, [props.rule.id]: version.value }, oneLine: target.oneLine, scenes: merged })
  }
  const all = [...new Map([...(target.sources ?? []), ...sources.value].map((s) => [`${s.kind}:${s.id}`, s])).values()]
  return readTool(props.app, 'kite_update_rule', { ruleId: target.id, expectedVersion: target.version, scenes: merged, sources: sent(all) })
})
function rewrite() {
  candidates.value = []
  reasons.value = {}
  void nextTick(() => input.value?.focus())
}
function toggleReason(id: string) {
  if (id in reasons.value) delete reasons.value[id]
  else reasons.value[id] = ''
}
function setSources(next: RuleSource[]) {
  sources.value = next
  sourcesTouched.value = true
}
const close = () => { if (!busy.value) emit('close') }
</script>

<template>
  <KDialog :open="true" :title="t(rule ? 'rules.edit.titleEdit' : 'rules.edit.title')" :close-label="t('dispatch.close')" @close="close">
    <div class="rd" data-testid="rule-dialog">
      <label><span>{{ t('rules.edit.line') }}<i :class="{ 'is-bad': length > LINE_MAX }">{{ length }}/{{ LINE_MAX }}</i></span>
        <input ref="input" v-model="line" autocomplete="off" :disabled="!ready" :aria-invalid="length > LINE_MAX" data-testid="rule-line" @keydown.enter.prevent="$event.isComposing || save()" />
      </label>
      <div class="rd-field"><span>{{ t('rules.edit.scenes') }}</span><ScenePicker v-model="scenes" :disabled="!ready" /></div>
      <label><span>{{ t('rules.edit.detail') }}</span>
        <textarea v-model="detail" rows="3" :maxlength="DETAIL_MAX" :disabled="!ready" :placeholder="ready || status ? '' : t('actionInsights.loading')" data-testid="rule-detail" />
      </label>
      <div class="rd-field"><span>{{ t('rules.edit.sources') }}</span>
        <ul class="rd-sources" data-testid="rule-sources">
          <li v-for="s in sources" :key="s.id"><span>{{ s.label || t('rules.source.unnamed') }}</span><button type="button" :disabled="!ready" :aria-label="t('rules.edit.removeSource')" @click="setSources(sources.filter((x) => x.id !== s.id))">×</button></li>
          <li v-if="!sources.length" class="is-none">{{ t('rules.edit.noSource') }}</li>
        </ul>
        <SourcePicker :app="app" :taken="sources.map((s) => s.id)" :disabled="!ready" @pick="setSources([...sources, { kind: 'action', id: $event.id, label: $event.codename }])" />
      </div>
      <p class="rd-status" role="status" :title="status" data-testid="rule-status">{{ status }} <button v-if="status && !ready" type="button" class="k-link" @click="open">{{ t('actionInsights.retry') }}</button></p>
      <section v-if="candidates.length" ref="panel" class="rd-conflict" role="alert" data-testid="rule-conflict">
        <b>{{ t('rules.conflict.title') }}</b>
        <div v-for="c in candidates" :key="c.id" class="rd-cand">
          <p>#{{ c.seq }} {{ c.oneLine }}</p>
          <div>
            <KButton size="sm" :disabled="busy" data-testid="rule-conflict-merge" @click="mergeInto(c)">{{ t('rules.conflict.merge', { n: c.seq }) }}</KButton>
            <KButton size="sm" :disabled="busy" data-testid="rule-conflict-rewrite" @click="rewrite">{{ t('rules.conflict.rewrite') }}</KButton>
            <KButton size="sm" :disabled="busy" :aria-pressed="c.id in reasons" data-testid="rule-conflict-distinct" @click="toggleReason(c.id)">{{ t('rules.conflict.distinct') }}</KButton>
          </div>
          <input v-if="c.id in reasons" v-model="reasons[c.id]" maxlength="160" :placeholder="t('rules.conflict.reason')" :aria-label="t('rules.conflict.reason')" data-testid="rule-conflict-reason" />
        </div>
      </section>
    </div>
    <template #footer>
      <KButton :disabled="busy" @click="close">{{ t('dispatch.cancel') }}</KButton>
      <KButton variant="primary" :disabled="!canSave" data-testid="rule-save" @click="save">{{ busy ? t('dispatch.saving') : t('dispatch.save') }}</KButton>
    </template>
  </KDialog>
</template>

<style scoped>
.rd { position: relative; display: grid; gap: 12px; }
.rd label, .rd-field { display: grid; gap: 5px; min-width: 0; color: var(--k-text-2); font-size: 12.5px; }
.rd label > span { display: flex; justify-content: space-between; }
.rd i { color: var(--k-text-3); font-style: normal; font-variant-numeric: tabular-nums; }
.rd i.is-bad { color: var(--k-bad); }
.rd input, .rd textarea { width: 100%; padding: 7px 10px; border: var(--k-bw) solid var(--k-line); border-radius: 8px; background: var(--k-bg); color: var(--k-text); font: inherit; font-size: 13px; }
.rd textarea { min-height: 72px; resize: vertical; }
.rd textarea:focus-visible { outline: 2px solid var(--k-ring); outline-offset: 2px; }
.rd [aria-invalid='true'] { border-color: var(--k-bad-solid); }
.rd-sources { display: flex; flex-wrap: wrap; gap: 6px; margin: 0; padding: 0; list-style: none; }
.rd-sources li { display: inline-flex; align-items: center; min-height: 26px; max-width: 100%; padding: 0 4px 0 10px; border: var(--k-bw) solid var(--k-line); border-radius: 999px; color: var(--k-text); }
.rd-sources li span { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.rd-sources li button { flex: none; width: 20px; height: 20px; padding: 0; border: 0; background: none; color: var(--k-text-3); font-size: 14px; line-height: 1; cursor: pointer; }
.rd-sources .is-none { padding: 0; border-color: transparent; color: var(--k-text-3); }
/* 位置一直留着：提示出现与消失都不顶开字段。 */
.rd-status { height: 38px; margin: 0; overflow: hidden; color: var(--k-bad); font-size: 12.5px; line-height: 19px; overflow-wrap: anywhere; }
.rd-conflict { position: absolute; right: 0; bottom: 0; left: 0; z-index: 2; display: grid; gap: 10px; max-height: calc(100% - 66px); padding: 12px; overflow-y: auto; border: var(--k-bw) solid var(--k-line); border-radius: 10px; background: var(--k-surface); box-shadow: var(--k-shadow-lg); font-size: 13px; }
.rd-conflict b { color: var(--k-warn); font-weight: 600; }
.rd-cand { display: grid; gap: 7px; }
.rd-cand p { margin: 0; line-height: 1.6; overflow-wrap: anywhere; }
.rd-cand div { display: flex; flex-wrap: wrap; gap: 6px; }
.rd-cand [aria-pressed='true'] { border-color: var(--k-accent-solid); color: var(--k-accent); }
.k-link { padding: 0 4px; border: 0; background: none; color: var(--k-accent); font: inherit; cursor: pointer; }
</style>
