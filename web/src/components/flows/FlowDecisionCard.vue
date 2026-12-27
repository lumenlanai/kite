<script setup lang="ts">
// 一次发布或验收环境在等你的卡（kind=flow_run）：确认开始、继续到下一步、请求退回。
// 答复只带这张卡自己的摘要；服务端收下不等于已经继续，结果按它回的运行状态说。结果用浮层说，不在卡里插提示。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { FlowApiError, flowErrorText, flowsApi } from '../../api/flows'
import { toast, toastError } from '../../composables/useToast'
import { locale, t, type MessageKey } from '../../i18n'
import { useDecisionsStore } from '../../stores/decisions'
import { useRouteDialogsStore } from '../../stores/routeDialogs'
import { flowCardOf } from '../../util/flowCard'
import { consoleOpensHere } from '../../util/mobileHandoff'
import { lt, opsList, opsMoney } from '../../util/opsFormat'
import type { DecisionView } from '../../wire/events'
import type { FlowCardStep, FlowDiff, FlowRun, FlowRunCard } from '../../wire/flows'
import AnchoredPopover from '../AnchoredPopover.vue'
import { botAt } from '../bots/botTime'

const props = defineProps<{ decision: DecisionView }>()
const decisions = useDecisionsStore()
const routeDialogs = useRouteDialogsStore()
const router = useRouter()
const card = computed(() => flowCardOf(props.decision)!)
const start = computed(() => (card.value.action === 'run' ? card.value : null))
/** 按钮与结果的叫法：开始按用途分，其余按卡分。 */
const act = computed(() => (card.value.action === 'run' ? card.value.kind : card.value.action === 'confirm' ? 'confirm' : 'undo'))
const tag = computed(() => t(`flow.card.kind.${card.value.action === 'request_undo' ? 'undo' : card.value.kind}`))
const again = computed(() => !!start.value?.releasedBefore && start.value.kind === 'release')
const question = computed(() => (again.value ? t('flow.card.again', { version: `${start.value!.product.name} ${start.value!.versionLabel}` }) : props.decision.question))
const expired = computed(() => decisions.isExpired(props.decision))

const KINDS = ['server', 'disk', 'ip', 'snapshot', 'security_group']
const kindName = (k: string) => t(`flow.card.kind.${KINDS.includes(k) ? k : 'other'}` as MessageKey)
function lasts(minutes: number) {
  return minutes % 60 ? t('flow.card.minutes', { n: minutes }) : t('flow.card.hours', { n: minutes / 60 })
}
const stepText = (s: FlowCardStep) => {
  const label = [lt(s.label), s.target].filter(Boolean).join(' · ')
  return s.group === 'steps' ? label : t(`flow.card.only.${s.group}`, { step: label })
}
interface Row { key: 'close' | 'create' | 'delete' | 'change' | 'script' | 'separate'; lines: string[] }
const rows = computed<Row[]>(() => {
  const c = start.value
  if (!c) return []
  const of = (test: (s: FlowCardStep) => boolean) => c.steps.filter(test).map(stepText)
  const scripts = of((s) => s.kind === 'entry')
  const all: Row[] = [
    { key: 'close', lines: c.cap.maxMinutes > 0 ? [t('flow.card.close.after', { time: lasts(c.cap.maxMinutes) })] : [] },
    { key: 'create', lines: of((s) => s.kind !== 'entry' && s.risk === 'cost') },
    { key: 'delete', lines: [...(c.deletes ? [t('flow.card.delete.most', { n: c.deletes.max, kinds: opsList([...new Set(c.deletes.kinds.map(kindName))]) })] : []), ...of((s) => s.kind !== 'entry' && s.risk === 'delete')] },
    { key: 'change', lines: of((s) => s.kind !== 'entry' && s.risk !== 'cost' && s.risk !== 'delete') },
    { key: 'script', lines: c.machines.length ? [...scripts, t('flow.card.script.on', { name: opsList(c.machines) })] : scripts },
    { key: 'separate', lines: c.steps.filter((s) => s.separate).map((s) => t('flow.card.separate.step', { step: lt(s.label), service: s.serviceName })) },
  ]
  return all.filter((r) => r.lines.length)
})
const estimate = (c: FlowRunCard) => (['compute', 'disk', 'traffic'] as const).filter((k) => c.cap[k].amountMinor > 0).map((k) => {
  const line = t(`flow.card.spend.${k}`, { amount: opsMoney(c.cap[k]) })
  const basis = k === 'traffic' ? lt(c.cap.trafficBasis) : ''
  return basis ? `${line} · ${basis}` : line
})
/** 花费明细与这次的改动放在浮层里：卡的大小与各行位置不变。改动点了才取。 */
const shown = ref<'' | 'spend' | 'diff'>('')
const spendBtn = ref<HTMLElement | null>(null)
const diffBtn = ref<HTMLElement | null>(null)
const diff = ref<FlowDiff>()
const diffFailed = ref(false)
async function toggleDiff() {
  shown.value = shown.value === 'diff' ? '' : 'diff'
  if (!shown.value || diff.value) return
  diffFailed.value = false
  try {
    diff.value = (await flowsApi.run(card.value.runId, true)).plan?.diff
  } catch { /* 下面按没读到显示 */ }
  diffFailed.value = !diff.value
}

/** 步骤特别多、放不下时才滚动，底边淡出表示下面还有。 */
const body = ref<HTMLElement | null>(null)
const more = ref(false)
function measure() {
  const el = body.value
  more.value = !!el && el.scrollTop + el.clientHeight < el.scrollHeight - 2
}
let watching: ResizeObserver | undefined
onMounted(() => {
  measure()
  if (typeof ResizeObserver === 'undefined' || !body.value) return
  watching = new ResizeObserver(measure)
  for (const el of [body.value, ...body.value.children]) watching.observe(el)
})
onBeforeUnmount(() => watching?.disconnect())

const busy = ref(false)
/** go 是去控制台页面的入口：这块屏幕打不开控制台页面时不给。 */
function settle(msg: string, bad = false, go?: { label: string; run: () => void }) {
  if (bad) toast(msg, 8000, 'error', consoleOpensHere() ? go : undefined)
  else toast(msg)
  decisions.forget(props.decision.id)
}
function goTo(run: FlowRun, whole: boolean) {
  routeDialogs.close()
  const at = [run.app, run.product.id, ...(whole ? [run.runId] : [])].map(encodeURIComponent)
  void router.push(`/apps/${at.join('/')}`)
}
const stateText = (state: FlowRun['state'], late = false) => t(late ? 'flow.card.state.late' : `flow.card.state.${state}`)
function tell(run: FlowRun) {
  settle(stateText(run.state, run.state === 'paused' && run.current?.code === 'step_timed_out' || run.code === 'step_timed_out'), true,
    run.actions.length ? { label: t('flow.card.go'), run: () => goTo(run, true) } : undefined)
}
/** 答复有没有真的生效，只看回来的运行。 */
function took(run: FlowRun, yes: boolean): boolean {
  const { action } = card.value
  if (action === 'request_undo') return yes ? run.state === 'undone' || (run.state === 'finishing' && run.outcome === 'undone') : true
  if (yes) return run.state === 'running' || run.state === 'succeeded' || (run.state === 'finishing' && (run.outcome ?? 'succeeded') === 'succeeded')
  return action === 'run' ? run.state === 'rejected' : run.state === 'stopped' || (run.state === 'finishing' && run.outcome === 'stopped')
}
/** 运行还停在这张卡问的那件事上。 */
function stillAsks(run: FlowRun): boolean {
  const c = card.value
  if (c.action === 'run') return run.state === 'awaiting_approval'
  return c.action === 'confirm' && run.state === 'paused' && run.code === 'needs_person' && run.current?.stepId === c.stepId
}
async function refused(e: unknown) {
  const code = e instanceof FlowApiError ? e.code : ''
  const detail = e instanceof FlowApiError ? e.detail : {}
  if (code === 'flow_plan_stale') {
    const run = await flowsApi.run(card.value.runId).catch(() => null)
    if (detail.changed?.length) settle(flowErrorText(e), true, run ? { label: t('flow.card.preview'), run: () => goTo(run, false) } : undefined)
    else if (run) tell(run)
    else toastError(t('flow.card.failed'))
    void decisions.load()
  } else if (code === 'flow_run_ended') settle(detail.state ? stateText(detail.state) : flowErrorText(e), true)
  else if (code === 'flow_not_found') settle(flowErrorText(e), true)
  else toastError([flowErrorText(e), ...(detail.blockers ?? []).map((b) => lt(b.reason))].join('\n'))
}
async function answer(yes: boolean) {
  if (busy.value) return
  busy.value = true
  try {
    const run = await flowsApi.decide(card.value.runId, card.value.planDigest, yes)
    if (took(run, yes)) settle(t(`flow.card.${yes ? 'done' : 'declined'}.${act.value}`))
    else if (stillAsks(run)) toastError(t('flow.card.state.awaiting_approval'))
    else tell(run)
  } catch (e) {
    await refused(e)
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <article class="dc" data-testid="decision-card" data-kind="flow_run" :data-action="card.action">
    <div class="dc-meta"><span class="dc-asker">{{ tag }}</span></div>
    <p class="dc-question">{{ question }}</p>
    <div ref="body" class="fd-body" :class="{ 'has-more': more }" tabindex="0" @scroll.passive="measure">
      <dl v-if="start" class="fd-rows">
        <div v-if="start.cap.total.amountMinor > 0" data-row="spend">
          <dt>{{ t('flow.card.spend') }}</dt>
          <dd>
            <b class="fd-total">{{ opsMoney(start.cap.total) }}</b>
            <button ref="spendBtn" type="button" class="fd-link" :aria-expanded="shown === 'spend'" data-testid="flow-card-spend" @click="shown = shown === 'spend' ? '' : 'spend'">{{ t('flow.card.spend.show') }}</button>
          </dd>
        </div>
        <div v-for="r in rows" :key="r.key" :data-row="r.key">
          <dt>{{ t(`flow.card.${r.key}`) }}</dt>
          <dd><span v-for="(line, i) in r.lines" :key="i">{{ line }}</span></dd>
        </div>
        <div data-row="diff">
          <dt>{{ t('flow.card.diff') }}</dt>
          <dd>
            <span v-if="!start.changes">{{ t(start.changes === undefined ? 'flow.card.diff.first' : 'flow.card.diff.none') }}</span>
            <template v-else>
              {{ t('flow.card.diff.some', { n: start.changes }) }}
              <button ref="diffBtn" type="button" class="fd-link" :aria-expanded="shown === 'diff'" data-testid="flow-card-diff" @click="toggleDiff">{{ t('flow.card.diff.show') }}</button>
            </template>
          </dd>
        </div>
      </dl>
      <p v-else class="fd-text">{{ t(card.action === 'confirm' ? 'flow.card.stops' : 'flow.card.undo') }}</p>
    </div>
    <div class="fd-foot">
      <span class="fd-faint">{{ expired ? t('flow.card.expired') : decision.expiresAt ? t('adminOpCard.due', { time: botAt(decision.expiresAt, locale) }) : '' }}</span>
      <div class="fd-btns">
        <button type="button" class="dc-opt" :disabled="busy || expired" data-testid="flow-card-no" @click="answer(false)">{{ t(`flow.card.no.${act}`) }}</button>
        <button type="button" class="dc-opt dc-yes" :disabled="busy || expired" data-testid="flow-card-yes" @click="answer(true)">{{ t(again ? 'flow.card.yes.again' : `flow.card.yes.${act}`) }}</button>
      </div>
    </div>
    <AnchoredPopover v-if="start" :open="shown === 'spend'" :anchor="spendBtn" :width="280" :label="t('flow.card.spend.show')" testid="flow-card-more" @close="shown = ''">
      <ul class="fd-more">
        <li v-for="line in estimate(start)" :key="line">{{ line }}</li>
        <li>{{ t('flow.card.spend.note') }}</li>
      </ul>
    </AnchoredPopover>
    <AnchoredPopover v-if="start?.changes" :open="shown === 'diff'" :anchor="diffBtn" placement="top-end" :width="300" :label="t('flow.card.diff.show')" testid="flow-card-more" @close="shown = ''">
      <ul v-if="diff" class="fd-more">
        <li v-for="s in diff.steps" :key="s.stepId">{{ lt(s.label) }}<pre v-if="s.lines.length">{{ s.lines.join('\n') }}</pre></li>
        <li v-for="s in diff.scripts" :key="s.path">{{ s.path }}<pre>{{ s.patch }}</pre></li>
      </ul>
      <p v-else class="fd-more">{{ t(diffFailed ? 'flow.card.diff.failed' : 'flow.card.diff.loading') }}</p>
    </AnchoredPopover>
  </article>
</template>

<style scoped>
.dc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; height: 100%; max-height: 100%; min-width: 0; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); }
.dc-meta { font-size: 11px; }
.dc-asker { color: var(--ask-accent); font-weight: 600; }
.dc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.dc-question { flex: none; margin: 0; color: var(--ink); font-size: 15px; font-weight: 600; line-height: 1.55; overflow-wrap: anywhere; }
.fd-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; outline: none; }
.fd-body.has-more { -webkit-mask-image: linear-gradient(#000 calc(100% - 32px), transparent); mask-image: linear-gradient(#000 calc(100% - 32px), transparent); }
.fd-body:focus-visible { border-radius: 4px; box-shadow: 0 0 0 2px var(--azure-soft); }
.fd-rows { display: flex; flex-direction: column; gap: 6px; margin: 0; font-size: 13px; line-height: 1.6; }
.fd-rows > div { display: grid; grid-template-columns: 96px minmax(0, 1fr); gap: 10px; align-items: baseline; }
.fd-rows dt { color: var(--ink-faint); font-size: 12px; }
.fd-rows dd { min-width: 0; margin: 0; color: var(--ink); overflow-wrap: anywhere; }
.fd-rows dd > span { display: block; }
.fd-rows [data-row='delete'] dd { color: var(--verm-ink); }
.fd-rows [data-row='separate'] dd { color: var(--gold-ink); }
.fd-total { font-size: 20px; line-height: 1.3; }
.fd-more { box-sizing: border-box; max-height: 180px; margin: 0; padding: 12px 14px; overflow-y: auto; color: var(--ink-2); font-size: 12px; line-height: 1.7; list-style: none; overflow-wrap: anywhere; }
.fd-more pre { margin: 2px 0 6px; padding: 6px 8px; border-radius: 6px; background: var(--paper-3); font-size: 11.5px; white-space: pre-wrap; overflow-wrap: anywhere; }
.fd-text { margin: 0; color: var(--ink-2); font-size: 13px; line-height: 1.7; }
.fd-link { margin-left: 6px; padding: 0; border: 0; background: none; color: var(--azure-strong); font: inherit; font-size: 12px; cursor: pointer; }
.fd-link:hover { text-decoration: underline; }
.fd-foot { flex: none; display: flex; align-items: center; justify-content: space-between; gap: 10px; min-height: 34px; }
.fd-faint { min-width: 0; color: var(--ink-faint); font-size: 12px; }
.fd-btns { display: flex; flex: none; gap: 8px; margin-left: auto; }
.dc-opt { padding: 7px 14px; border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; background: var(--azure-wash); color: var(--azure-strong); font: inherit; font-size: 12.5px; line-height: 1.4; white-space: nowrap; cursor: pointer; }
.dc-opt:disabled { opacity: .5; cursor: not-allowed; }
.dc-yes { border-color: var(--azure); background: var(--azure); color: var(--on-accent); font-weight: 600; }
@media (max-width: 680px) {
  .dc { gap: 6px; padding: 12px 14px; }
  .dc-question { font-size: 14px; line-height: 1.45; }
  .fd-rows { gap: 4px; font-size: 12.5px; line-height: 1.5; }
  .fd-rows > div { grid-template-columns: 78px minmax(0, 1fr); gap: 8px; }
  .fd-rows dt { font-size: 11.5px; }
  .fd-total { font-size: 17px; }
  /* 到期时间与按钮一行放不下时，到期时间自己占一行 */
  .fd-foot { flex-wrap: wrap; gap: 4px 10px; min-height: 44px; }
  .fd-faint:empty { display: none; }
  .fd-btns { flex: 0 1 auto; max-width: 100%; }
  .dc-opt { min-width: 44px; min-height: 44px; white-space: normal; }
}
</style>
