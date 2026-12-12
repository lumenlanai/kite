<script setup lang="ts">
// 新建 / 编辑机器人：一律弹框，不插进页面。弹框定高，只有表单区一处滚动。
// 七段：名字 → 要它做什么 → 什么时候跑 → 在哪跑（含电脑不在线时）→ 它能做什么 → 结果交给 → 花费上限。
import { computed, ref, watch } from 'vue'
import GroupModal from '../groups/GroupModal.vue'
import KSelect from '../ui/KSelect.vue'
import { locale, t, type TParams } from '../../i18n'
import { botZone } from './botTime'
import type { MessageKey } from '../../i18n/messages'
import { mockAgents, mockGroups, mockMachines, mockServices, type BotTrigger, type BotView, type EventKind, type TriggerKind } from './botsMock'

const b = (key: string, p?: TParams) => t(key as MessageKey, p)
const props = defineProps<{ open: boolean; bot: BotView | null }>()
const emit = defineEmits<{ (e: 'close'): void; (e: 'saved', bot: BotView, created: boolean): void }>()

const EVENTS: EventKind[] = ['group_mention', 'session_waiting', 'session_ended', 'review_requested', 'ci_failed', 'session_stalled']
const KINDS: TriggerKind[] = ['daily', 'weekly', 'interval', 'once', 'event']
const blank = (): BotView => ({
  id: `bot_${Math.random().toString(36).slice(2, 8)}`, name: '', brief: '', triggers: [{ kind: 'daily', time: '09:00' }],
  machineId: 'PC-A', machineName: 'PC-A', machineOnline: true, agent: 'claude', model: 'Sonnet', folder: '~/work',
  onMissed: 'catch_up', services: ['kite'], deliver: { decide: false, notify: true },
  costReported: true, perRunUsd: 1, monthlyUsd: 20, monthUsd: 0, perRunMinutes: 30, monthlyRuns: 60, monthRuns: 0,
  state: 'enabled', running: false, waitingConfirms: 0,
})
const form = ref<BotView>(blank())
const deliverGroup = ref(false)
const tryAfter = ref(true)
watch(() => props.open, (open) => {
  if (!open) return
  form.value = props.bot ? JSON.parse(JSON.stringify(props.bot)) : blank()
  deliverGroup.value = !!form.value.deliver.group
})
const creating = computed(() => !props.bot)
const agentCost = computed(() => mockAgents.find((a) => a.value === form.value.agent)?.cost ?? false)
const agentName = computed(() => mockAgents.find((a) => a.value === form.value.agent)?.label ?? form.value.agent)
const agentRow = computed(() => mockAgents.find((a) => a.value === form.value.agent) ?? mockAgents[0])
// 这家能做到什么：一行说完，做不到的如实写（不拦着不让选）
const capLine = computed(() => {
  const r = agentRow.value
  const parts = [b(`automations.cap.files.${r.files}`)]
  if (!r.tools) parts.push(b('automations.cap.tools.none'))
  if (!r.cost) parts.push(b('automations.cap.cost.none'))
  return parts.join(locale.value === 'zh' ? '；' : '. ') + (locale.value === 'zh' ? '。' : '.')
})
const kindOptions = computed(() => KINDS.map((k) => ({ value: k, label: b(`automations.form.kind.${k}`) })))
// 触发方式下拉按最宽的选项定宽，切换选项时不截断、不改变后面输入框的位置（字号 13px，按钮内边距 + 边框 + 箭头共 40px）。
const kindWidth = computed(() => {
  const ctx = document.createElement('canvas').getContext('2d')
  if (!ctx) return '200px'
  ctx.font = `13px ${getComputedStyle(document.body).fontFamily}`
  return `${Math.ceil(Math.max(...kindOptions.value.map((o) => ctx.measureText(o.label).width))) + 42}px`
})
const eventOptions = computed(() => EVENTS.map((e) => ({ value: e, label: b(`automations.trig.ev.${e}`, { scope: e === 'group_mention' ? '…' : b('automations.trig.scope.anySession') }) })))
const scopeOptions = (ev?: EventKind) => (ev === 'group_mention'
  ? mockGroups().map((g) => ({ value: g, label: g }))
  : [{ value: '', label: b('automations.trig.scope.anySession') }, { value: '开箱', label: b('automations.trig.scope.session', { name: '开箱' }) }, { value: '牵线', label: b('automations.trig.scope.session', { name: '牵线' }) }])
const groupOptions = computed(() => mockGroups().map((g) => ({ value: g, label: g })))
const machineOptions = mockMachines.map((m) => ({ value: m.value, label: m.label, sub: m.online ? '' : b('automations.summary.offline', { machine: m.label }) }))
const agentOptions = mockAgents.map((a) => ({ value: a.value, label: a.label }))
const modelOptions = computed(() => (agentRow.value.models ?? ['']).map((m) => ({ value: m, label: m || b('automations.form.modelDefault') })))
watch(() => form.value.agent, () => { if (!modelOptions.value.some((o) => o.value === form.value.model)) form.value.model = modelOptions.value[0].value })

function setKind(i: number, kind: string) {
  const k = kind as TriggerKind
  const next: BotTrigger = k === 'event' ? { kind: k, event: 'session_waiting' } : k === 'interval' ? { kind: k, everyHours: 4 } : k === 'weekly' ? { kind: k, time: '09:00', days: [1] } : k === 'once' ? { kind: k, time: '09:00', date: '2026-12-20' } : { kind: k, time: '09:00' }
  form.value.triggers.splice(i, 1, next)
}
function toggleDay(tr: BotTrigger, d: number) {
  const s = new Set(tr.days ?? [])
  if (s.has(d)) { if (s.size > 1) s.delete(d) } else s.add(d)
  tr.days = [...s].sort()
}
function toggleService(v: string) {
  const s = new Set(form.value.services)
  if (s.has(v)) s.delete(v); else s.add(v)
  form.value.services = [...s]
}
const valid = computed(() => form.value.name.trim() && form.value.brief.trim() && form.value.triggers.length && (deliverGroup.value ? !!form.value.deliver.group : true) && (deliverGroup.value || form.value.deliver.decide || form.value.deliver.notify))
function save() {
  if (!valid.value) return
  const m = mockMachines.find((x) => x.value === form.value.machineId)
  const out: BotView = { ...form.value, machineName: m?.label ?? form.value.machineId, machineOnline: m?.online ?? true, costReported: agentCost.value, deliver: { ...form.value.deliver, group: deliverGroup.value ? form.value.deliver.group : undefined } }
  if (creating.value && tryAfter.value) { out.running = true; out.lastRun = { state: 'running', at: new Date().toISOString() } }
  if (creating.value && out.triggers.some((x) => x.kind !== 'event')) out.nextRunAt = new Date(Date.now() + 3600_000 * 15).toISOString()
  emit('saved', out, creating.value)
}
</script>

<template>
  <GroupModal :open="open" :title="creating ? b('automations.form.newTitle') : b('automations.form.editTitle', { name: bot?.name ?? '' })" wide tall @close="emit('close')">
    <div class="bf" data-testid="bot-form">
      <label class="bf-field">
        <span class="bf-label">{{ b('automations.form.name') }}</span>
        <input v-model="form.name" class="bf-input" maxlength="40" :placeholder="b('automations.form.namePh')" data-testid="bot-form-name" />
      </label>
      <label class="bf-field">
        <span class="bf-label">{{ b('automations.form.brief') }}</span>
        <textarea v-model="form.brief" class="bf-input bf-text" rows="3" maxlength="4000" :placeholder="b('automations.form.briefPh')" data-testid="bot-form-brief"></textarea>
        <span class="bf-hint">{{ b('automations.form.briefHint') }}</span>
      </label>

      <section class="bf-sec">
        <p class="bf-label">{{ b('automations.form.when') }}</p>
        <div v-for="(tr, i) in form.triggers" :key="i" class="bf-trig" :data-testid="`bot-form-trigger-${i}`">
          <KSelect :model-value="tr.kind" :options="kindOptions" variant="field" :label="b('automations.form.when')" class="bf-kind" :style="{ width: kindWidth }" @update:model-value="(v) => setKind(i, String(v))" />
          <template v-if="tr.kind === 'daily' || tr.kind === 'weekly' || tr.kind === 'once'">
            <input v-if="tr.kind === 'once'" v-model="tr.date" type="date" class="bf-input bf-small" :aria-label="b('automations.form.date')" />
            <input v-model="tr.time" type="time" class="bf-input bf-small" :aria-label="b('automations.form.at')" />
          </template>
          <label v-else-if="tr.kind === 'interval'" class="bf-inline">{{ b('automations.form.everyHours') }}<input v-model.number="tr.everyHours" type="number" min="1" max="168" class="bf-input bf-num" /></label>
          <template v-else>
            <KSelect :model-value="tr.event ?? ''" :options="eventOptions" variant="field" :label="b('automations.form.event')" class="bf-ev" @update:model-value="(v) => (tr.event = String(v) as EventKind)" />
            <KSelect :model-value="tr.scope ?? ''" :options="scopeOptions(tr.event)" variant="field" :label="b('automations.form.eventScope')" class="bf-scope" @update:model-value="(v) => (tr.scope = String(v))" />
          </template>
          <button v-if="form.triggers.length > 1" type="button" class="bf-link" @click="form.triggers.splice(i, 1)">{{ b('automations.form.removeTrigger') }}</button>
          <div v-if="tr.kind === 'weekly'" class="bf-days">
            <button v-for="d in 7" :key="d" type="button" class="bf-day" :class="{ on: tr.days?.includes(d) }" :aria-pressed="tr.days?.includes(d)" @click="toggleDay(tr, d)">{{ b(`automations.weekday.${d}`) }}</button>
          </div>
        </div>
        <div class="bf-row">
          <button type="button" class="bf-link" data-testid="bot-form-add-trigger" @click="form.triggers.push({ kind: 'daily', time: '09:00' })">+ {{ b('automations.form.addTrigger') }}</button>
          <span class="bf-hint">{{ b('automations.form.tz', botZone(locale)) }}</span>
        </div>
      </section>

      <section class="bf-sec">
        <p class="bf-label">{{ b('automations.form.where') }}</p>
        <div class="bf-grid">
          <label class="bf-field"><span class="bf-sub">{{ b('automations.form.machine') }}</span><KSelect v-model="form.machineId" :options="machineOptions" variant="field" :label="b('automations.form.machine')" /></label>
          <label class="bf-field"><span class="bf-sub">{{ b('automations.form.agent') }}</span><KSelect v-model="form.agent" :options="agentOptions" variant="field" :label="b('automations.form.agent')" /></label>
          <label class="bf-field"><span class="bf-sub">{{ b('automations.form.model') }}</span><KSelect v-model="form.model" :options="modelOptions" variant="field" :disabled="!agentRow.models" :label="b('automations.form.model')" /></label>
          <label class="bf-field"><span class="bf-sub">{{ b('automations.form.folder') }}</span><input v-model="form.folder" class="bf-input" /></label>
        </div>
        <span class="bf-hint" data-testid="bot-form-cap">{{ capLine }}</span>
        <div class="bf-radio" role="radiogroup" :aria-label="b('automations.form.offline')">
          <span class="bf-sub">{{ b('automations.form.offline') }}</span>
          <label><input v-model="form.onMissed" type="radio" value="skip" /> {{ b('automations.form.offline.skip') }}</label>
          <label><input v-model="form.onMissed" type="radio" value="catch_up" /> {{ b('automations.form.offline.catchUp') }}</label>
        </div>
        <span class="bf-hint">{{ b('automations.form.offlineHint') }}</span>
      </section>

      <section class="bf-sec">
        <p class="bf-label">{{ b('automations.form.can') }}</p>
        <ul class="bf-rules">
          <li><span class="wb-ico" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></span>{{ b('automations.form.can.read') }}</li>
          <li><span class="wb-ico" style="--src: url(/icons/wb/decide.svg)" aria-hidden="true"></span>{{ b('automations.form.can.write') }}</li>
          <li><span class="wb-ico" style="--src: url(/icons/wb/eye.svg)" aria-hidden="true"></span>{{ b(`automations.cap.files.${agentRow.files}`) }}</li>
        </ul>
        <span class="bf-sub">{{ b('automations.form.services') }}</span>
        <div class="bf-checks">
          <label v-for="s in mockServices()" :key="s.value" :class="{ fixed: s.fixed }">
            <input type="checkbox" :checked="agentRow.tools && (s.fixed || form.services.includes(s.value))" :disabled="s.fixed || !agentRow.tools" @change="toggleService(s.value)" />
            {{ s.label }}<small v-if="s.fixed && agentRow.tools">{{ b('automations.form.serviceFixed') }}</small>
          </label>
        </div>
        <span class="bf-hint">{{ agentRow.tools ? b('automations.form.servicesHint') : b('automations.form.servicesOff') }}</span>
      </section>

      <section class="bf-sec">
        <p class="bf-label">{{ b('automations.form.deliver') }}</p>
        <div class="bf-checks">
          <label class="bf-with"><input v-model="deliverGroup" type="checkbox" data-testid="bot-form-deliver-group" /> {{ b('automations.form.deliver.group') }}
            <KSelect v-model="form.deliver.group" :options="groupOptions" variant="field" :disabled="!deliverGroup" :label="b('automations.form.deliver.group')" class="bf-group" />
          </label>
          <label><input v-model="form.deliver.decide" type="checkbox" /> {{ b('automations.form.deliver.decide') }}</label>
          <label><input v-model="form.deliver.notify" type="checkbox" /> {{ b('automations.form.deliver.notify') }}</label>
        </div>
        <span class="bf-hint">{{ b('automations.form.deliverHint') }}</span>
      </section>

      <section class="bf-sec">
        <p class="bf-label">{{ b('automations.form.limit') }}</p>
        <div v-if="agentCost" class="bf-grid bf-grid2">
          <label class="bf-field"><span class="bf-sub">{{ b('automations.form.perRun') }}</span><span class="bf-money">$<input v-model.number="form.perRunUsd" type="number" min="0.05" step="0.05" class="bf-input bf-num" /></span></label>
          <label class="bf-field"><span class="bf-sub">{{ b('automations.form.monthly') }}</span><span class="bf-money">$<input v-model.number="form.monthlyUsd" type="number" min="1" step="1" class="bf-input bf-num" /></span></label>
        </div>
        <template v-else>
          <span class="bf-hint">{{ b('automations.form.limitNoCost', { agent: agentName }) }}</span>
          <div class="bf-grid bf-grid2">
            <label class="bf-field"><span class="bf-sub">{{ b('automations.form.perRunMinutes') }}</span><input v-model.number="form.perRunMinutes" type="number" min="1" max="120" class="bf-input bf-num" /></label>
            <label class="bf-field"><span class="bf-sub">{{ b('automations.form.monthlyRuns') }}</span><input v-model.number="form.monthlyRuns" type="number" min="1" max="2000" class="bf-input bf-num" /></label>
          </div>
        </template>
        <span class="bf-hint">{{ b('automations.form.limitHint') }}</span>
      </section>
    </div>
    <template #actions>
      <label v-if="creating" class="bf-try"><input v-model="tryAfter" type="checkbox" /> {{ b('automations.form.tryAfter') }}</label>
      <button type="button" class="wb-btn" @click="emit('close')">{{ b('automations.form.cancel') }}</button>
      <button type="button" class="wb-btn primary" :disabled="!valid" data-testid="bot-form-save" @click="save">{{ creating ? b('automations.form.create') : b('automations.form.save') }}</button>
    </template>
  </GroupModal>
</template>

<style scoped>
.bf { flex: 1 1 auto; min-height: 0; overflow-y: auto; display: flex; flex-direction: column; gap: 14px; padding: 4px 2px 8px; }
.bf-field { display: flex; flex-direction: column; gap: 5px; min-width: 0; }
.bf-label { margin: 0; font-size: 13px; font-weight: 600; color: var(--ink); }
.bf-sub { font-size: 12px; color: var(--ink-2); }
.bf-hint { font-size: 12px; color: var(--ink-2); line-break: strict; text-wrap: pretty; }
.bf-input { box-sizing: border-box; width: 100%; padding: 7px 10px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); color: var(--ink); font: inherit; font-size: 13px; }
.bf-input:focus { outline: 2px solid var(--azure); outline-offset: -1px; }
.bf-text { resize: vertical; min-height: 64px; line-height: 1.55; }
.bf-small { width: auto; }
.bf-num { width: 90px; }
.bf-sec { display: flex; flex-direction: column; gap: 7px; padding-top: 12px; border-top: 1px solid var(--line-2); }
.bf-trig { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
.bf-kind { flex: none; }
.bf-ev { flex: 1 1 220px; min-width: 0; }
.bf-scope { width: 170px; }
.bf-inline { display: inline-flex; align-items: center; gap: 6px; font-size: 12.5px; color: var(--ink-2); }
.bf-days { display: flex; gap: 4px; flex-basis: 100%; }
.bf-day { min-width: 40px; padding: 3px 8px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper); color: var(--ink-2); font: inherit; font-size: 12px; cursor: pointer; }
.bf-day.on { border-color: var(--azure); background: var(--azure-wash); color: var(--ink); }
.bf-row { display: flex; align-items: center; justify-content: space-between; gap: 8px; flex-wrap: wrap; }
.bf-link { border: 0; background: none; padding: 2px 4px; color: var(--ink-2); font: inherit; font-size: 12.5px; cursor: pointer; border-radius: 6px; }
.bf-link:hover { background: var(--paper-3); color: var(--ink); }
.bf-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 10px; }
.bf-grid2 { grid-template-columns: repeat(2, minmax(0, 200px)); }
.bf-radio { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 16px; font-size: 13px; }
.bf-radio .bf-sub { flex-basis: 100%; }
.bf-rules { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 5px; font-size: 13px; color: var(--ink); }
.bf-rules li { display: flex; align-items: flex-start; gap: 8px; line-height: 1.5; }
.bf-rules .wb-ico { margin-top: 3px; color: var(--ink-2); }
.bf-checks { display: flex; flex-direction: column; gap: 6px; font-size: 13px; }
.bf-checks label { display: flex; align-items: center; gap: 7px; }
.bf-checks small { margin-left: 6px; color: var(--ink-2); font-size: 11.5px; }
.bf-with .bf-group { width: 200px; margin-left: 6px; }
.bf-money { display: inline-flex; align-items: center; gap: 4px; color: var(--ink-2); }
.bf-try { margin-right: auto; display: inline-flex; align-items: center; gap: 6px; font-size: 12.5px; color: var(--ink-2); }
@media (max-width: 560px) { .bf-grid, .bf-grid2 { grid-template-columns: minmax(0, 1fr); } .bf-kind, .bf-scope { width: 100%; } }
</style>
