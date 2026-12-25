<script setup lang="ts">
// 一次发布或验收环境停下后，只有本人能做的几件事：判定有没有生效、重试、已处理、已在控制台确认。
// 有哪些按钮只看服务端给的 actions。点一次就生效，带着正在看的那一版；期间变了就原位换成最新状态，不自动重发。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { onFlowRun } from '../../apps/flowRuns'
import { flowErrorText, flowsApi } from '../../api/flows'
import { isOpPwCancelled } from '../../api/opPassword'
import { toast, toastError } from '../../composables/useToast'
import { t } from '../../i18n'
import { lt } from '../../util/opsFormat'
import type { FlowRun, FlowStepView } from '../../wire/flows'
import GuardedDialog from '../plugins/GuardedDialog.vue'

const props = defineProps<{ run: FlowRun }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const JUDGE = ['applied', 'not_applied', 'handled', 'console_checked'] as const
type Act = (typeof JUDGE)[number] | 'retry'

const run = ref(props.run)
const busy = ref(false)
const judge = computed(() => JUDGE.filter((a) => run.value.actions.includes(a)))
const retry = computed(() => run.value.actions.includes('retry'))
const asks = computed(() => judge.value.length > 0 || retry.value)

const title = computed(() => t(`flow.settle.title.${run.value.kind}`, { what: `${run.value.product.name} ${run.value.versionLabel}`.trim() }))
const stateText = (r: FlowRun) => t(r.state === 'awaiting_approval' || r.state === 'paused' ? `flow.settle.state.${r.state}` : `flow.card.state.${r.state}`)
const reason = computed(() => lt(run.value.current?.reason))
/** 停在一步上时先说原因；在收尾或已经结束时先说现在的状态。 */
const lead = computed(() => (run.value.state === 'paused' && reason.value) || stateText(run.value))

/** 这一步对什么做：用到的服务或电脑，和确认时写明的内容。 */
function on(stepId: string): string[] {
  const ask = run.value.plan?.asks.find((a) => a.stepId === stepId)
  return ask ? [[...new Set([ask.serviceName, ask.target, lt(ask.preview?.summary)])].filter(Boolean).join(' · '), ...(ask.preview?.lines ?? []).map(lt)] : []
}
interface Row { key: 'why' | 'next' | 'step' | 'on' | 'left'; lines: string[] }
const rows = computed<Row[]>(() => {
  const { current, state, steps } = run.value
  if (!current) return []
  // 没清理掉的可能不止一项，「我已处理」对它们全部生效，所以逐项列出。主要步骤排在收尾步骤前面。
  const open = (s: FlowStepView, i: number) => (i < current.total ? s.kind === 'entry' && s.state === 'running' : s.state === 'failed' || s.state === 'unknown')
  const left = state === 'cleanup_failed' ? steps.filter(open) : []
  const all: Row[] = left.length
    ? [{ key: 'left', lines: left.map((s) => [lt(s.label), on(s.stepId)[0], lt(s.reason)].filter(Boolean).join(' · ')) }]
    : [
        { key: 'step', lines: [[lt(current.label), current.index > 0 ? t('flow.settle.at', { n: current.index, total: current.total }) : ''].filter(Boolean).join(' · ')] },
        { key: 'on', lines: on(current.stepId) },
        { key: 'why', lines: [lead.value === reason.value ? '' : reason.value] },
      ]
  all.push({ key: 'next', lines: [lt(current.next)] })
  return all.filter((r) => r.lines.some(Boolean))
})

// 刚弹出来，或按钮刚换过，半秒内点了不算：免得点到的不是看见的那个。
const armed = ref(false)
let timer: ReturnType<typeof setTimeout> | undefined
watch(() => [run.value.current?.stepId, ...run.value.actions].join(), () => {
  armed.value = false
  clearTimeout(timer)
  timer = setTimeout(() => { armed.value = true }, 500)
}, { immediate: true })

let gone = false
/** 晚到的旧版本不顶掉新的。 */
function take(next: FlowRun) {
  if (!gone && next.rev >= run.value.rev) run.value = { ...next, plan: next.plan ?? run.value.plan }
}
const refresh = () => flowsApi.run(run.value.runId).then(take, () => {})
const off = onFlowRun((e) => { if (!e || (e.runId === run.value.runId && e.rev > run.value.rev)) void refresh() })
onBeforeUnmount(() => { gone = true; off(); clearTimeout(timer) })

async function act(action: Act) {
  if (busy.value || !armed.value) return
  busy.value = true
  try {
    const next = await flowsApi.control(run.value.runId, action, run.value.rev)
    take(next)
    emit('changed')
    toast(stateText(next))
    if (!asks.value) emit('close')
  } catch (e) {
    if (isOpPwCancelled(e)) return
    await refresh()
    toastError(flowErrorText(e))
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <GuardedDialog :title="title" data-testid="flow-settle-dialog" @close="!busy && emit('close')">
    <div class="fs-body" tabindex="0">
      <p class="fs-lead" data-testid="flow-settle-lead">{{ lead }}</p>
      <dl class="fs-rows">
        <div v-for="r in rows" :key="r.key" :data-row="r.key">
          <dt>{{ t(`flow.settle.${r.key}`) }}</dt>
          <dd><span v-for="(line, i) in r.lines" :key="i">{{ line }}</span></dd>
        </div>
      </dl>
    </div>
    <template #acts>
      <div class="fs-acts">
        <div class="fs-judge">
          <button v-for="a in judge" :key="a" type="button" class="wb-btn" :disabled="busy || !armed" :data-testid="`flow-settle-${a}`" @click="act(a)">{{ t(`flow.settle.act.${a}`) }}</button>
        </div>
        <button v-if="retry" type="button" class="wb-btn" :disabled="busy || !armed" data-testid="flow-settle-retry" @click="act('retry')">{{ t('flow.settle.act.retry') }}</button>
        <button type="button" class="wb-btn" :disabled="busy" data-testid="flow-settle-close" @click="emit('close')">{{ t('common.close') }}</button>
      </div>
    </template>
  </GuardedDialog>
</template>

<style scoped>
/* 高度固定：运行有更新、内容变多变少时按钮都在原处，放不下才在里面滚动。 */
.fs-body { height: 176px; overflow-y: auto; overscroll-behavior: contain; outline: none; }
.fs-body:focus-visible { border-radius: 4px; box-shadow: 0 0 0 2px var(--azure-soft); }
.fs-lead { margin: 0 0 12px; color: var(--ink); font-size: 14px; font-weight: 600; line-height: 1.55; overflow-wrap: anywhere; }
.fs-rows { display: flex; flex-direction: column; gap: 8px; margin: 0; font-size: 13px; line-height: 1.6; }
.fs-rows > div { display: grid; grid-template-columns: 96px minmax(0, 1fr); gap: 10px; align-items: baseline; }
.fs-rows dt { color: var(--ink-faint); font-size: 12px; }
.fs-rows dd { min-width: 0; margin: 0; color: var(--ink); overflow-wrap: anywhere; }
.fs-rows dd > span { display: block; }
/* 关闭总在最右、重试挨着它，判定在左边：少了哪个，其余的都不动。 */
.fs-acts { display: flex; flex: 1 1 auto; align-items: center; justify-content: flex-end; gap: 8px; min-width: 0; }
.fs-judge { display: flex; gap: 8px; min-width: 0; margin-right: auto; }
.fs-acts .wb-btn { white-space: nowrap; }
.fs-acts .wb-btn:disabled { opacity: .5; cursor: not-allowed; }
@media (max-width: 680px) {
  .fs-body { height: 220px; }
  .fs-rows > div { grid-template-columns: 84px minmax(0, 1fr); gap: 8px; }
  .fs-acts { flex-wrap: wrap; }
  .fs-judge { flex: 1 0 100%; min-height: 34px; }
  .fs-judge .wb-btn { flex: 1 1 0; justify-content: center; }
}
</style>
