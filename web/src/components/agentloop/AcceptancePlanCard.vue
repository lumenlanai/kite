<script setup lang="ts">
// 验收应用待你确认的验收方案那张卡（kind=acceptance_plan）。
// 卡上逐条列出验收项、谁来验、什么时候验，红线是草稿里提议的、可以改勾；「按这份验」连同勾选的红线一起交给验收应用，
// 「不同意」什么都不带。只有你本人在网页上能答；方案在你看之前改过，就换成最新的并说一句。
import { computed, ref, watch } from 'vue'
import { useDecisionsStore } from '../../stores/decisions'
import { useAuthStore } from '../../stores/auth'
import { agoText } from '../../util/agoText'
import { vFullText } from '../../directives/fullText'
import { locale, t, type MessageKey } from '../../i18n'
import { registeredAppName } from '../../i18n/ecoApps'
import ReloginButton from '../ReloginButton.vue'
import type { AcceptancePlanItem, DecisionView } from '../../wire/events'

const props = defineProps<{ decision: DecisionView }>()
const decisions = useDecisionsStore()
const auth = useAuthStore()

const d = computed(() => props.decision)
const plan = computed(() => d.value.acceptancePlan!)
const live = computed(() => d.value.status === 'pending')
const busy = computed(() => decisions.isBusy(d.value.id))
const acting = computed(() => decisions.planActing[d.value.id] ?? '')
const asked = computed(() => agoText(d.value.createdAt))
const brand = computed(() => registeredAppName('flicker', locale.value))

// 勾选的红线：先按草稿里提议的来；方案换了一份（digest 变）就按新方案重来。
const picked = ref<Set<string>>(new Set())
watch(() => [plan.value.confirmationId, plan.value.digest], () => { picked.value = new Set(plan.value.items.filter((i) => i.redline).map((i) => i.id)) }, { immediate: true })
function toggle(id: string) {
  if (!live.value || busy.value) return
  const next = new Set(picked.value)
  if (next.has(id)) next.delete(id)
  else next.add(id)
  picked.value = next
}

const pre = computed(() => plan.value.items.filter((i) => i.verifyStage === 'pre_release').length)
const post = computed(() => plan.value.items.filter((i) => i.verifyStage === 'post_release').length)
const title = computed(() => t('decision.apc.title', { project: plan.value.projectName || plan.value.project, version: plan.value.version }))
const summary = computed(() => t('decision.apc.summary', { total: plan.value.items.length, pre: pre.value, post: post.value, redline: picked.value.size }))

// 谁来验、什么时候验：认不得的取值不显示，不露原码。
const OWNERS = ['agent', 'cli', 'human'] as const
const STAGES = ['pre_release', 'post_release'] as const
function metaOf(i: AcceptancePlanItem): string {
  const owner = (OWNERS as readonly string[]).includes(i.ownership) ? t(`decision.apc.owner.${i.ownership}` as MessageKey) : ''
  const stage = (STAGES as readonly string[]).includes(i.verifyStage) ? t(`decision.apc.stage.${i.verifyStage}` as MessageKey) : ''
  return [owner, stage].filter(Boolean).join(' · ')
}

const hours = computed(() => {
  const ms = d.value.expiresAt ? Date.parse(d.value.expiresAt) - Date.now() : NaN
  return Number.isFinite(ms) && ms > 0 ? Math.max(1, Math.ceil(ms / 3_600_000)) : 0
})

const note = computed<{ text: string; tone: 'info' | 'warn' | 'done' } | null>(() => {
  if (d.value.status === 'answered') return { text: t(d.value.answer === 'reject' ? 'decision.apc.done.rejected' : 'decision.apc.done.confirmed'), tone: d.value.answer === 'reject' ? 'info' : 'done' }
  if (d.value.status !== 'pending') return { text: t('decision.apc.gone'), tone: 'info' }
  return null
})

function act(action: 'confirm' | 'reject') {
  if (!live.value || busy.value) return
  void decisions.answerAcceptancePlan(d.value.id, action, action === 'confirm' ? plan.value.items.filter((i) => picked.value.has(i.id)).map((i) => i.id) : [])
}
</script>

<template>
  <article class="dc apc" :class="{ 'dc-settled': !live }" data-testid="decision-card" data-kind="acceptance_plan" :data-status="d.status" :aria-busy="busy || undefined">
    <div class="dc-meta">
      <span v-full-text="brand" class="dc-asker">{{ brand }}</span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p v-full-text="title" class="dc-question" data-testid="apc-title">{{ title }}</p>
    <p class="apc-sum" data-testid="apc-summary">{{ summary }}</p>

    <ul class="apc-list" tabindex="0" :aria-label="t('decision.apc.itemsLabel')" data-testid="apc-items">
      <li v-for="i in plan.items" :key="i.id" class="apc-row" :data-id="i.id">
        <label class="apc-pick">
          <input type="checkbox" :checked="picked.has(i.id)" :disabled="!live || busy" :data-testid="`apc-redline-${i.id}`" @change="toggle(i.id)" />
          <span class="apc-tag">{{ t('decision.apc.redline') }}</span>
        </label>
        <span class="apc-body">
          <span class="apc-st" data-testid="apc-statement">{{ i.statement }}</span>
          <small v-if="metaOf(i)" class="apc-meta" data-testid="apc-meta">{{ metaOf(i) }}</small>
        </span>
      </li>
    </ul>
    <p v-if="plan.itemsTruncated" class="apc-more" data-testid="apc-more">
      <a v-if="plan.webUrl" :href="plan.webUrl" target="_blank" rel="noopener">{{ t('decision.apc.moreHidden') }}</a>
      <template v-else>{{ t('decision.apc.moreHidden') }}</template>
    </p>

    <p v-if="note" class="apc-note" :data-tone="note.tone" role="status" data-testid="apc-note">{{ note.text }}</p>

    <div class="apc-foot">
      <template v-if="live">
        <span v-if="hours" class="apc-faint" data-testid="apc-expires">{{ t('decision.apc.expires', { hours }) }}</span>
        <div v-if="auth.cardNeedsRelogin(d)" class="apc-btns">
          <ReloginButton class="dc-opt dc-yes" :card="d.id" />
        </div>
        <div v-else class="apc-btns">
          <button type="button" class="dc-opt" :disabled="busy" data-testid="apc-reject" @click="act('reject')">{{ acting === 'reject' ? t('decision.apc.submitting') : t('decision.apc.reject') }}</button>
          <button type="button" class="dc-opt dc-yes" :disabled="busy" data-testid="apc-confirm" @click="act('confirm')">{{ acting === 'confirm' ? t('decision.apc.submitting') : t('decision.apc.confirm') }}</button>
        </div>
      </template>
      <div v-else class="apc-btns">
        <button type="button" class="dc-opt dc-yes" data-testid="apc-got-it" @click="decisions.acknowledge(d.id)">{{ t('decision.apc.gotIt') }}</button>
      </div>
    </div>
  </article>
</template>

<style scoped>
.dc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; height: 100%; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); min-width: 0; }
.dc-meta { display: flex; align-items: baseline; gap: 6px; min-width: 0; font-size: 11px; color: var(--ink-faint); }
.dc-asker { flex: 1 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; color: var(--ask-accent); font-weight: 600; }
.dc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.dc-ago { flex: none; }
.dc-question { flex: none; margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.apc-sum { flex: none; margin: 0; font-size: 12.5px; color: var(--ink-2); font-variant-numeric: tabular-nums; }
.apc-list { flex: 1 1 auto; min-height: 0; max-height: 300px; margin: 0; padding: 4px 10px; overflow-y: auto; overscroll-behavior: contain; list-style: none; border: 1px solid var(--line-2); border-radius: 9px; background: var(--paper); outline: none; }
.apc-list:focus-visible { box-shadow: 0 0 0 2px var(--azure-soft); }
.apc-row { display: flex; align-items: flex-start; gap: 10px; padding: 7px 0; border-top: 1px solid var(--line-2); min-width: 0; }
.apc-row:first-child { border-top: 0; }
.apc-pick { flex: none; display: inline-flex; align-items: center; gap: 4px; min-width: 24px; min-height: 24px; cursor: pointer; }
.apc-pick input { width: 16px; height: 16px; margin: 0; accent-color: var(--verm-ink); cursor: pointer; }
.apc-pick input:disabled { cursor: default; }
.apc-tag { font-size: 11.5px; color: var(--verm-ink); white-space: nowrap; }
.apc-body { display: flex; flex-wrap: wrap; align-items: baseline; gap: 2px 10px; min-width: 0; flex: 1 1 auto; font-size: 12.5px; line-height: 1.5; }
.apc-st { min-width: 0; color: var(--ink); overflow-wrap: anywhere; }
.apc-meta { flex: none; color: var(--ink-faint); font-size: 11.5px; white-space: nowrap; }
.apc-more { flex: none; margin: 0; font-size: 12px; color: var(--ink-faint); }
.apc-more a { color: var(--azure); text-underline-offset: 2px; }
.apc-faint { color: var(--ink-faint); font-size: 12px; }
.apc-note { flex: none; margin: 0; padding: 7px 10px; border-radius: 8px; background: var(--paper-3); color: var(--ink-2); font-size: 12.5px; line-height: 1.55; text-wrap: pretty; line-break: strict; }
.apc-note[data-tone='warn'] { background: var(--gold-wash); color: var(--gold-ink); }
.apc-note[data-tone='done'] { background: var(--teal-wash); color: var(--teal-ink); }
.apc-foot { flex: none; display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.apc-btns { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; margin-left: auto; }
.dc-opt { font: inherit; font-size: 12.5px; line-height: 1.4; color: var(--azure-strong); background: var(--azure-wash); border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; padding: 7px 14px; cursor: pointer; white-space: nowrap; }
.dc-opt:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 16%, var(--azure-wash)); }
.dc-yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
.dc-yes:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 88%, black); }
.dc-opt:disabled { opacity: 0.5; cursor: not-allowed; }
.dc-settled .apc-list { opacity: 0.75; }
@media (max-width: 640px) {
  .apc-row { flex-wrap: wrap; }
  .apc-body { flex-basis: calc(100% - 40px); flex-direction: column; align-items: flex-start; }
  .apc-foot { flex-direction: column; align-items: stretch; }
  .apc-btns { margin-left: 0; }
  .apc-btns .dc-opt { flex: 1 1 0; }
}
</style>
