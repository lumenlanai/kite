<script setup lang="ts">
// 设置 → 守则：用户写下的协作习惯。云鸢派活时按成员要做的事把对应的守则带给智能体，主持接手会话时带上主持类；
// 每条一句话，最多 20 条在用。这里和智能体经 MCP 读写的是同一份。
// 列表分两块：在用（会带给智能体）、已退役（折叠）。提示即入口：文字可点，直接去处理。
import { computed, onMounted, ref } from 'vue'
import AnchoredPopover from '../AnchoredPopover.vue'
import RuleEditDialog from './RuleEditDialog.vue'
import RuleMergeDialog from './RuleMergeDialog.vue'
import {
  RULE_IN_USE_LIMIT, RULE_SCENES, fetchRules, restoreRule, retireRule, ruleErrorText,
  type RuleList, type RuleView,
} from '../../api/rules'
import { locale, t, type MessageKey } from '../../i18n'

const emit = defineEmits<{ summary: [count: number | 'error'] }>()

const list = ref<RuleList | null>(null)
const loading = ref(true)
const failed = ref(false)
const slow = ref(false)
const notice = ref('')
const filter = ref('')
const retiredOpen = ref(false)
const retiring = ref('')
const busy = ref(false)
const editing = ref<{ rule?: RuleView } | null>(null)
const merging = ref<RuleView | null>(null)
const menuFor = ref('')
const menuAnchor = ref<HTMLElement | null>(null)
let seq = 0

async function load() {
  const mine = ++seq
  loading.value = true
  failed.value = false
  const timer = setTimeout(() => (slow.value = true), 1000)
  try {
    const next = await fetchRules()
    if (mine !== seq) return
    list.value = next
    emit('summary', next.inUse)
  } catch {
    if (mine !== seq) return
    failed.value = true
    if (!list.value) emit('summary', 'error')
  } finally {
    clearTimeout(timer)
    if (mine === seq) loading.value = false
  }
}
onMounted(load)

const all = computed(() => list.value?.rules ?? [])
const inUse = computed(() => all.value.filter((r) => r.status === 'in_use'))
const retired = computed(() => all.value.filter((r) => r.status === 'retired'))
const inUseCount = computed(() => list.value?.inUse ?? inUse.value.length)
const limit = computed(() => list.value?.limit ?? RULE_IN_USE_LIMIT)
const atLimit = computed(() => inUseCount.value >= limit.value)
const overLimit = computed(() => inUseCount.value > limit.value)
const shown = computed(() => (filter.value ? inUse.value.filter((r) => r.scenes.includes(filter.value)) : inUse.value))
const sceneCount = (s: string) => inUse.value.filter((r) => r.scenes.includes(s)).length
const sceneLabel = (s: string) => t(`rules.scene.${s}` as MessageKey)

function dateOf(iso: string): string {
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? '' : d.toLocaleDateString(locale.value === 'zh' ? 'zh-CN' : 'en-US', { month: 'numeric', day: 'numeric' })
}
function sourceText(r: RuleView): string {
  const first = r.sources[0]
  if (!first) return ''
  const name = first.label || first.id
  return r.sources.length > 1 ? `${name} ${t('rules.source.more', { n: r.sources.length - 1 })}` : name
}
function lastText(r: RuleView): string {
  return r.lastInjected ? t('rules.lastUsed', { name: r.lastInjected.codename, date: dateOf(r.lastInjected.at) }) : t('rules.neverUsed')
}
function seqOf(id?: string): number {
  return all.value.find((r) => r.id === id)?.seq ?? 0
}

// 一行最多一条提示：久未用上，点了就地问要不要退役。
type Hint = { kind: 'idle'; text: string }
function hintOf(r: RuleView): Hint | null {
  const idle = r.flags?.find((f) => f.flag === 'retire_candidate')
  if (idle) return { kind: 'idle', text: t('rules.flag.idle', { n: idle.idleStreak ?? 0 }) }
  return null
}
function onHint(r: RuleView) {
  retiring.value = r.id
}

function openMenu(r: RuleView, ev: Event) {
  menuAnchor.value = ev.currentTarget as HTMLElement
  menuFor.value = menuFor.value === r.id ? '' : r.id
}
const menuRule = computed(() => all.value.find((r) => r.id === menuFor.value) ?? null)
function closeMenu() {
  menuFor.value = ''
}
function pickMenu(kind: 'edit' | 'merge' | 'retire') {
  const r = menuRule.value
  closeMenu()
  if (!r) return
  if (kind === 'edit') editing.value = { rule: r }
  else if (kind === 'merge') merging.value = r
  else retiring.value = r.id
}

async function act(fn: () => Promise<void>, fallback: MessageKey = 'rules.err.fallback') {
  if (busy.value) return
  busy.value = true
  notice.value = ''
  try {
    await fn()
    retiring.value = ''
  } catch (e) {
    notice.value = ruleErrorText(e, fallback)
  } finally {
    busy.value = false
    await load()
  }
}
const doRetire = (r: RuleView) => act(() => retireRule(r.id, r.version))
const doRestore = (r: RuleView) => act(() => restoreRule(r.id, r.version))

function afterDialog() {
  editing.value = null
  merging.value = null
  void load()
}
</script>

<template>
  <div class="sr" data-testid="settings-rules">
    <section class="sr-intro">
      <div class="sr-titlebar">
        <h3>{{ t('settings.tab.rules') }}</h3>
        <button
          v-if="list"
          type="button"
          class="sr-btn primary"
          :disabled="atLimit"
          :title="atLimit ? t('rules.full') : undefined"
          data-testid="rules-new"
          @click="editing = {}"
        >{{ t('rules.new') }}</button>
      </div>
      <p>{{ t('rules.intro') }}</p>
    </section>

    <div v-if="loading && !list" class="sr-skel" aria-busy="true" :aria-label="t('common.loading')" data-testid="rules-loading">
      <span v-for="i in 3" :key="i" class="sr-skel-row" />
      <p v-if="slow" class="sr-muted" role="status">{{ t('common.loading') }}</p>
    </div>
    <div v-else-if="!list" class="sr-fail" role="alert" data-testid="rules-load-failed">
      <span>{{ t('rules.err.load') }}</span>
      <button type="button" class="sr-btn" @click="load">{{ t('rules.err.retry') }}</button>
    </div>

    <template v-else>
      <p v-if="failed" class="sr-banner bad" role="alert">{{ t('rules.err.load') }}</p>
      <p v-if="notice" class="sr-banner bad" role="alert" data-testid="rules-notice">{{ notice }}</p>
      <p v-if="overLimit" class="sr-banner" role="status" data-testid="rules-over">{{ t('rules.over', { n: inUseCount }) }}</p>
      <p v-else-if="atLimit" class="sr-banner" role="status" data-testid="rules-full">{{ t('rules.full') }}</p>

      <div class="sr-usage" data-testid="rules-usage">
        <b>{{ t('rules.usage', { n: inUseCount }) }}</b>
      </div>

      <p v-if="all.length === 0" class="sr-empty" data-testid="rules-empty">{{ t('rules.empty') }}</p>

      <template v-else>
        <div class="sr-chips" role="group" :aria-label="t('rules.edit.scenes')">
          <button type="button" class="sr-chip" :aria-pressed="filter === ''" data-testid="rules-filter-all" @click="filter = ''">{{ t('rules.filter.all') }} {{ inUse.length }}</button>
          <button
            v-for="s in RULE_SCENES"
            :key="s"
            type="button"
            class="sr-chip"
            :aria-pressed="filter === s"
            :title="t(`rules.sceneHint.${s}` as MessageKey)"
            :data-testid="`rules-filter-${s}`"
            @click="filter = filter === s ? '' : s"
          >{{ sceneLabel(s) }} {{ sceneCount(s) }}</button>
        </div>

        <ul class="sr-list" data-testid="rules-list">
          <li
            v-for="r in shown"
            :key="r.id"
            class="sr-row"
            :data-testid="`rule-row-${r.seq}`"
          >
            <div class="sr-main">
              <p class="sr-line"><i class="sr-seq">#{{ r.seq }}</i><span>{{ r.oneLine }}</span></p>
              <template v-if="retiring === r.id">
                <p class="sr-confirm">
                  <button type="button" class="sr-btn primary small" :disabled="busy" data-testid="rule-retire-confirm" @click="doRetire(r)">{{ t('rules.retire.confirm') }}</button>
                  <button type="button" class="sr-btn small" :disabled="busy" @click="retiring = ''">{{ t('rules.retire.cancel') }}</button>
                </p>
              </template>
              <template v-else>
                <p class="sr-meta">
                  <span v-for="s in r.scenes" :key="s" class="sr-tag">{{ sceneLabel(s) }}</span>
                  <span v-if="sourceText(r)" class="sr-faint">{{ sourceText(r) }}</span>
                  <span class="sr-faint">{{ lastText(r) }}</span>
                </p>
                <button v-if="hintOf(r)" type="button" class="sr-hint" :data-kind="hintOf(r)!.kind" :data-testid="`rule-hint-${r.seq}`" @click="onHint(r)">{{ hintOf(r)!.text }}</button>
              </template>
            </div>
            <div class="sr-acts">
              <button type="button" class="sr-btn small sr-edit" :data-testid="`rule-edit-${r.seq}`" @click="editing = { rule: r }">{{ t('rules.menu.edit') }}</button>
              <button
                type="button"
                class="sr-more"
                aria-haspopup="menu"
                :aria-expanded="menuFor === r.id"
                :aria-label="t('rules.menu.more')"
                :title="t('rules.menu.more')"
                :data-testid="`rule-more-${r.seq}`"
                @click="openMenu(r, $event)"
              ><i class="wb-ico" style="--src: url(/icons/wb/more.svg)" aria-hidden="true"></i></button>
            </div>
          </li>
          <li v-if="shown.length === 0" class="sr-none">{{ t('rules.noneInScene') }}</li>
        </ul>

        <section v-if="retired.length" class="sr-block" data-testid="rules-retired">
          <button type="button" class="sr-fold" :aria-expanded="retiredOpen" data-testid="rules-retired-toggle" @click="retiredOpen = !retiredOpen">
            <span class="sr-caret" :class="{ open: retiredOpen }" aria-hidden="true">›</span>{{ t('rules.retired.title', { n: retired.length }) }}
          </button>
          <ul v-if="retiredOpen" class="sr-list">
            <li v-for="r in retired" :key="r.id" class="sr-row compact" :data-testid="`rule-retired-${r.seq}`">
              <div class="sr-main">
                <p class="sr-line dim"><i class="sr-seq">#{{ r.seq }}</i><span>{{ r.oneLine }}</span></p>
                <p v-if="r.mergedInto" class="sr-meta"><span class="sr-faint">{{ t('rules.retired.mergedInto', { n: seqOf(r.mergedInto) }) }}</span></p>
              </div>
              <div class="sr-acts"><button type="button" class="sr-btn small" :disabled="busy" @click="doRestore(r)">{{ t('rules.retired.restore') }}</button></div>
            </li>
          </ul>
        </section>
      </template>
    </template>

    <AnchoredPopover :open="!!menuRule" :anchor="menuAnchor" placement="bottom-end" :gap="4" role="menu" testid="rule-menu" @close="closeMenu">
      <div class="sr-menu">
        <button type="button" role="menuitem" data-testid="rule-menu-edit" @click="pickMenu('edit')">{{ t('rules.menu.edit') }}</button>
        <button type="button" role="menuitem" data-testid="rule-menu-merge" :disabled="inUse.length < 2" @click="pickMenu('merge')">{{ t('rules.menu.merge') }}</button>
        <button type="button" role="menuitem" data-testid="rule-menu-retire" @click="pickMenu('retire')">{{ t('rules.menu.retire') }}</button>
      </div>
    </AnchoredPopover>

    <RuleEditDialog v-if="editing" :rule="editing.rule" :rules="all" @close="editing = null" @saved="afterDialog" />
    <RuleMergeDialog v-if="merging" :rule="merging" :others="inUse.filter((r) => r.id !== merging!.id)" @close="merging = null" @saved="afterDialog" />
  </div>
</template>

<style scoped>
.sr { display: grid; gap: 12px; min-width: 0; }
.sr-titlebar { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 4px; }
.sr-intro h3 { margin: 0; color: var(--ink); font-size: 15px; }
.sr-intro p { margin: 0; color: var(--ink-2); font-size: 13px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.sr-muted { margin: 0; color: var(--ink-faint); font-size: 12.5px; }
.sr-skel { display: grid; gap: 8px; }
.sr-skel-row { height: 52px; border-radius: 8px; background: linear-gradient(90deg, var(--paper-2), var(--line-2), var(--paper-2)); background-size: 200% 100%; animation: sr-shimmer 1.4s ease-in-out infinite; }
@keyframes sr-shimmer { from { background-position: 100% 0; } to { background-position: -100% 0; } }
@media (prefers-reduced-motion: reduce) { .sr-skel-row { animation: none; } }
.sr-fail { display: flex; align-items: center; gap: 10px; color: var(--ink-2); font-size: 13px; }
.sr-banner { margin: 0; padding: 8px 12px; border: 1px solid var(--gold-line); border-radius: 9px; background: var(--gold-wash); color: var(--gold-ink); font-size: 12.5px; line-height: 1.55; text-wrap: pretty; line-break: strict; }
.sr-banner.bad { border-color: var(--verm-wash); background: transparent; color: var(--verm-ink); }
.sr-usage { display: flex; flex-wrap: wrap; align-items: baseline; gap: 4px 12px; color: var(--ink-2); font-size: 12.5px; }
.sr-usage b { color: var(--ink); font-size: 13px; font-variant-numeric: tabular-nums; }
.sr-empty, .sr-none { margin: 0; padding: 18px 8px; color: var(--ink-faint); font-size: 13px; line-height: 1.7; text-align: center; text-wrap: pretty; line-break: strict; }
.sr-chips { display: flex; flex-wrap: wrap; gap: 6px; }
.sr-chip { padding: 3px 10px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper); color: var(--ink-2); font: inherit; font-size: 12px; white-space: nowrap; cursor: pointer; transition: border-color .15s ease, background-color .15s ease; }
.sr-chip:hover { border-color: var(--azure-soft); }
.sr-chip[aria-pressed='true'] { border-color: var(--azure); background: var(--azure-wash); color: var(--azure-ink); }
.sr-chip:focus-visible, .sr-hint:focus-visible, .sr-more:focus-visible, .sr-fold:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.sr-list { display: grid; margin: 0; padding: 0; list-style: none; border: 1px solid var(--line); border-radius: 10px; overflow: hidden; }
.sr-row { display: flex; align-items: flex-start; justify-content: space-between; gap: 10px; min-width: 0; padding: 10px 10px 10px 14px; border-top: 1px solid var(--line-2); background: var(--paper); transition: background-color .15s ease; }
.sr-row:first-child { border-top: 0; }
.sr-row:hover { background: var(--paper-2); }
.sr-main { display: grid; gap: 4px; min-width: 0; flex: 1 1 auto; }
.sr-line { display: flex; gap: 6px; margin: 0; color: var(--ink); font-size: 14px; line-height: 1.5; overflow-wrap: anywhere; }
.sr-line.dim { color: var(--ink-faint); }
.sr-seq { flex: none; color: var(--ink-faint); font-style: normal; font-variant-numeric: tabular-nums; }
.sr-meta { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 8px; margin: 0; font-size: 12px; min-width: 0; }
.sr-tag { padding: 0 8px; border-radius: 999px; background: var(--paper-3); color: var(--ink-2); font-size: 11.5px; white-space: nowrap; }
.sr-faint { color: var(--ink-faint); overflow-wrap: anywhere; }
.sr-hint { justify-self: start; max-width: 100%; padding: 0; border: 0; background: none; color: var(--gold-ink); font: inherit; font-size: 12.5px; line-height: 1.5; text-align: left; cursor: pointer; text-wrap: pretty; line-break: strict; }
.sr-hint:hover { text-decoration: underline; text-underline-offset: 3px; }
.sr-confirm { display: flex; flex-wrap: wrap; gap: 6px; margin: 0; }
.sr-acts { display: flex; align-items: center; gap: 4px; flex: none; }
.sr-edit { opacity: 0; transition: opacity .15s ease; }
.sr-row:hover .sr-edit, .sr-row:focus-within .sr-edit { opacity: 1; }
@media (hover: none) { .sr-edit { display: none; } }
.sr-more { display: grid; place-items: center; width: 30px; height: 30px; padding: 0; border: 1px solid transparent; border-radius: 7px; background: none; color: var(--ink-2); cursor: pointer; }
.sr-more:hover, .sr-more[aria-expanded='true'] { background: var(--paper-3); color: var(--ink); }
.sr-block { display: grid; gap: 8px; }
.sr-block h4 { margin: 0; color: var(--ink-2); font-size: 12.5px; font-weight: 600; }
.sr-row.compact { align-items: center; }
.sr-fold { justify-self: start; display: inline-flex; align-items: center; gap: 4px; padding: 2px 0; border: 0; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; font-weight: 600; cursor: pointer; }
.sr-caret { display: inline-block; transition: transform .15s ease; }
.sr-caret.open { transform: rotate(90deg); }
.sr-btn { border: 1px solid var(--line); border-radius: 7px; padding: 5px 12px; background: var(--paper); color: var(--ink-2); font: inherit; font-size: 12.5px; white-space: nowrap; cursor: pointer; transition: border-color .15s ease, color .15s ease; }
.sr-btn.small { padding: 3px 10px; }
.sr-btn.primary { border-color: transparent; background: var(--azure); color: var(--on-accent); }
.sr-btn:hover:not(:disabled) { border-color: var(--azure-soft); color: var(--azure-ink); }
.sr-btn.primary:hover:not(:disabled) { color: var(--on-accent); filter: brightness(1.06); }
.sr-btn:disabled { opacity: .5; cursor: default; }
.sr-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.sr-menu { display: grid; min-width: 150px; padding: 4px; }
.sr-menu button { padding: 7px 10px; border: 0; border-radius: 6px; background: none; color: var(--ink); font: inherit; font-size: 13px; text-align: left; cursor: pointer; }
.sr-menu button:hover:not(:disabled) { background: var(--paper-3); }
.sr-menu button:disabled { color: var(--ink-faint); cursor: default; }
</style>
