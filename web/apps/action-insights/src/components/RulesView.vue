<script setup lang="ts">
// 守则：首屏只读在用的，不带补充说明；点编辑才读那一条，展开「已退役」才读已退役的。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { KButton, KDialog, KEmpty, KFailed, KSelect, KTag, toast, type KiteApp } from '../../../../packages/kite-app-ui/src'
import { errorCode, readTool } from '../api'
import { lastUsed, listRules, ruleError, SCENES, sceneName, sourceText, type Rule, type RuleList } from '../rules'
import { t } from '../i18n'
import RowMenu from './RowMenu.vue'
import RuleDialog from './RuleDialog.vue'
import RuleMergeDialog from './RuleMergeDialog.vue'

const props = defineProps<{ app: KiteApp }>()
const emit = defineEmits<{ openSettings: [] }>()

const PAGE = 20
const list = ref<RuleList | null>(null)
const failed = ref(false)
const denied = ref(false)
const filter = ref('')
const editing = ref<{ rule?: Rule } | null>(null)
const merging = ref<Rule | null>(null)
const retiring = ref<Rule | null>(null)
const busy = ref(false)
const retiredOpen = ref(false)
const retired = ref<Rule[] | null>(null)
const retiredFailed = ref(false)
const retiredShown = ref(PAGE)
let seq = 0

const rules = computed(() => list.value?.rules ?? [])
const inUse = computed(() => list.value?.inUse ?? rules.value.length)
const limit = computed(() => list.value?.limit || 20)
const usage = computed(() => t(inUse.value > limit.value ? 'rules.over' : inUse.value === limit.value ? 'rules.full' : 'rules.usage', { n: inUse.value, limit: limit.value }))
const shown = computed(() => (filter.value ? rules.value.filter((r) => r.scenes.includes(filter.value)) : rules.value))
const filters = computed(() => [{ value: '', label: t('rules.filter.all') }, ...SCENES.map((value) => ({ value, label: `${sceneName(value)} ${rules.value.filter((r) => r.scenes.includes(value)).length}` }))])
const idle = (rule: Rule) => rule.flags?.find((f) => f.flag === 'retire_candidate')?.idleStreak
const mergedInto = (rule: Rule) => [...rules.value, ...(retired.value ?? [])].find((r) => r.id === rule.mergedInto)?.seq

async function load() {
  const mine = ++seq
  failed.value = false
  if (retiredOpen.value) void loadRetired()
  else retired.value = null
  try {
    const next = await listRules(props.app, { state: 'in_use' })
    if (mine !== seq) return
    list.value = next
    denied.value = false
  } catch (error) {
    if (mine !== seq) return
    if (errorCode(error) === 'app_permission_required') denied.value = true
    else if (list.value) toast(t('rules.err.load'), { tone: 'warn' })
    else failed.value = true
  }
}
onMounted(load)
onBeforeUnmount(() => { seq++; retiredSeq++ })

let retiredSeq = 0
async function loadRetired() {
  const mine = ++retiredSeq
  retiredFailed.value = false
  try {
    const next = (await listRules(props.app, { state: 'retired' })).rules ?? []
    if (mine === retiredSeq) retired.value = next
  } catch {
    if (mine === retiredSeq) retiredFailed.value = true
  }
}
function toggleRetired() {
  retiredOpen.value = !retiredOpen.value
  retiredShown.value = PAGE
  if (retiredOpen.value && !retired.value) void loadRetired()
}

async function change(tool: string, rule: Rule, done: string) {
  if (busy.value) return
  busy.value = true
  try {
    await readTool(props.app, tool, { ruleId: rule.id, expectedVersion: rule.version })
    toast(done)
  } catch (error) {
    toast(ruleError(error, 'rules.err.fallback'), { tone: 'bad' })
  } finally {
    busy.value = false
    retiring.value = null
    await load()
  }
}
function saved() {
  editing.value = null
  merging.value = null
  void load()
}
const menuOf = (rule: Rule) => [
  { id: 'edit', label: t('dispatch.edit'), run: () => { editing.value = { rule } } },
  { id: 'merge', label: t('rules.menu.merge'), disabled: rules.value.length < 2, run: () => { merging.value = rule } },
  { id: 'retire', label: t('rules.menu.retire'), run: () => { retiring.value = rule } },
]

defineExpose({ load })
</script>

<template>
  <div class="rv" data-testid="rules-view">
    <KEmpty v-if="denied" :title="t('rules.permission')" data-testid="rules-permission">
      <template #actions><KButton data-testid="rules-allow" @click="emit('openSettings')">{{ t('dispatch.allow') }}</KButton></template>
    </KEmpty>
    <KFailed v-else-if="failed" :message="t('rules.err.load')" :retry-label="t('actionInsights.retry')" data-testid="rules-failed" @retry="load" />
    <div v-else-if="!list" class="rv-note">{{ t('actionInsights.loading') }}</div>
    <template v-else>
      <header class="rv-bar">
        <h3>{{ t('actionInsights.tab.rules') }}</h3>
        <span class="rv-usage" :class="{ 'is-warn': inUse >= limit }" data-testid="rules-usage">{{ usage }}</span>
        <KSelect v-if="rules.length" v-model="filter" :options="filters" :label="t('actionInsights.tab.rules')" data-testid="rules-filter" />
        <KButton size="sm" variant="primary" :disabled="inUse >= limit" data-testid="rules-new" @click="editing = {}">{{ t('rules.new') }}</KButton>
      </header>
      <div class="rv-scroll">
        <ul v-if="shown.length" data-testid="rules-list">
          <li v-for="r in shown" :key="r.id" class="rv-row" :data-testid="`rule-row-${r.seq}`">
            <span class="rv-seq">#{{ r.seq }}</span>
            <div class="rv-main">
              <p>{{ r.oneLine }}</p>
              <div class="rv-meta">
                <KTag v-for="s in r.scenes" :key="s" small>{{ sceneName(s) }}</KTag>
                <span v-if="sourceText(r)">{{ sourceText(r) }}</span>
                <button v-if="idle(r)" type="button" class="k-link" :data-testid="`rule-idle-${r.seq}`" @click="retiring = r">{{ t('rules.idle', { n: idle(r)! }) }}</button>
                <span v-else>{{ lastUsed(r) }}</span>
              </div>
            </div>
            <RowMenu name="rule" :label="t('rules.more', { n: r.seq })" :items="menuOf(r)" />
          </li>
        </ul>
        <KEmpty v-else :title="t(rules.length ? 'rules.noneInScene' : 'rules.empty')" data-testid="rules-empty" />
        <section v-if="list.retired" data-testid="rules-retired">
          <button type="button" class="rv-fold" :aria-expanded="retiredOpen" data-testid="rules-retired-toggle" @click="toggleRetired">{{ t('rules.retired', { n: list.retired }) }}<i aria-hidden="true">▸</i></button>
          <template v-if="retiredOpen">
            <div v-if="!retired" class="rv-note">
              <template v-if="retiredFailed">{{ t('rules.err.load') }} <button type="button" class="k-link" @click="loadRetired">{{ t('actionInsights.retry') }}</button></template>
              <template v-else>{{ t('actionInsights.loading') }}</template>
            </div>
            <ul v-else>
              <li v-for="r in retired.slice(0, retiredShown)" :key="r.id" class="rv-row is-retired" :data-testid="`rule-retired-${r.seq}`">
                <span class="rv-seq">#{{ r.seq }}</span>
                <div class="rv-main"><p>{{ r.oneLine }}</p><div v-if="mergedInto(r)" class="rv-meta">{{ t('rules.mergedInto', { n: mergedInto(r)! }) }}</div></div>
                <KButton size="sm" :disabled="busy" data-testid="rule-restore" @click="change('kite_restore_rule', r, t('rules.restored', { n: r.seq }))">{{ t('rules.restore') }}</KButton>
              </li>
            </ul>
            <button v-if="retired && retired.length > retiredShown" type="button" class="k-link rv-more" @click="retiredShown += PAGE">{{ t('actionInsights.list.more') }}</button>
          </template>
        </section>
      </div>
    </template>

    <RuleDialog v-if="editing" :app="app" :rule="editing.rule" @close="editing = null" @saved="saved" @stale="load" />
    <RuleMergeDialog v-if="merging" :app="app" :rule="merging" :others="rules.filter((r) => r.id !== merging!.id)" @close="merging = null" @saved="saved" @stale="load" />
    <KDialog :open="!!retiring" :title="retiring ? t('rules.retireTitle', { n: retiring.seq }) : ''" :close-label="t('dispatch.close')" @close="busy || (retiring = null)">
      <p class="rv-line">{{ retiring?.oneLine }}</p>
      <template #footer>
        <KButton :disabled="busy" @click="retiring = null">{{ t('dispatch.cancel') }}</KButton>
        <KButton variant="primary" :disabled="busy" data-testid="rule-retire" @click="retiring && change('kite_retire_rule', retiring, t('rules.retireDone', { n: retiring.seq }))">{{ t('rules.menu.retire') }}</KButton>
      </template>
    </KDialog>
  </div>
</template>

<style scoped>
.rv { display: flex; flex-direction: column; flex: 1 1 auto; min-height: 0; }
.rv ul { margin: 0; padding: 0; list-style: none; }
.rv-note { padding: 16px; color: var(--k-text-3); font-size: 13px; }
.rv-bar { display: flex; flex: none; flex-wrap: wrap; align-items: center; gap: 8px 12px; padding: 12px 16px; }
.rv-bar h3 { margin: 0; font-size: 14px; font-weight: 600; }
.rv-usage { flex: 1 1 0; min-width: 120px; color: var(--k-text-3); font-size: 12.5px; font-variant-numeric: tabular-nums; }
.rv-usage.is-warn { color: var(--k-warn); }
.rv-scroll { flex: 1 1 auto; min-height: 0; overflow-y: auto; border-top: var(--k-bw) solid var(--k-line); }
.rv-row { display: grid; grid-template-columns: 34px minmax(0, 1fr) auto; align-items: start; gap: 8px; padding: 10px 16px; border-bottom: var(--k-bw) solid var(--k-line-2); font-size: 13px; }
.rv-row:hover { background: var(--k-surface-2); }
.rv-seq { color: var(--k-text-3); line-height: 1.6; font-variant-numeric: tabular-nums; }
.rv-main { display: grid; gap: 4px; min-width: 0; }
.rv-main p { margin: 0; line-height: 1.6; overflow-wrap: anywhere; }
.rv-meta { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 10px; color: var(--k-text-3); font-size: 12px; overflow-wrap: anywhere; }
.is-retired p { color: var(--k-text-3); }
.k-link { padding: 0; border: 0; background: none; color: var(--k-warn); font: inherit; text-align: left; cursor: pointer; }
.k-link:hover { text-decoration: underline; }
.rv-meta .k-link { min-height: 0; line-height: inherit; }
.rv-more { padding: 10px 16px; color: var(--k-accent); font-size: 13px; }
.rv-fold { display: flex; align-items: center; gap: 6px; margin: 8px 10px; padding: 4px 6px; border: 0; background: none; color: var(--k-text-2); font-size: 13px; cursor: pointer; }
.rv-fold i { font-style: normal; transition: transform .15s; }
.rv-fold[aria-expanded='true'] i { transform: rotate(90deg); }
.rv-line { margin: 0; line-height: 1.7; overflow-wrap: anywhere; }
@media (prefers-reduced-motion: reduce) { .rv-fold i { transition: none; } }
@media (max-width: 760px) { .rv-usage { order: 3; flex-basis: 50%; } .rv-bar h3 { flex: 1 1 0; } .rv-bar :deep(.k-select) { order: 4; } }
</style>
