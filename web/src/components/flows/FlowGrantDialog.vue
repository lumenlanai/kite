<script setup lang="ts">
// 允许智能体自己开始一次发布或验收环境：从一次本人确认过且成功的运行上设，也在这里看和关掉已有的。
// 能不能设由服务端说；填错时标到那一项，提示贴在输入框下面浮着，不占位置。允许要操作密码，关掉不要。
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { FlowApiError, flowErrorText, flowsApi } from '../../api/flows'
import { isOpPwCancelled } from '../../api/opPassword'
import { toast, toastError } from '../../composables/useToast'
import { locale, t, type MessageKey } from '../../i18n'
import { lt, opsMoney } from '../../util/opsFormat'
import type { FlowDefinition, FlowGrant, FlowRun } from '../../wire/flows'
import { botAt } from '../bots/botTime'
import GuardedDialog from '../plugins/GuardedDialog.vue'

const props = defineProps<{ runId: string }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const FIELDS = ['versions', 'maxRuns', 'cap', 'days'] as const
type Field = (typeof FIELDS)[number]

const run = ref<FlowRun>()
const grants = ref<FlowGrant[]>([])
const failed = ref(false)
const busy = ref(false)
const adding = ref(false)
const pastOpen = ref(false)
const form = reactive<Record<Field, string>>({ versions: '', maxRuns: '10', cap: '', days: '30' })
const bad = ref<Field[]>([])
const inputs = ref<HTMLInputElement[]>([])
const live = computed(() => grants.value.filter((g) => g.state === 'active' || g.state === 'changed'))
const past = computed(() => grants.value.filter((g) => !live.value.includes(g)))
const showForm = computed(() => adding.value || !live.value.length)
const cap = computed(() => run.value?.plan?.cap.total)
const definition = ref<FlowDefinition>()
/** 会自动做的写入步骤；只在退回时、结束时才做的写明。 */
const does = computed(() => (run.value?.plan?.asks ?? []).filter((a) => a.risk !== 'read').map((a) => {
  const step = [lt(a.label), a.target].filter(Boolean).join(' · ')
  const only = (['undo', 'always'] as const).find((g) => definition.value?.[g].some((s) => s.id === a.stepId))
  return only ? t(`flow.card.only.${only}`, { step }) : step
}))
const title = computed(() => (run.value ? t(`flow.grant.title.${run.value.kind}`, { name: run.value.product.name }) : t('flow.grant.loading')))

// 应用能请云鸢弹出这个框：出来后半秒内点「允许」无效，免得它趁用户正要点那个位置时弹出来。
const armed = ref(false)
let timer: ReturnType<typeof setTimeout> | undefined
let gone = false
onBeforeUnmount(() => { gone = true; clearTimeout(timer) })
async function load() {
  failed.value = false
  try {
    const got = await flowsApi.run(props.runId, true)
    const [list, flow] = await Promise.all([flowsApi.grants(got.flowId), flowsApi.flow(got.flowId, got.plan?.version ?? 0)])
    if (gone) return
    // 0.54.1 → 0.54.*；写法不是这样的，只填这一个版本。
    form.versions = got.versionLabel.replace(/^(\d+\.\d+)\..+$/, '$1.*')
    form.cap = got.plan ? String(got.plan.cap.total.amountMinor / 100) : ''
    grants.value = list.grants
    definition.value = flow.current.definition
    run.value = got
    timer = setTimeout(() => { armed.value = true }, 500)
  } catch {
    failed.value = true
  }
}
onMounted(load)

async function mark(fields: Field[]) {
  bad.value = fields
  await nextTick()
  inputs.value.find((el) => el.name === fields[0])?.focus()
}
const clear = (f: Field) => { bad.value = bad.value.filter((x) => x !== f) }

async function allow() {
  if (busy.value || !armed.value || !run.value || !cap.value) return
  const n = { maxRuns: Number(form.maxRuns), cap: Math.round(Number(form.cap) * 100), days: Number(form.days) }
  const wrong = FIELDS.filter((f) => !form[f].trim() || (f !== 'versions' && !Number.isSafeInteger(n[f])))
  if (wrong.length) return void mark(wrong)
  busy.value = true
  try {
    const made = await flowsApi.grant({ runId: props.runId, versions: form.versions.trim(), maxRuns: n.maxRuns, cap: { amountMinor: n.cap, currency: cap.value.currency }, days: n.days })
    grants.value = [made, ...grants.value]
    adding.value = false
    bad.value = []
    emit('changed')
    toast(t('flow.grant.added'))
  } catch (e) {
    if (isOpPwCancelled(e)) return
    const detail = e instanceof FlowApiError ? e.detail : {}
    const fields = FIELDS.filter((f) => detail.problems?.some((p) => p.field === f))
    if (fields.length) void mark(fields)
    else if (e instanceof FlowApiError && e.code === 'flow_grant_unavailable' && detail.reason) toastError(t(`flow.grant.no.${detail.reason}` as MessageKey, { name: detail.serviceName ?? '' }))
    else toastError(flowErrorText(e))
  } finally {
    busy.value = false
  }
}
async function revoke(g: FlowGrant) {
  if (busy.value) return
  busy.value = true
  try {
    const now = await flowsApi.revoke(g.grantId)
    grants.value = grants.value.map((x) => (x.grantId === now.grantId ? now : x))
    emit('changed')
    toast(t('flow.grant.removed'))
  } catch (e) {
    toastError(flowErrorText(e))
  } finally {
    busy.value = false
  }
}
const currency = (code = '') => ({ CNY: '¥', USD: '$' })[code] ?? code
const facts = (g: FlowGrant) => [t('flow.grant.used', { used: g.usedRuns, max: g.maxRuns }), ...(g.cap.amountMinor ? [t('flow.grant.each', { amount: opsMoney(g.cap) })] : []), t('flow.grant.until', { time: botAt(g.expiresAt, locale.value) })].join(' · ')
</script>

<template>
  <GuardedDialog :title="title" data-testid="flow-grant-dialog" @close="!busy && emit('close')">
    <div v-if="!run" class="fg-wait">
      <template v-if="failed">{{ t('flow.grant.failed') }} <button type="button" class="wb-btn" data-testid="flow-grant-reload" @click="load">{{ t('approval.retry') }}</button></template>
      <template v-else>{{ t('flow.grant.loading') }}</template>
    </div>
    <template v-else>
      <ul v-if="live.length" class="fg-list">
        <li v-for="g in live" :key="g.grantId" :data-state="g.state" data-testid="flow-grant-row">
          <span class="fg-what"><b>{{ g.versions }}</b><i>{{ t(`flow.grant.state.${g.state}`) }}</i><small>{{ facts(g) }}</small></span>
          <button type="button" class="wb-btn" :disabled="busy" data-testid="flow-grant-off" @click="revoke(g)">{{ t('flow.grant.off') }}</button>
        </li>
      </ul>
      <form v-if="showForm" class="fg-form" @submit.prevent="allow">
        <div class="fg-does"><b>{{ t('flow.grant.does') }}</b><ul data-testid="flow-grant-does"><li v-for="line in does" :key="line">{{ line }}</li></ul></div>
        <template v-for="f in FIELDS" :key="f">
          <label v-if="f !== 'cap' || cap?.amountMinor" class="fg-field" :data-field="f">
            <span>{{ t(`flow.grant.${f}`, { currency: currency(cap?.currency) }) }}</span>
            <input
              ref="inputs" v-model="form[f]" :name="f" :inputmode="f === 'versions' ? 'text' : f === 'cap' ? 'decimal' : 'numeric'" autocomplete="off" spellcheck="false" maxlength="64"
              :aria-invalid="bad.includes(f)" :aria-describedby="bad.includes(f) ? `fg-bad-${f}` : undefined" @input="clear(f)"
            />
            <span v-if="bad.includes(f)" :id="`fg-bad-${f}`" class="fg-bad" role="alert">{{ t(`flow.grant.bad.${f}`) }}</span>
          </label>
        </template>
      </form>
      <template v-if="past.length">
        <button type="button" class="fg-past" :aria-expanded="pastOpen" data-testid="flow-grant-past" @click="pastOpen = !pastOpen">{{ t('flow.grant.past', { n: past.length }) }}</button>
        <ul v-if="pastOpen" class="fg-list is-past">
          <li v-for="g in past" :key="g.grantId" :data-state="g.state" data-testid="flow-grant-row"><span class="fg-what"><b>{{ g.versions }}</b><i>{{ t(`flow.grant.state.${g.state}`) }}</i><small>{{ facts(g) }}</small></span></li>
        </ul>
      </template>
    </template>
    <template #acts>
      <button type="button" class="wb-btn" :disabled="busy" data-testid="flow-grant-close" @click="emit('close')">{{ t(run && showForm ? 'common.cancel' : 'common.close') }}</button>
      <button v-if="run && showForm" type="button" class="wb-btn primary" :disabled="busy || !armed" data-testid="flow-grant-allow" @click="allow">{{ t('flow.grant.allow') }}</button>
      <button v-else-if="run" type="button" class="wb-btn" data-testid="flow-grant-more" @click="adding = true">{{ t('flow.grant.more') }}</button>
    </template>
  </GuardedDialog>
</template>

<style scoped>
.fg-wait { display: flex; align-items: center; gap: 10px; min-height: 120px; color: var(--ink-2); font-size: 13px; }
.fg-list { display: flex; flex-direction: column; margin: 0 0 14px; padding: 0; list-style: none; }
.fg-list li { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 10px 0; border-bottom: 1px solid var(--line-2); }
.fg-list.is-past { max-height: 220px; margin: 6px 0 0; overflow-y: auto; }
.fg-what { display: flex; flex-wrap: wrap; align-items: baseline; gap: 2px 8px; min-width: 0; color: var(--ink); font-size: 13px; overflow-wrap: anywhere; }
.fg-what i { color: var(--ink-faint); font-size: 12px; font-style: normal; }
[data-state='active'] .fg-what i { color: var(--teal-ink); }
[data-state='changed'] .fg-what i { color: var(--gold-ink); }
.fg-what small { flex-basis: 100%; color: var(--ink-2); font-size: 12px; }
.fg-list .wb-btn { flex: none; }
.fg-form { display: grid; grid-template-columns: 1fr 1fr; gap: 16px; }
.fg-does { grid-column: 1 / -1; color: var(--ink-2); font-size: 13px; line-height: 1.7; }
.fg-does b { color: var(--ink); font-weight: 600; }
.fg-does ul { max-height: 160px; margin: 2px 0 0; padding-left: 18px; overflow-y: auto; }
.fg-field { position: relative; display: flex; flex-direction: column; gap: 5px; min-width: 0; color: var(--ink-2); font-size: 12.5px; }
.fg-field input { box-sizing: border-box; width: 100%; height: 34px; padding: 0 10px; border: 1px solid var(--line); border-radius: 7px; background: var(--paper); color: var(--ink); font: inherit; font-size: 13px; }
.fg-field input:focus-visible { outline: 2px solid var(--azure-soft); }
.fg-field input[aria-invalid='true'] { border-color: var(--vermilion); }
.fg-bad { position: absolute; top: calc(100% + 4px); left: 0; right: 0; z-index: 1; padding: 5px 9px; border: 1px solid var(--vermilion); border-radius: 7px; background: var(--paper-2); color: var(--verm-ink); font-size: 12px; line-height: 1.5; pointer-events: none; }
.fg-past { margin-top: 14px; padding: 0; border: 0; background: none; color: var(--azure-strong); font: inherit; font-size: 12px; cursor: pointer; }
@media (max-width: 680px) { .fg-form { grid-template-columns: 1fr; } }
</style>
