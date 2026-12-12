<script setup lang="ts">
// 机器人：与其它模块同一套左右布局。左栏只做导航（全部机器人 / 在用 / 已暂停）；
// 主区：选「全部机器人」是一张总表（行内试跑、暂停），选某一个是它的概要 + 运行记录。
// 信息架构预览：数据来自 components/bots/botsMock.ts，不接后端。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useFitViewportHeight } from '../composables/useFitViewportHeight'
import { dismissToast, toast, useToasts } from '../composables/useToast'
import { locale, t, type TParams } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import { botWhen } from '../components/bots/botTime'
import { mockAgents, mockBots, mockRuns, type BotRunView, type BotTrigger, type BotView, type RunState } from '../components/bots/botsMock'
import BotEditDialog from '../components/bots/BotEditDialog.vue'
import BotRunDialog from '../components/bots/BotRunDialog.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import PopupMenu, { type PopupMenuItem } from '../components/PopupMenu.vue'

const b = (key: string, p?: TParams) => t(key as MessageKey, p)
const route = useRoute()
const router = useRouter()
const shellEl = ref<HTMLElement | null>(null)
useFitViewportHeight(shellEl)

// 预览开关：?botsEmpty=1 看空态。
const bots = ref<BotView[]>(new URLSearchParams(location.search).get('automationsEmpty') === '1' ? [] : mockBots())
const selId = ref<string>(String(route.query.automation ?? ''))
const sel = computed(() => bots.value.find((x) => x.id === selId.value))
function select(id: string) {
  selId.value = id
  void router.replace({ query: { ...route.query, automation: id || undefined } })
  runsShown.value = PAGE
}

// ── 结果提示：一次只留一条浮层，不进文档流 ──
const toasts = useToasts().items
function say(msg: string, kind: 'info' | 'success' | 'error' = 'success') {
  for (const it of [...toasts.value]) dismissToast(it.id)
  toast(msg, kind === 'error' ? 5000 : 3500, kind)
}

// ── 文案 ──
const timeFmt = (iso?: string) => (iso ? botWhen(iso, locale.value) : '')
const days = (ds: number[] = []) => ds.map((d) => b(`automations.weekday.${d}`)).join(b('automations.weekday.sep'))
function trigText(x: BotTrigger): string {
  switch (x.kind) {
    case 'daily': return b('automations.trig.daily', { time: x.time ?? '' })
    case 'weekly': return b('automations.trig.weekly', { days: days(x.days), time: x.time ?? '' })
    case 'interval': return b('automations.trig.interval', { n: x.everyHours ?? 1 })
    case 'once': return b('automations.trig.once', { date: x.date ?? '', time: x.time ?? '' })
    default: {
      const scope = x.event === 'group_mention' ? (x.scope ?? '') : x.scope ? b('automations.trig.scope.session', { name: x.scope }) : b('automations.trig.scope.anySession')
      return b(`automations.trig.ev.${x.event}`, { scope })
    }
  }
}
const trigsText = (bot: BotView) => bot.triggers.map(trigText).join(locale.value === 'zh' ? '；' : '; ')
const agentLabel = (v: string) => mockAgents.find((a) => a.value === v)?.label ?? v
function stateTag(bot: BotView): { text: string; cls: string; dot: string } {
  if (bot.state === 'paused_limit') return { text: b('automations.state.pausedLimit'), cls: 'warn', dot: 'waiting' }
  if (bot.state === 'paused') return { text: b('automations.state.paused'), cls: '', dot: 'off' }
  if (bot.running) return { text: b('automations.state.running'), cls: 'az', dot: 'running' }
  if (bot.waitingConfirms) return { text: b('automations.state.waiting', { n: bot.waitingConfirms }), cls: 'warn', dot: 'waiting' }
  return { text: b('automations.state.enabled'), cls: 'ok', dot: '' }
}
function nextText(bot: BotView): string {
  if (bot.state === 'paused_limit' && bot.resumeAt) return b('automations.resumeAt', { time: timeFmt(bot.resumeAt) })
  if (bot.state !== 'enabled') return '—'
  if (bot.nextRunAt) return timeFmt(bot.nextRunAt)
  return b('automations.next.event')
}
const runStateText = (s: RunState) => b(`automations.run.state.${s}`)
const runCls = (s: RunState) => ({ done: 'ok', running: 'az', delivering: 'az', queued: '', retrying: 'warn', missed: 'warn', skipped: '', failed: 'bad' } as Record<RunState, string>)[s]
function lastText(bot: BotView): string {
  return bot.lastRun ? b('automations.last', { state: runStateText(bot.lastRun.state), time: timeFmt(bot.lastRun.at) }) : '—'
}
function monthText(bot: BotView): string {
  return bot.costReported
    ? b('automations.month.usd', { used: bot.monthUsd.toFixed(2), limit: bot.monthlyUsd.toFixed(2) })
    : b('automations.month.runs', { used: bot.monthRuns, limit: bot.monthlyRuns })
}
function deliverText(bot: BotView): string {
  const parts: string[] = []
  if (bot.deliver.group) parts.push(locale.value === 'zh' ? `${b('automations.form.deliver.group')}「${bot.deliver.group}」` : `${b('automations.form.deliver.group')} "${bot.deliver.group}"`)
  if (bot.deliver.decide) parts.push(b('automations.form.deliver.decide'))
  if (bot.deliver.notify) parts.push(b('automations.form.deliver.notify'))
  return parts.join(locale.value === 'zh' ? '、' : ', ')
}

// ── 行内操作 ──
function tryRun(bot: BotView) {
  if (bot.running) return say(b('automations.toast.tryBusy', { name: bot.name }), 'info')
  if (!bot.machineOnline) return say(b('automations.toast.tryOffline', { name: bot.name, machine: bot.machineName }), 'info')
  bot.running = true
  bot.lastRun = { state: 'running', at: new Date().toISOString() }
  say(b('automations.toast.tryStarted', { name: bot.name }))
}
function togglePause(bot: BotView) {
  if (bot.state === 'enabled') {
    bot.state = 'paused'
    say(b('automations.toast.paused', { name: bot.name }))
    return
  }
  if (bot.state === 'paused_limit' && bot.costReported && bot.monthUsd >= bot.monthlyUsd) return say(b('automations.toast.resumeOverLimit'), 'info')
  bot.state = 'enabled'
  say(b('automations.toast.resumed', { name: bot.name }))
}

// ── 编辑 / 新建弹框 ──
const editOpen = ref(false)
const editing = ref<BotView | null>(null)
function openNew() { editing.value = null; editOpen.value = true }
function openEdit(bot: BotView) { editing.value = bot; editOpen.value = true }
function onSaved(bot: BotView, created: boolean) {
  editOpen.value = false
  if (created) {
    bots.value = [bot, ...bots.value]
    select(bot.id)
    say(b('automations.toast.created', { name: bot.name }))
  } else {
    bots.value = bots.value.map((x) => (x.id === bot.id ? bot : x))
    say(b('automations.toast.saved'))
  }
}

// ── 删除：先取预览（会清掉几条运行记录、还有几件事在等你决定），确认框里照写；确认时带上预览给的确认票，只删一次 ──
const delOpen = ref(false)
const delPreview = ref<{ runs: number; pending: number } | null>(null)
function askDelete() {
  const bot = sel.value
  if (!bot) return
  delPreview.value = { runs: mockRuns(bot).length, pending: bot.waitingConfirms }
  delOpen.value = true
}
const delMessage = computed(() => (delPreview.value ? b('automations.confirmDelete.body', { runs: delPreview.value.runs }) : ''))
const delLines = computed(() => (delPreview.value && delPreview.value.pending > 0 ? [b('automations.confirmDelete.pending', { n: delPreview.value.pending })] : []))
function doDelete() {
  const bot = sel.value
  delOpen.value = false
  if (!bot) return
  bots.value = bots.value.filter((x) => x.id !== bot.id)
  select('')
  say(b('automations.toast.deleted', { name: bot.name }))
}
const moreOpen = ref(false)
const moreBtn = ref<HTMLElement | null>(null)
const moreItems = computed<PopupMenuItem[]>(() => [{ label: b('automations.act.delete'), danger: true, testid: 'bot-delete', onClick: () => { moreOpen.value = false; askDelete() } }])

// ── 运行记录：表格体内滚动，滚到底再取一页 ──
const PAGE = 12
const runsShown = ref(PAGE)
const allRuns = computed<BotRunView[]>(() => (sel.value ? mockRuns(sel.value) : []))
const runs = computed(() => allRuns.value.slice(0, runsShown.value))
const runsDone = computed(() => runsShown.value >= allRuns.value.length)
function onRunsScroll(e: Event) {
  const el = e.target as HTMLElement
  if (!runsDone.value && el.scrollTop + el.clientHeight >= el.scrollHeight - 40) runsShown.value += PAGE
}
const durText = (s?: number) => (s === undefined ? '—' : s >= 60 ? `${Math.floor(s / 60)}′${String(s % 60).padStart(2, '0')}″` : `${s}″`)
function costText(r: BotRunView): string {
  if (r.costUsd === null) return b('automations.run.costNone')
  return r.costUsd === undefined ? '—' : `$${r.costUsd.toFixed(2)}`
}
function sourceText(r: BotRunView): string {
  return r.sourceDetail ? `${b(`automations.run.source.${r.source}`)} · ${r.sourceDetail}` : b(`automations.run.source.${r.source}`)
}
function noteText(r: BotRunView): string {
  if (r.state === 'retrying') return `${r.reason ?? ''} · ${b('automations.run.retryIn', { min: r.retryInMin ?? 0, n: r.attempt + 1, max: r.maxAttempts })}`
  if (r.confirms?.some((c) => c.state === 'pending')) return b('automations.run.confirms', { n: r.confirms.filter((c) => c.state === 'pending').length })
  return r.reason ?? r.summary ?? ''
}
const runOpen = ref<BotRunView | null>(null)

// 空态说明按句断行：第一句一行、后面一行，免得在词中间折。
const emptyLines = computed(() => { const x = b('automations.empty'); const i = x.search(/[。.]\s*/); return i < 0 ? [x] : [x.slice(0, i + 1), x.slice(i + 1).trim()] })
const active = computed(() => bots.value.filter((x) => x.state === 'enabled'))
const paused = computed(() => bots.value.filter((x) => x.state !== 'enabled'))

let tick: ReturnType<typeof setInterval> | null = null
// 通知、「等你决定」里点进来：?bot= 选中那个机器人，?run= 直接打开那一次运行（已在本页时也跟着换）。
function landFromQuery() {
  const bid = String(route.query.automation ?? '')
  if (bid !== selId.value) selId.value = bid
  const rid = String(route.query.run ?? '')
  if (rid && sel.value) runOpen.value = allRuns.value.find((r) => r.id === rid) ?? null
}
watch(() => [route.query.automation, route.query.run], landFromQuery)
onMounted(() => {
  landFromQuery()
  tick = setInterval(() => { /* 真实页面在这里回源；预览不动 */ }, 30000)
})
onBeforeUnmount(() => { if (tick) clearInterval(tick) })
</script>

<template>
  <div ref="shellEl" class="wb-shell" data-testid="bots-hub">
    <aside class="wb-list">
      <div v-rail class="wb-list-scroll">
        <div class="wb-rail-head"><b>{{ b('automations.nav') }}</b><span>{{ b('automations.rail.sub') }}</span></div>
        <button type="button" class="wb-item" :class="{ on: !sel }" data-testid="bots-all" @click="select('')">
          <span class="wb-item-name"><span class="bt-ico" style="--src: url(/icons/wb/bot.svg)" aria-hidden="true"></span><b>{{ b('automations.all') }}</b><span class="cnt">{{ bots.length }}</span></span>
        </button>
        <template v-for="g in [{ key: 'active', label: b('automations.group.active'), items: active }, { key: 'paused', label: b('automations.group.paused'), items: paused }]" :key="g.key">
          <p v-if="g.items.length" class="wb-group">{{ g.label }}<span class="cnt">{{ g.items.length }}</span></p>
          <button
            v-for="x in g.items" :key="x.id" type="button" class="wb-item" :class="{ on: sel?.id === x.id }"
            :data-testid="`bots-item-${x.id}`" @click="select(x.id)"
          >
            <span class="wb-item-name"><span class="wb-dot" :data-state="stateTag(x).dot"></span><b>{{ x.name }}</b></span>
            <span class="wb-item-meta"><span>{{ x.state === 'enabled' ? (x.running ? b('automations.state.running') : x.nextRunAt ? b('automations.next', { time: timeFmt(x.nextRunAt) }) : b('automations.next.event')) : stateTag(x).text }}</span></span>
          </button>
        </template>
      </div>
    </aside>

    <section class="wb-main">
      <!-- 全部机器人：一张总表，常用操作在行内 -->
      <template v-if="!sel">
        <header class="wb-main-head">
          <h2>{{ b('automations.all') }}</h2>
          <div v-if="bots.length" class="r"><button type="button" class="wb-btn primary" data-testid="bots-new" @click="openNew">{{ b('automations.new') }}</button></div>
        </header>
        <div v-if="!bots.length" class="wb-main-body bt-empty" data-testid="bots-empty">
          <span class="bt-empty-ico" style="--src: url(/icons/wb/bot.svg)" aria-hidden="true"></span>
          <p><span v-for="(l, i) in emptyLines" :key="i" class="bt-line">{{ l }}</span></p>
          <button type="button" class="wb-btn primary" @click="openNew">{{ b('automations.emptyAction') }}</button>
        </div>
        <div v-else class="bt-table-wrap">
          <div class="bt-table" role="table" data-testid="bots-table">
            <div class="bt-row bt-head" role="row">
              <span role="columnheader">{{ b('automations.col.name') }}</span>
              <span role="columnheader">{{ b('automations.col.next') }}</span>
              <span role="columnheader">{{ b('automations.col.last') }}</span>
              <span role="columnheader">{{ b('automations.col.month') }}</span>
              <span role="columnheader" class="bt-acts-h"></span>
            </div>
            <div class="bt-body">
              <div v-for="x in bots" :key="x.id" class="bt-row" role="row" :data-testid="`bots-row-${x.id}`" @click="select(x.id)">
                <span class="bt-name" role="cell">
                  <span class="bt-name1"><span class="wb-dot" :data-state="stateTag(x).dot"></span><b>{{ x.name }}</b><span class="wb-tag bt-state" :class="stateTag(x).cls">{{ stateTag(x).text }}</span></span>
                  <span class="bt-sub">{{ trigsText(x) }} · {{ b('automations.summary.where', { machine: x.machineName, agent: agentLabel(x.agent) }) }}</span>
                </span>
                <span role="cell" class="bt-num">{{ nextText(x) }}</span>
                <span role="cell" class="bt-num" :class="{ 'wb-bad': x.lastRun?.state === 'failed', 'wb-warn': x.lastRun?.state === 'missed' }">{{ x.lastRun ? `${runStateText(x.lastRun.state)} · ${timeFmt(x.lastRun.at)}` : '—' }}</span>
                <span role="cell" class="bt-num" :title="x.costReported ? '' : b('automations.run.costNoneHint')">{{ monthText(x) }}</span>
                <span role="cell" class="bt-acts" @click.stop>
                  <button type="button" class="bt-act" :data-testid="`bots-try-${x.id}`" :disabled="x.state !== 'enabled'" @click="tryRun(x)">
                    <span class="wb-ico" style="--src: url(/icons/wb/play.svg)" aria-hidden="true"></span>{{ b('automations.act.try') }}
                  </button>
                  <button type="button" class="bt-act" :data-testid="`bots-pause-${x.id}`" @click="togglePause(x)">
                    <span class="wb-ico" :style="{ '--src': x.state === 'enabled' ? 'url(/icons/wb/pause.svg)' : 'url(/icons/wb/resume.svg)' }" aria-hidden="true"></span>{{ x.state === 'enabled' ? b('automations.act.pause') : b('automations.act.resume') }}
                  </button>
                </span>
              </div>
            </div>
          </div>
        </div>
      </template>

      <!-- 单个机器人：概要一行 + 运行记录 -->
      <template v-else>
        <header class="wb-main-head">
          <h2 data-testid="bot-title">{{ sel.name }}</h2>
          <span class="wb-tag bt-state" :class="stateTag(sel).cls">{{ stateTag(sel).text }}</span>
          <div class="r">
            <button type="button" class="wb-btn" data-testid="bot-try" :disabled="sel.state !== 'enabled'" @click="tryRun(sel)">
              <span class="wb-ico" style="--src: url(/icons/wb/play.svg)" aria-hidden="true"></span>{{ b('automations.act.try') }}
            </button>
            <button type="button" class="wb-btn bt-fixed" data-testid="bot-pause" @click="togglePause(sel)">
              <span class="wb-ico" :style="{ '--src': sel.state === 'enabled' ? 'url(/icons/wb/pause.svg)' : 'url(/icons/wb/resume.svg)' }" aria-hidden="true"></span>{{ sel.state === 'enabled' ? b('automations.act.pause') : b('automations.act.resume') }}
            </button>
            <button type="button" class="wb-btn" data-testid="bot-edit" @click="openEdit(sel)">
              <span class="wb-ico" style="--src: url(/icons/wb/edit.svg)" aria-hidden="true"></span>{{ b('automations.act.edit') }}
            </button>
            <button ref="moreBtn" type="button" class="wb-btn" aria-haspopup="menu" :aria-expanded="moreOpen" data-testid="bot-more" @click="moreOpen = !moreOpen">
              {{ b('automations.act.more') }}<span class="wb-ico" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></span>
            </button>
            <PopupMenu :open="moreOpen" :anchor="moreBtn" :items="moreItems" :label="b('automations.act.more')" testid="bot-more-menu" @close="moreOpen = false" />
          </div>
        </header>
        <div class="bt-detail">
          <p class="bt-summary" data-testid="bot-summary">
            <span>{{ trigsText(sel) }}</span>
            <span>{{ b('automations.summary.where', { machine: sel.machineName, agent: agentLabel(sel.agent) }) }}<em v-if="!sel.machineOnline" class="wb-warn">（{{ b('automations.summary.offline', { machine: sel.machineName }) }}）</em></span>
            <span>{{ b('automations.summary.deliver', { targets: deliverText(sel) }) }}</span>
            <span :title="sel.costReported ? '' : b('automations.run.costNoneHint')">{{ b('automations.col.month') }} {{ monthText(sel) }}</span>
          </p>
          <p class="bt-brief" :title="sel.brief">{{ sel.brief }}</p>
          <div class="bt-runs">
            <p class="wb-sec bt-runs-title">{{ b('automations.runs.title') }}</p>
            <div class="bt-table bt-runtable" role="table" data-testid="bot-runs">
              <div class="bt-row bt-head bt-runrow" role="row">
                <span role="columnheader">{{ b('automations.runs.col.at') }}</span>
                <span role="columnheader">{{ b('automations.runs.col.source') }}</span>
                <span role="columnheader">{{ b('automations.runs.col.state') }}</span>
                <span role="columnheader">{{ b('automations.runs.col.dur') }}</span>
                <span role="columnheader">{{ b('automations.runs.col.cost') }}</span>
                <span role="columnheader">{{ b('automations.runs.col.note') }}</span>
              </div>
              <div v-if="!runs.length" class="bt-none">{{ b('automations.runs.empty') }}</div>
              <div v-else class="bt-body" data-testid="bot-runs-body" @scroll.passive="onRunsScroll">
                <button
                  v-for="r in runs" :key="r.id" type="button" class="bt-row bt-runrow" role="row" :data-testid="`bot-run-${r.id}`" :data-state="r.state" @click="runOpen = r"
                >
                  <span role="cell" class="bt-num">{{ timeFmt(r.at) }}</span>
                  <span role="cell" class="bt-ell">{{ sourceText(r) }}</span>
                  <span role="cell"><span class="wb-tag bt-run-state" :class="runCls(r.state)">{{ runStateText(r.state) }}</span></span>
                  <span role="cell" class="bt-num">{{ durText(r.durationSec) }}</span>
                  <span role="cell" class="bt-num" :title="r.costUsd === null ? b('automations.run.costNoneHint') : ''">{{ costText(r) }}</span>
                  <span role="cell" class="bt-ell" :class="{ 'wb-bad': r.state === 'failed' }">{{ noteText(r) }}</span>
                </button>
                <p class="bt-more">{{ runsDone ? b('automations.runs.end') : b('automations.runs.more') }}</p>
              </div>
            </div>
          </div>
        </div>
      </template>
    </section>

    <BotEditDialog :open="editOpen" :bot="editing" @close="editOpen = false" @saved="onSaved" />
    <BotRunDialog :run="runOpen" :bot="sel ?? null" @close="runOpen = null" />
    <ConfirmDialog
      :open="delOpen" danger :title="b('automations.confirmDelete.title', { name: sel?.name ?? '' })" :message="delMessage" :lines="delLines"
      :confirm-label="b('automations.act.delete')" @confirm="doDelete" @cancel="delOpen = false"
    />
  </div>
</template>

<style scoped>
.bt-ico, .bt-empty-ico { display: inline-block; width: 14px; height: 14px; flex: none; background: var(--ink-2); -webkit-mask: var(--src) center/contain no-repeat; mask: var(--src) center/contain no-repeat; }
.bt-empty { display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 12px; color: var(--ink-2); font-size: 13px; text-align: center; }
.bt-empty p { max-width: 22em; margin: 0; line-break: strict; text-wrap: pretty; }
.bt-line { display: block; }
.bt-empty-ico { width: 40px; height: 40px; background: var(--azure); opacity: .8; }

/* 表格：表头不动，只有表体滚动 */
.bt-table-wrap { flex: 1 1 auto; min-height: 0; display: flex; flex-direction: column; padding: 12px 16px 16px; }
.bt-table { display: flex; flex-direction: column; min-height: 0; flex: 1 1 auto; border: 1px solid var(--line); border-radius: 11px; background: var(--paper-2); overflow: hidden; }
.bt-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; }
.bt-row {
  display: grid; grid-template-columns: minmax(0, 1fr) 136px 184px 120px 176px; align-items: center; gap: 12px;
  width: 100%; padding: 10px 14px; border: 0; border-top: 1px solid var(--line-2); background: none; font: inherit; font-size: 13px; color: var(--ink); text-align: left; cursor: pointer;
}
.bt-body > .bt-row:first-child { border-top: 0; }
.bt-row:hover { background: var(--paper-3); }
.bt-head { flex: none; border-top: 0; background: var(--paper-3); color: var(--ink-2); font-size: 11.5px; cursor: default; }
.bt-head:hover { background: var(--paper-3); }
.bt-name { display: flex; flex-direction: column; gap: 3px; min-width: 0; }
.bt-name1 { display: flex; align-items: center; gap: 7px; min-width: 0; }
.bt-name1 b { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-weight: 600; }
.bt-sub { padding-left: 15px; color: var(--ink-2); font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
/* 状态切换不引起位移：状态胶囊、暂停 / 继续按钮都定宽 */
.bt-state { flex: none; min-width: 4.5em; justify-content: center; }
.bt-num { color: var(--ink-2); font-size: 12.5px; font-variant-numeric: tabular-nums; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.bt-acts { display: flex; gap: 6px; justify-content: flex-end; }
.bt-act {
  display: inline-flex; align-items: center; justify-content: center; gap: 5px; min-width: 76px; padding: 4px 9px; border: 1px solid var(--line); border-radius: 7px;
  background: var(--paper); color: var(--ink-2); font: inherit; font-size: 12px; cursor: pointer;
}
.bt-act:hover:not(:disabled) { border-color: var(--azure); color: var(--azure-strong); }
.bt-act:disabled { opacity: .45; cursor: not-allowed; }
.bt-fixed { min-width: 84px; justify-content: center; }

.bt-detail { flex: 1 1 auto; min-height: 0; display: flex; flex-direction: column; padding: 12px 16px 16px; gap: 8px; }
.bt-summary { display: flex; flex-wrap: wrap; gap: 4px 18px; margin: 0; color: var(--ink-2); font-size: 12.5px; }
.bt-summary em { font-style: normal; }
.bt-brief { margin: 0; color: var(--ink); font-size: 13px; line-height: 1.6; display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
.bt-runs { flex: 1 1 auto; min-height: 0; display: flex; flex-direction: column; }
.bt-runs-title { margin: 10px 0 8px; }
.bt-runrow { grid-template-columns: 104px minmax(0, 1.1fr) 92px 64px 104px minmax(0, 1.6fr); }
.bt-run-state { min-width: 5em; justify-content: center; }
.bt-ell { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink-2); font-size: 12.5px; }
.bt-none { padding: 28px 16px; color: var(--ink-2); font-size: 13px; text-align: center; }
.bt-more { margin: 0; padding: 10px; color: var(--ink-2); font-size: 12px; text-align: center; }

@media (max-width: 860px) {
  .bt-row { grid-template-columns: minmax(0, 1fr) 150px; }
  .bt-row > :nth-child(2), .bt-row > :nth-child(3), .bt-row > :nth-child(4) { display: none; }
  .bt-runrow { grid-template-columns: 88px 86px minmax(0, 1fr); }
  .bt-runrow > :nth-child(2), .bt-runrow > :nth-child(4), .bt-runrow > :nth-child(5) { display: none; }
}
</style>
