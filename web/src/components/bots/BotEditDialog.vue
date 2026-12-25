<script setup lang="ts">
// 新建 / 编辑自动化：一律弹框，不插进页面。弹框定高，只有表单区一处滚动。
// 七段：名字 → 要它做什么 → 什么时候跑 → 在哪跑（含电脑不在线时）→ 它能做什么 → 结果交给 → 花费上限。
// 电脑与智能体取实时机群（本人拥有、未停用的电脑；智能体按各家上报的自动化能力）；模型、服务、群来自 /v1/bots/options。能力行、模型下拉、「能用的服务」按所选智能体的能力写。
import { computed, ref, watch } from 'vue'
import GroupModal from '../groups/GroupModal.vue'
import KSelect from '../ui/KSelect.vue'
import { toastError } from '../../composables/useToast'
import { locale, t } from '../../i18n'
import { botErrorText, type BotInput, type BotOptionAgent, type BotOptionMachine } from '../../api/bots'
import { agentDisplayOf } from '../../util/agentDisplay'
import { useBotsStore } from '../../stores/bots'
import { useFleetStore } from '../../stores/fleet'
import { useModelLabels } from '../../composables/useModelLabels'
import { modelDisplayName } from '../../util/modelLabel'
import { SESSION_PURPOSE_AUTOMATION, type BotEventName, type BotFiles, type BotNotifyWhen, type BotTrigger, type BotTriggerKind, type BotView } from '../../wire/events'
import { botTimeZone, botZone, zoneText } from './botTime'
import AnchoredPopover from '../AnchoredPopover.vue'
import TimeZoneDialog from '../TimeZoneDialog.vue'
import { clientTimeZone } from '../../util/timezone'
import { b } from './botText'

const props = defineProps<{ open: boolean; bot: BotView | null }>()
const emit = defineEmits<{ (e: 'close'): void; (e: 'saved', bot: BotView, created: boolean): void }>()
const st = useBotsStore()
const fleet = useFleetStore()

const KINDS: TriggerKind[] = ['daily', 'weekly', 'interval', 'once', 'event']
type TriggerKind = BotTriggerKind
/** 表单里的一条触发：各种触发的输入框共用这一份，保存时再折成接口的形状。 */
interface FTrigger { kind: TriggerKind; time: string; days: number[]; hours: number; date: string; event: BotEventName; scope: string }
const tomorrow = () => new Date(Date.now() + 86400_000).toISOString().slice(0, 10)
const blankTrigger = (kind: TriggerKind = 'daily'): FTrigger => ({ kind, time: '09:00', days: [1], hours: 4, date: tomorrow(), event: 'session_waiting', scope: '' })
function fromWire(x: BotTrigger): FTrigger {
  return { ...blankTrigger(x.kind), time: x.time ?? '09:00', days: x.weekdays ?? [1], hours: Math.max(1, Math.round((x.everyMinutes ?? 240) / 60)), date: (x.at ?? '').slice(0, 10) || tomorrow(), event: x.event ?? 'session_waiting', scope: x.groupId ?? x.taskId ?? '' }
}
function toWire(x: FTrigger): BotTrigger {
  switch (x.kind) {
    case 'daily': return { kind: 'daily', time: x.time }
    case 'weekly': return { kind: 'weekly', time: x.time, weekdays: x.days }
    case 'interval': return { kind: 'interval', everyMinutes: Math.min(24, Math.max(1, x.hours)) * 60 }
    case 'once': return { kind: 'once', at: `${x.date}T${x.time}` }
    default: return x.event === 'group_mention' ? { kind: 'event', event: x.event, groupId: x.scope } : { kind: 'event', event: x.event, ...(x.scope ? { taskId: x.scope } : {}) }
  }
}

interface Form {
  name: string; brief: string; triggers: FTrigger[]; machineId: string; agent: string; model: string; workdir: string; offline: 'skip' | 'catch_up'
  services: string[]; files: BotFiles | ''; deliverGroup: boolean; groupId: string; decide: boolean; notify: BotNotifyWhen
  runUsd: number; monthUsd: number; runMinutes: number; monthRuns: number
}
/** 电脑与智能体取实时机群：选项读失败、电脑上下线之后下拉都不会停在旧的；模型按「电脑 + 智能体」从选项里查，查不到就是空。 */
const machines = computed<BotOptionMachine[]>(() => fleet.machines
  .filter((m) => m.owned !== false && !m.retired)
  .map((m) => ({
    machineId: m.id,
    name: m.displayName || m.hostname || m.id,
    online: m.online,
    agents: m.agents.filter((a) => a.caps?.automation || a.caps?.automationWrite).map((a): BotOptionAgent => ({
      agent: a.name,
      label: agentDisplayOf(a.name) ?? (a.vendor ? agentDisplayOf(a.vendor) : undefined) ?? a.name,
      models: st.options?.machines.find((x) => x.machineId === m.id)?.agents.find((x) => x.agent === a.name)?.models ?? [],
      cap: a.caps?.automation,
      write: a.caps?.automationWrite,
    })),
  })))
const usable = (a: BotOptionAgent) => !!a.cap || !!a.write?.cap
/** 默认选第一家两档都能用的，没有再退到只能选「可以改」的。 */
const firstAgent = (m?: BotOptionMachine) => m?.agents.find((a) => a.cap) ?? m?.agents.find(usable)
function blank(): Form {
  const m = machines.value.find((x) => x.online) ?? machines.value[0]
  const a = firstAgent(m)
  return {
    name: '', brief: '', triggers: [blankTrigger()], machineId: m?.machineId ?? '', agent: a?.agent ?? '', model: (a?.cap ?? a?.write?.cap)?.model ? (a?.models[0] ?? '') : '', workdir: '~', offline: 'catch_up',
    services: [], files: a && !a.cap ? '' : 'readOnly', deliverGroup: false, groupId: st.options?.groups[0]?.groupId ?? '', decide: false, notify: 'always', runUsd: 1, monthUsd: 20, runMinutes: 30, monthRuns: 60,
  }
}
function fromBot(x: BotView): Form {
  return {
    name: x.name, brief: x.brief, triggers: x.triggers.map(fromWire), machineId: x.machineId, agent: x.agent, model: x.model ?? '', workdir: x.workdir, offline: x.offline, services: [...x.services], files: x.files ?? 'readOnly',
    deliverGroup: !!x.deliver.groupId, groupId: x.deliver.groupId ?? st.options?.groups[0]?.groupId ?? '', decide: x.deliver.decide, notify: x.deliver.notifyWhen ?? (x.deliver.notify ? 'always' : 'never'),
    runUsd: x.limits.runUsdMicros / 1e6 || 1, monthUsd: x.limits.monthUsdMicros / 1e6 || 20, runMinutes: x.limits.runMinutes || 30, monthRuns: x.limits.monthRuns || 60,
  }
}
const form = ref<Form>(blank())
const tryAfter = ref(true)
const saving = ref(false)
watch(() => props.open, (open) => {
  if (!open) return
  form.value = props.bot ? fromBot(props.bot) : blank()
  saving.value = false
}, { immediate: true })
const creating = computed(() => !props.bot)

// 时区：服务端说得出「设过没有」才给「更改」。这台设备的时区和账号的不一样时弹一次气泡；
// 选了「保持不变」，同一设备上同一组时区不再弹，只留「更改」旁的小点。
const KEPT_KEY = 'kite.timezoneKept'
const here = clientTimeZone()
const canChangeZone = computed(() => st.options?.timezoneSet !== undefined)
const zoneDiffers = computed(() => canChangeZone.value && !!botTimeZone.value && here !== clientTimeZone(botTimeZone.value))
const zonePair = computed(() => `${here}|${botTimeZone.value}`)
function keptPairs(): string[] {
  try {
    const v: unknown = JSON.parse(localStorage.getItem(KEPT_KEY) ?? '[]')
    return Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : []
  } catch {
    return []
  }
}
const zoneBtn = ref<HTMLElement | null>(null)
const zoneTip = ref(false)
const zoneOpen = ref(false)
const zonePick = ref('')
const zoneDiffText = computed(() => t('timezone.differs', { zone: zoneText(here) }))
function keepZone() {
  zoneTip.value = false
  try {
    localStorage.setItem(KEPT_KEY, JSON.stringify([...keptPairs().filter((x) => x !== zonePair.value), zonePair.value].slice(-20)))
  } catch {
    // 存不下就下次再提示
  }
}
function changeZone(pick = '') {
  zoneTip.value = false
  zonePick.value = pick
  zoneOpen.value = true
}
watch([() => props.open, zoneDiffers, zonePair], ([open, differs, pair]) => {
  if (!open) zoneOpen.value = false
  zoneTip.value = open && differs && !zoneOpen.value && !keptPairs().includes(pair)
}, { immediate: true, flush: 'post' })
// 选项读不到（且手上没有旧的）、机群里也列不出电脑：电脑、智能体两个下拉换成一句说明和「重试」；重试读到之后，新建表单补上默认的电脑与智能体。
const optionsBroken = computed(() => st.optionsFailed && !st.options && !machines.value.length)
watch(() => st.options, () => {
  if (!props.open || props.bot || form.value.machineId) return
  const d = blank()
  Object.assign(form.value, { machineId: d.machineId, agent: d.agent, model: d.model, files: d.files, groupId: form.value.groupId || d.groupId })
})

const machine = computed(() => machines.value.find((m) => m.machineId === form.value.machineId))
const agentRow = computed<BotOptionAgent | undefined>(() => machine.value?.agents.find((a) => a.agent === form.value.agent) ?? firstAgent(machine.value))
const cap = computed(() => (form.value.files === 'write' ? agentRow.value?.write?.cap : undefined) ?? agentRow.value?.cap ?? agentRow.value?.write?.cap)
const agentCost = computed(() => cap.value?.cost ?? false)
const agentName = computed(() => agentRow.value?.label ?? form.value.agent)
// 换电脑后这台上没有原来的智能体：改选这台上的第一家；换智能体后模型不在新清单里：改选新清单第一项。
watch(() => form.value.machineId, () => { if (machine.value && !machine.value.agents.some((a) => a.agent === form.value.agent)) form.value.agent = firstAgent(machine.value)?.agent ?? '' })
const canView = computed(() => !agentRow.value || !!agentRow.value.cap)
const canWrite = computed(() => !!agentRow.value?.write?.cap)
/** 某一档不能选的原因：码由服务端给，认不得的用通用说法。 */
function filesReason(code?: string): string {
  const key = `automations.form.files.reason.${code ?? ''}`
  const text = b(key)
  return code && text !== key ? text : b('automations.form.files.reason.other')
}
const filesWhy = computed(() => {
  const a = agentRow.value
  if (!a) return ''
  if (!a.write) return b('automations.form.files.outdated', { machine: machine.value?.name ?? '' })
  if (!usable(a)) return b('automations.form.files.unusable')
  if (!a.write.cap) return filesReason(a.write.reason)
  return a.cap ? '' : filesReason(a.write.readOnlyReason)
})
const warn = computed(() => form.value.files === 'write' && canWrite.value)
// 用户换了电脑或智能体，原来选的那一档用不了：退回只看不改；只能「可以改」的不替用户选。刚打开时原样显示，不动已存的选择。
watch([form, () => form.value.machineId, () => form.value.agent], ([f], [old]) => {
  if (f !== old) return
  if (f.files === 'write' ? !canWrite.value : !canView.value || !f.files) f.files = canView.value ? 'readOnly' : ''
})
const { labelsFor } = useModelLabels()
// 下拉里写显示名（这台电脑上报的名字表优先），取值仍是各家的原值，提交的就是它。
const modelOptions = computed(() => {
  const labels = labelsFor(form.value.machineId, agentRow.value?.agent)
  return (cap.value?.model ? agentRow.value?.models ?? [] : ['']).map((m) => ({ value: m, label: m ? modelDisplayName(m, labels) : b('automations.form.modelDefault') }))
})
watch(() => form.value.agent, () => { if (!modelOptions.value.some((o) => o.value === form.value.model)) form.value.model = modelOptions.value[0]?.value ?? '' })
// 这家能做到什么：一行说完，做不到的如实写（不拦着不让选）
const capLine = computed(() => {
  const c = cap.value
  if (!c) return ''
  const parts: string[] = []
  if (!c.tools) parts.push(b('automations.cap.tools.none'))
  if (!c.cost) parts.push(b('automations.cap.cost.none'))
  if (!parts.length) return ''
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
const eventOptions = computed(() => (st.options?.events ?? []).map((e) => ({ value: e, label: b(`automations.trig.ev.${e}`, { scope: e === 'group_mention' ? '…' : b('automations.trig.scope.anySession') }) })))
const scopeOptions = (ev: BotEventName) => (ev === 'group_mention'
  ? (st.options?.groups ?? []).map((g) => ({ value: g.groupId, label: g.name }))
  : [{ value: '', label: b('automations.trig.scope.anySession') }, ...fleet.sessions.filter((s) => s.purpose !== SESSION_PURPOSE_AUTOMATION).map((s) => ({ value: s.id, label: b('automations.trig.scope.session', { name: s.title || s.id }) }))])
const groupOptions = computed(() => (st.options?.groups ?? []).map((g) => ({ value: g.groupId, label: g.name })))
const machineOptions = computed(() => machines.value.map((m) => ({ value: m.machineId, label: m.name, sub: m.online ? '' : b('automations.summary.offline', { machine: m.name }) })))
const agentOptions = computed(() => (machine.value?.agents ?? []).map((a) => ({ value: a.agent, label: a.label, ...(usable(a) ? {} : { disabled: true, hint: b('automations.form.files.unusable'), sub: b('automations.form.files.unusable') }) })))
const notifyOptions = computed(() => (['always', 'issues', 'never'] as const).map((v) => ({ value: v, label: b(`automations.form.notify.${v}`) })))
// 云鸢自己恒可用（服务端清单里不列），排在最前、不可取消；其余是账号里接入的外部服务。
const services = computed(() => [{ id: 'kite', name: b('automations.form.serviceKite'), fixed: true }, ...(st.options?.services ?? []).map((x) => ({ ...x, fixed: false }))])

function setKind(i: number, kind: string) {
  const k = kind as TriggerKind
  form.value.triggers.splice(i, 1, { ...blankTrigger(k), event: k === 'event' ? ((st.options?.events ?? [])[0] ?? 'session_waiting') : 'session_waiting' })
}
function setEvent(tr: FTrigger, ev: string) {
  tr.event = ev as BotEventName
  tr.scope = ev === 'group_mention' ? (st.options?.groups[0]?.groupId ?? '') : ''
}
function toggleDay(tr: FTrigger, d: number) {
  const s = new Set(tr.days)
  if (s.has(d)) { if (s.size > 1) s.delete(d) } else s.add(d)
  tr.days = [...s].sort()
}
function toggleService(v: string) {
  const s = new Set(form.value.services)
  if (s.has(v)) s.delete(v); else s.add(v)
  form.value.services = [...s]
}
const valid = computed(() => {
  const f = form.value
  const triggersOk = f.triggers.length > 0 && f.triggers.every((x) => x.kind !== 'event' || x.event !== 'group_mention' || !!x.scope)
  return !!(f.name.trim() && f.brief.trim() && f.machineId && f.agent && f.files && f.workdir.trim() && triggersOk && (f.deliverGroup ? !!f.groupId : true))
})
/** 提交的字段：报花费的家按金额封顶（次数不限），不报花费的家按时长与次数封顶（金额记 0）。 */
function payload(): BotInput {
  const f = form.value
  // 旧任务没选过何时通知：没改就不带这一项，保持原来的行为；别的去向都去掉时要写明是「不通知结果」。
  const was = props.bot?.deliver
  const keepWhen = !!was && !was.notifyWhen && f.notify === (was.notify ? 'always' : 'never') && (was.notify || f.deliverGroup || f.decide)
  const fixed = new Set(services.value.filter((s) => s.fixed).map((s) => s.id))
  return {
    name: f.name.trim(), brief: f.brief.trim(), triggers: f.triggers.map(toWire), machineId: f.machineId, agent: f.agent, model: cap.value?.model && f.model ? f.model : undefined,
    ...(props.bot?.effort ? { effort: props.bot.effort } : {}), workdir: f.workdir.trim(), offline: f.offline,
    services: cap.value?.tools ? f.services.filter((x) => !fixed.has(x)) : [],
    files: f.files || 'readOnly',
    deliver: { groupId: f.deliverGroup ? f.groupId : undefined, decide: f.decide, notify: f.notify !== 'never', ...(keepWhen ? {} : { notifyWhen: f.notify }) },
    limits: agentCost.value
      ? { runUsdMicros: Math.round(f.runUsd * 1e6), monthUsdMicros: Math.round(f.monthUsd * 1e6), runMinutes: f.runMinutes, monthRuns: 0 }
      : { runUsdMicros: 0, monthUsdMicros: 0, runMinutes: f.runMinutes, monthRuns: f.monthRuns },
  }
}
async function save() {
  if (!valid.value || saving.value) return
  saving.value = true
  try {
    const out = props.bot ? await st.update(props.bot.botId, payload(), props.bot.rev) : await st.create(payload(), tryAfter.value)
    emit('saved', out, creating.value)
  } catch (e) {
    toastError(botErrorText(e, { name: form.value.name }))
  } finally {
    saving.value = false
  }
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
          <label v-else-if="tr.kind === 'interval'" class="bf-inline">{{ b('automations.form.everyHours') }}<input v-model.number="tr.hours" type="number" min="1" max="24" class="bf-input bf-num" /></label>
          <template v-else>
            <KSelect :model-value="tr.event" :options="eventOptions" variant="field" :label="b('automations.form.event')" class="bf-ev" @update:model-value="(v) => setEvent(tr, String(v))" />
            <KSelect :model-value="tr.scope" :options="scopeOptions(tr.event)" variant="field" :label="b('automations.form.eventScope')" class="bf-scope" @update:model-value="(v) => (tr.scope = String(v))" />
          </template>
          <button v-if="form.triggers.length > 1" type="button" class="bf-link" @click="form.triggers.splice(i, 1)">{{ b('automations.form.removeTrigger') }}</button>
          <div v-if="tr.kind === 'weekly'" class="bf-days">
            <button v-for="d in 7" :key="d" type="button" class="bf-day" :class="{ on: tr.days.includes(d) }" :aria-pressed="tr.days.includes(d)" @click="toggleDay(tr, d)">{{ b(`automations.weekday.${d}`) }}</button>
          </div>
        </div>
        <div class="bf-row">
          <button type="button" class="bf-link" data-testid="bot-form-add-trigger" @click="form.triggers.push(blankTrigger())">+ {{ b('automations.form.addTrigger') }}</button>
          <span class="bf-hint bf-tz">
            <span>{{ b('automations.form.tz', botZone(locale)) }}</span>
            <button v-if="canChangeZone" ref="zoneBtn" type="button" class="bf-link bf-tzb" :title="zoneDiffers ? zoneDiffText : undefined" :aria-label="zoneDiffers ? `${t('timezone.title')} · ${zoneDiffText}` : t('timezone.title')" data-testid="bot-form-tz-change" @click="changeZone()">
              <i class="bf-tzdot" :class="{ on: zoneDiffers }" aria-hidden="true"></i>{{ t('timezone.change') }}
            </button>
          </span>
        </div>
      </section>

      <section class="bf-sec">
        <p class="bf-label">{{ b('automations.form.where') }}</p>
        <div class="bf-grid">
          <div v-if="optionsBroken" class="bf-broken" role="alert" data-testid="bot-form-options-error">
            <span>{{ b('automations.form.optionsFailed') }}</span>
            <button type="button" class="bf-link" :disabled="st.optionsLoading" data-testid="bot-form-options-retry" @click="st.loadOptions()">{{ b('automations.form.retry') }}</button>
          </div>
          <template v-else>
            <label class="bf-field"><span class="bf-sub">{{ b('automations.form.machine') }}</span><KSelect v-model="form.machineId" :options="machineOptions" variant="field" :label="b('automations.form.machine')" /></label>
            <label class="bf-field"><span class="bf-sub">{{ b('automations.form.agent') }}</span><KSelect v-model="form.agent" :options="agentOptions" variant="field" :label="b('automations.form.agent')" /></label>
          </template>
          <label class="bf-field"><span class="bf-sub">{{ b('automations.form.model') }}</span><KSelect v-model="form.model" :options="modelOptions" variant="field" :disabled="!cap?.model" :label="b('automations.form.model')" /></label>
          <label class="bf-field"><span class="bf-sub">{{ b('automations.form.folder') }}</span><input v-model="form.workdir" class="bf-input" data-testid="bot-form-workdir" /></label>
        </div>
        <span v-if="capLine" class="bf-hint" data-testid="bot-form-cap">{{ capLine }}</span>
        <div class="bf-radio" role="radiogroup" :aria-label="b('automations.form.offline')">
          <span class="bf-sub">{{ b('automations.form.offline') }}</span>
          <label><input v-model="form.offline" type="radio" value="skip" /> {{ b('automations.form.offline.skip') }}</label>
          <label><input v-model="form.offline" type="radio" value="catch_up" /> {{ b('automations.form.offline.catchUp') }}</label>
        </div>
        <span class="bf-hint">{{ b('automations.form.offlineHint') }}</span>
      </section>

      <section class="bf-sec">
        <p class="bf-label">{{ b('automations.form.can') }}</p>
        <ul class="bf-rules">
          <li><span class="wb-ico" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></span>{{ b('automations.form.can.read') }}</li>
          <li><span class="wb-ico" style="--src: url(/icons/wb/decide.svg)" aria-hidden="true"></span>{{ b('automations.form.can.write') }}</li>
        </ul>
        <span class="bf-sub">{{ b('automations.form.files') }}</span>
        <div class="ba-opts" role="radiogroup" :aria-label="b('automations.form.files')">
          <label class="ba-opt" :class="{ on: form.files === 'readOnly', off: !canView }">
            <input v-model="form.files" type="radio" value="readOnly" :disabled="!canView" data-testid="bot-form-files-view" />
            <span>{{ b('automations.form.files.view') }}<small>{{ b('automations.form.files.viewHint') }}</small></span>
          </label>
          <label class="ba-opt" :class="{ on: form.files === 'write', off: !canWrite }">
            <input v-model="form.files" type="radio" value="write" :disabled="!canWrite" data-testid="bot-form-files-write" />
            <span>{{ b('automations.form.files.write') }}<small>{{ b('automations.form.files.writeHint') }}</small></span>
          </label>
        </div>
        <!-- 警告与原因叠在同一格，始终参与排版、只切换可见性：切换选项时下面的内容不动。 -->
        <div class="ba-slot">
          <p class="ba-warn" :class="{ hid: !warn }" :aria-hidden="!warn" data-testid="bot-form-files-warn"><span class="ba-ico" aria-hidden="true"></span><span>{{ b('automations.form.files.risk') }}</span></p>
          <p class="ba-why" :class="{ hid: warn || !filesWhy }" :aria-hidden="warn || !filesWhy" data-testid="bot-form-files-why">{{ filesWhy }}</p>
        </div>
        <span class="bf-sub">{{ b('automations.form.services') }}</span>
        <div class="bf-checks">
          <label v-for="s in services" :key="s.id" :class="{ fixed: s.fixed }">
            <input type="checkbox" :checked="!!cap?.tools && (s.fixed || form.services.includes(s.id))" :disabled="s.fixed || !cap?.tools" data-testid="bot-form-service" @change="toggleService(s.id)" />
            {{ s.name }}<small v-if="s.fixed && cap?.tools">{{ b('automations.form.serviceFixed') }}</small>
          </label>
        </div>
        <span class="bf-hint">{{ cap?.tools ? b('automations.form.servicesHint') : b('automations.form.servicesOff') }}</span>
      </section>

      <section class="bf-sec">
        <p class="bf-label">{{ b('automations.form.deliver') }}</p>
        <div class="bf-checks">
          <label class="bf-with"><input v-model="form.deliverGroup" type="checkbox" data-testid="bot-form-deliver-group" /> {{ b('automations.form.deliver.group') }}
            <KSelect v-model="form.groupId" :options="groupOptions" variant="field" :disabled="!form.deliverGroup" :label="b('automations.form.deliver.group')" class="bf-group" />
          </label>
          <label><input v-model="form.decide" type="checkbox" /> {{ b('automations.form.deliver.decide') }}</label>
          <label class="bf-with">{{ b('automations.form.deliver.notify') }}
            <KSelect v-model="form.notify" :options="notifyOptions" variant="field" :label="b('automations.form.deliver.notify')" class="bf-when" testid="bot-form-notify" />
          </label>
        </div>
        <span class="bf-hint">{{ b('automations.form.deliverHint') }}</span>
      </section>

      <section class="bf-sec">
        <p class="bf-label">{{ b('automations.form.limit') }}</p>
        <div v-if="agentCost" class="bf-grid bf-grid2">
          <label class="bf-field"><span class="bf-sub">{{ b('automations.form.perRun') }}</span><span class="bf-money">$<input v-model.number="form.runUsd" type="number" min="0.05" step="0.05" class="bf-input bf-num" /></span></label>
          <label class="bf-field"><span class="bf-sub">{{ b('automations.form.monthly') }}</span><span class="bf-money">$<input v-model.number="form.monthUsd" type="number" min="1" step="1" class="bf-input bf-num" /></span></label>
        </div>
        <template v-else>
          <span class="bf-hint">{{ b('automations.form.limitNoCost', { agent: agentName }) }}</span>
          <div class="bf-grid bf-grid2">
            <label class="bf-field"><span class="bf-sub">{{ b('automations.form.perRunMinutes') }}</span><input v-model.number="form.runMinutes" type="number" min="5" max="60" class="bf-input bf-num" /></label>
            <label class="bf-field"><span class="bf-sub">{{ b('automations.form.monthlyRuns') }}</span><input v-model.number="form.monthRuns" type="number" min="1" max="2000" class="bf-input bf-num" /></label>
          </div>
        </template>
        <span class="bf-hint">{{ b('automations.form.limitHint') }}</span>
      </section>
    </div>
    <TimeZoneDialog :open="zoneOpen" :initial="zonePick" @close="zoneOpen = false" />
    <AnchoredPopover :open="zoneTip && !!zoneBtn" :anchor="zoneBtn" placement="top-end" :width="300" initial-focus="none" :label="t('timezone.differsLabel')" testid="timezone-mismatch" @close="zoneTip = false">
      <div class="bf-tip">
        <p>{{ zoneDiffText }}</p>
        <div>
          <button type="button" class="wb-btn" data-testid="timezone-mismatch-keep" @click="keepZone">{{ t('timezone.keep') }}</button>
          <button type="button" class="wb-btn primary" data-testid="timezone-mismatch-change" @click="changeZone(here)">{{ t('timezone.goChange') }}</button>
        </div>
      </div>
    </AnchoredPopover>
    <template #actions>
      <label v-if="creating" class="bf-try"><input v-model="tryAfter" type="checkbox" /> {{ b('automations.form.tryAfter') }}</label>
      <button type="button" class="wb-btn" @click="emit('close')">{{ b('automations.form.cancel') }}</button>
      <button type="button" class="wb-btn primary" :disabled="!valid || saving" data-testid="bot-form-save" @click="save">{{ creating ? b('automations.form.create') : b('automations.form.save') }}</button>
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
.bf-tz { display: inline-flex; align-items: center; gap: 4px; }
.bf-tzb { flex: none; display: inline-flex; align-items: center; gap: 5px; color: var(--azure-ink); font-size: 12px; }
/* 小点一直占位，亮与不亮「更改」都不移位。 */
.bf-tzdot { width: 6px; height: 6px; border-radius: 50%; }
.bf-tzdot.on { background: var(--gold); }
.bf-tip { padding: 6px 8px; font-size: 12.5px; line-height: 1.55; color: var(--ink); }
.bf-tip p { margin: 0 0 8px; text-wrap: pretty; line-break: strict; }
.bf-tip div { display: flex; justify-content: flex-end; gap: 8px; }
.bf-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 10px; }
.bf-broken { grid-column: 1 / -1; display: flex; align-items: center; gap: 8px; min-height: 34px; padding: 0 10px; border: 1px dashed var(--line); border-radius: 8px; font-size: 13px; color: var(--ink-2); }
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
.bf-with .bf-when { width: 200px; margin-left: 6px; }
.ba-opts { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; }
.ba-opt { display: flex; gap: 8px; align-items: flex-start; padding: 9px 11px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper); font-size: 13px; line-height: 1.5; color: var(--ink); }
.ba-opt small { display: block; font-size: 12px; color: var(--ink-2); text-wrap: pretty; }
.ba-opt input { margin-top: 3px; flex: none; }
.ba-opt.off { background: var(--paper-3); }
.ba-opt.off span { opacity: .7; }
.ba-opt.on { border-color: var(--azure); background: var(--azure-wash); }
.ba-slot { display: grid; }
.ba-slot > * { grid-area: 1 / 1; margin: 0; font-size: 12.5px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.ba-slot .hid { visibility: hidden; }
.ba-warn { display: flex; align-items: flex-start; gap: 8px; padding: 8px 10px; border-radius: 8px; background: var(--gold-wash); color: var(--gold-ink); }
.ba-ico { flex: none; width: 14px; height: 14px; margin-top: 3px; background: currentColor; -webkit-mask: url('../../assets/icons/toast-warn.svg') center/contain no-repeat; mask: url('../../assets/icons/toast-warn.svg') center/contain no-repeat; }
.ba-why { padding: 8px 0; color: var(--ink-2); }
.bf-money { display: inline-flex; align-items: center; gap: 4px; color: var(--ink-2); }
.bf-try { margin-right: auto; display: inline-flex; align-items: center; gap: 6px; font-size: 12.5px; color: var(--ink-2); }
@media (max-width: 560px) { .bf-grid, .bf-grid2, .ba-opts { grid-template-columns: minmax(0, 1fr); } .bf-kind, .bf-scope { width: 100%; } }
</style>
