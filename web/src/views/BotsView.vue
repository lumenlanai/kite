<script setup lang="ts">
// 自动化：与其它模块同一套左右布局。左栏只做导航（全部自动化 / 在用 / 已暂停）；
// 主区：选「全部自动化」是一张总表（行内试跑、暂停），选某一个是它的概要 + 运行记录。
// 数据来自 stores/bots.ts（接口 /v1/bots*，实时帧 bot.event）；?mock=1 时由 api/botsMockApi.ts 给同形的示例数据。
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useFitViewportHeight } from '../composables/useFitViewportHeight'
import { useNarrowDetail } from '../composables/useNarrowDetail'
import { dismissToast, toast, useToasts } from '../composables/useToast'
import { locale } from '../i18n'
import { botErrorText, botsApi, BotApiError } from '../api/bots'
import { useBotsStore } from '../stores/bots'
import { botWhen } from '../components/bots/botTime'
import { b, costText, durText, monthText, noteText, runStateText, sourceText, trigsText } from '../components/bots/botText'
import type { BotRunState, BotRunView, BotView } from '../wire/events'
import BotEditDialog from '../components/bots/BotEditDialog.vue'
import BotRunDialog from '../components/bots/BotRunDialog.vue'
import BackToList from '../components/common/BackToList.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import PopupMenu, { type PopupMenuItem } from '../components/PopupMenu.vue'

const route = useRoute()
const router = useRouter()
const st = useBotsStore()
const shellEl = ref<HTMLElement | null>(null)
useFitViewportHeight(shellEl)

const bots = computed(() => st.list)
const selId = ref<string>(String(route.query.automation ?? ''))
const sel = computed(() => st.get(selId.value))
const { detail, showDetail, backToList } = useNarrowDetail(shellEl, !!selId.value)
function select(id: string) {
  selId.value = id
  showDetail()
  void router.replace({ query: { ...route.query, automation: id || undefined } })
}
function back() {
  select('')
  backToList()
}
// 选中某个自动化就读它的运行记录（已读过的并入、不重复清空）。
watch(selId, (id) => { if (id) void st.loadRuns(id).catch(() => undefined) }, { immediate: true })

// ── 结果提示：一次只留一条浮层，不进文档流 ──
const toasts = useToasts().items
function say(msg: string, kind: 'info' | 'success' | 'error' = 'success') {
  for (const it of [...toasts.value]) dismissToast(it.id)
  toast(msg, kind === 'error' ? 5000 : 3500, kind)
}
/** 动作失败：「正在跑 / 电脑不在线」这类是现状，用普通提示；其余用错误提示。 */
function sayFail(e: unknown, bot?: BotView) {
  const info = e instanceof BotApiError && ['bot_busy', 'bot_machine_offline', 'bot_over_limit'].includes(e.code)
  say(botErrorText(e, { name: bot?.name, machine: bot ? st.machineName(bot.machineId) : '' }), info ? 'info' : 'error')
}

// ── 文案 ──
const timeFmt = (iso?: string) => (iso ? botWhen(iso, locale.value) : '')
const agentName = (bot: BotView) => st.agentLabel(bot.machineId, bot.agent)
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
  if (bot.nextAt) return timeFmt(bot.nextAt)
  return b('automations.next.event')
}
const railMeta = (bot: BotView) => (bot.state !== 'enabled' ? stateTag(bot).text : bot.running ? b('automations.state.running') : bot.nextAt ? b('automations.next', { time: timeFmt(bot.nextAt) }) : b('automations.next.event'))
const runCls = (s: BotRunState) => ({ done: 'ok', running: 'az', delivering: 'az', queued: '', retrying: 'warn', missed: 'warn', skipped: '', failed: 'bad' } as Record<BotRunState, string>)[s]
function deliverText(bot: BotView): string {
  const parts: string[] = []
  if (bot.deliver.groupId) {
    const g = st.groupName(bot.deliver.groupId)
    parts.push(locale.value === 'zh' ? `${b('automations.form.deliver.group')}「${g}」` : `${b('automations.form.deliver.group')} "${g}"`)
  }
  if (bot.deliver.decide) parts.push(b('automations.form.deliver.decide'))
  if (bot.deliver.notify) parts.push(b('automations.form.deliver.notify'))
  return parts.join(locale.value === 'zh' ? '、' : ', ')
}

// ── 行内操作 ──
async function tryRun(bot: BotView) {
  try {
    await st.tryRun(bot.botId)
    say(b('automations.toast.tryStarted', { name: bot.name }))
  } catch (e) {
    sayFail(e, bot)
  }
}
async function togglePause(bot: BotView) {
  try {
    if (bot.state === 'enabled') {
      await st.pause(bot.botId)
      say(b('automations.toast.paused', { name: bot.name }))
    } else {
      await st.resume(bot.botId)
      say(b('automations.toast.resumed', { name: bot.name }))
    }
  } catch (e) {
    sayFail(e, bot)
  }
}

// ── 编辑 / 新建弹框 ──
const editOpen = ref(false)
const editing = ref<BotView | null>(null)
function openNew() { editing.value = null; editOpen.value = true }
function openEdit(bot: BotView) { editing.value = bot; editOpen.value = true }
function onSaved(bot: BotView, created: boolean) {
  editOpen.value = false
  if (created) {
    select(bot.botId)
    say(b('automations.toast.created', { name: bot.name }))
  } else {
    say(b('automations.toast.saved'))
  }
}

// ── 删除：先取预览（会清掉几条运行记录、还有几件事在等你决定），确认框里照写；确认时带上预览给的确认票，只删一次 ──
const delOpen = ref(false)
const delPreview = ref<{ runs: number; pending: number; token: string } | null>(null)
async function askDelete() {
  const bot = sel.value
  if (!bot) return
  try {
    const p = await st.previewDelete(bot.botId)
    delPreview.value = { runs: p.runs, pending: p.pendingConfirms, token: p.confirmationToken }
    delOpen.value = true
  } catch (e) {
    sayFail(e, bot)
  }
}
const delMessage = computed(() => (delPreview.value ? b('automations.confirmDelete.body', { runs: delPreview.value.runs }) : ''))
const delLines = computed(() => (delPreview.value && delPreview.value.pending > 0 ? [b('automations.confirmDelete.pending', { n: delPreview.value.pending })] : []))
async function doDelete() {
  const bot = sel.value
  const p = delPreview.value
  delOpen.value = false
  if (!bot || !p) return
  try {
    await st.confirmDelete(bot.botId, p.token)
    select('')
    say(b('automations.toast.deleted', { name: bot.name }))
  } catch (e) {
    sayFail(e, bot)
  }
}
const moreOpen = ref(false)
const moreBtn = ref<HTMLElement | null>(null)
const moreItems = computed<PopupMenuItem[]>(() => [{ label: b('automations.act.delete'), danger: true, testid: 'bot-delete', onClick: () => { moreOpen.value = false; void askDelete() } }])

// ── 运行记录：表格体内滚动，滚到底再取一页（同一时刻只有一个请求在途） ──
const runs = computed(() => (sel.value ? st.runs(sel.value.botId) : []))
const runsDone = computed(() => !sel.value || st.runsDone(sel.value.botId))
function onRunsScroll(e: Event) {
  const el = e.target as HTMLElement
  if (sel.value && !runsDone.value && el.scrollTop + el.clientHeight >= el.scrollHeight - 40) void st.loadRuns(sel.value.botId, true).catch(() => undefined)
}
const runOpen = ref<BotRunView | null>(null)
// 打开着的运行随实时帧更新（状态、结果、会话），不另存一份。
const runShown = computed(() => (runOpen.value ? (st.run(runOpen.value.botId, runOpen.value.runId) ?? runOpen.value) : null))

// 空态说明按句断行：第一句一行、后面一行，免得在词中间折。
const emptyLines = computed(() => { const x = b('automations.empty'); const i = x.search(/[。.]\s*/); return i < 0 ? [x] : [x.slice(0, i + 1), x.slice(i + 1).trim()] })
const active = computed(() => bots.value.filter((x) => x.state === 'enabled'))
const paused = computed(() => bots.value.filter((x) => x.state !== 'enabled'))

// 通知、「等你决定」里点进来：?automation= 选中那个自动化，?run= 直接打开那一次运行（已在本页时也跟着换）。
async function landFromQuery() {
  const bid = String(route.query.automation ?? '')
  if (bid !== selId.value) selId.value = bid
  if (bid) showDetail()
  const rid = String(route.query.run ?? '')
  if (!rid || !bid) return
  runOpen.value = st.run(bid, rid) ?? (await botsApi.run(bid, rid).catch(() => null))
}
watch(() => [route.query.automation, route.query.run], () => void landFromQuery())
onMounted(() => {
  void st.load()
  void st.loadOptions()
  void landFromQuery()
})
</script>

<template>
  <div ref="shellEl" class="wb-shell wb-drill" :class="{ 'in-detail': detail || !bots.length }" data-testid="bots-hub">
    <aside class="wb-list">
      <div v-rail class="wb-list-scroll">
        <div class="wb-rail-head"><b>{{ b('automations.nav') }}</b><span>{{ b('automations.rail.sub') }}</span></div>
        <button type="button" class="wb-item" :class="{ on: !sel }" data-testid="bots-all" @click="select('')">
          <span class="wb-item-name"><span class="bt-ico" style="--src: url(/icons/wb/bot.svg)" aria-hidden="true"></span><b>{{ b('automations.all') }}</b><span class="cnt">{{ bots.length }}</span></span>
        </button>
        <template v-for="g in [{ key: 'active', label: b('automations.group.active'), items: active }, { key: 'paused', label: b('automations.group.paused'), items: paused }]" :key="g.key">
          <p v-if="g.items.length" class="wb-group">{{ g.label }}<span class="cnt">{{ g.items.length }}</span></p>
          <button
            v-for="x in g.items" :key="x.botId" type="button" class="wb-item" :class="{ on: sel?.botId === x.botId }"
            :data-testid="`bots-item-${x.botId}`" @click="select(x.botId)"
          >
            <span class="wb-item-name"><span class="wb-dot" :data-state="stateTag(x).dot"></span><b>{{ x.name }}</b></span>
            <span class="wb-item-meta"><span>{{ railMeta(x) }}</span></span>
          </button>
        </template>
      </div>
    </aside>

    <section class="wb-main">
      <!-- 全部自动化：一张总表，常用操作在行内 -->
      <template v-if="!sel">
        <header class="wb-main-head">
          <BackToList v-if="bots.length" @click="back" />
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
              <div v-for="x in bots" :key="x.botId" class="bt-row" role="row" :data-testid="`bots-row-${x.botId}`" @click="select(x.botId)">
                <span class="bt-name" role="cell">
                  <span class="bt-name1"><span class="wb-dot" :data-state="stateTag(x).dot"></span><b>{{ x.name }}</b><span class="wb-tag bt-state" :class="stateTag(x).cls">{{ stateTag(x).text }}</span></span>
                  <span class="bt-sub"><template v-if="x.files === 'write'"><span class="bt-acc">{{ b('automations.summary.canWrite') }}</span> · </template>{{ trigsText(x, st) }} · {{ b('automations.summary.where', { machine: st.machineName(x.machineId), agent: agentName(x) }) }}</span>
                </span>
                <span role="cell" class="bt-num">{{ nextText(x) }}</span>
                <span role="cell" class="bt-num" :class="{ 'wb-bad': x.lastRun?.state === 'failed', 'wb-warn': x.lastRun?.state === 'missed' }">{{ x.lastRun ? `${runStateText(x.lastRun.state)} · ${timeFmt(x.lastRun.at)}` : '—' }}</span>
                <span role="cell" class="bt-num" :title="x.costReported ? '' : b('automations.run.costNoneHint')">{{ monthText(x) }}</span>
                <span role="cell" class="bt-acts" @click.stop>
                  <button type="button" class="bt-act" :data-testid="`bots-try-${x.botId}`" :disabled="x.state === 'paused_limit'" @click="tryRun(x)">
                    <span class="wb-ico" style="--src: url(/icons/wb/play.svg)" aria-hidden="true"></span>{{ b('automations.act.try') }}
                  </button>
                  <button type="button" class="bt-act" :data-testid="`bots-pause-${x.botId}`" @click="togglePause(x)">
                    <span class="wb-ico" :style="{ '--src': x.state === 'enabled' ? 'url(/icons/wb/pause.svg)' : 'url(/icons/wb/resume.svg)' }" aria-hidden="true"></span>{{ x.state === 'enabled' ? b('automations.act.pause') : b('automations.act.resume') }}
                  </button>
                </span>
              </div>
            </div>
          </div>
        </div>
      </template>

      <!-- 单个自动化：概要一行 + 运行记录 -->
      <template v-else>
        <header class="wb-main-head bt-detail-head">
          <BackToList @click="back" />
          <h2 data-testid="bot-title">{{ sel.name }}</h2>
          <span class="wb-tag bt-state" :class="stateTag(sel).cls">{{ stateTag(sel).text }}</span>
          <div class="r">
            <button type="button" class="wb-btn" data-testid="bot-try" :disabled="sel.state === 'paused_limit'" @click="tryRun(sel)">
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
            <span>{{ trigsText(sel, st) }}</span>
            <span>{{ b('automations.summary.where', { machine: st.machineName(sel.machineId), agent: agentName(sel) }) }}<em v-if="!sel.machineOnline" class="wb-warn">（{{ b('automations.summary.offline', { machine: st.machineName(sel.machineId) }) }}）</em></span>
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
                  v-for="r in runs" :key="r.runId" type="button" class="bt-row bt-runrow" role="row" :data-testid="`bot-run-${r.runId}`" :data-state="r.state" @click="runOpen = r"
                >
                  <span role="cell" class="bt-num">{{ timeFmt(r.createdAt) }}</span>
                  <span role="cell" class="bt-ell">{{ sourceText(r, sel, st) }}</span>
                  <span role="cell"><span class="wb-tag bt-run-state" :class="runCls(r.state)">{{ runStateText(r.state) }}</span></span>
                  <span role="cell" class="bt-num">{{ durText(r.durationMs) }}</span>
                  <span role="cell" class="bt-num" :title="sel.costReported ? '' : b('automations.run.costNoneHint')">{{ costText(r, sel) }}</span>
                  <span role="cell" class="bt-ell" :class="{ 'wb-bad': r.state === 'failed' }">{{ noteText(r, sel, st) }}</span>
                </button>
                <p class="bt-more">{{ runsDone ? b('automations.runs.end') : b('automations.runs.more') }}</p>
              </div>
            </div>
          </div>
        </div>
      </template>
    </section>

    <BotEditDialog :open="editOpen" :bot="editing" @close="editOpen = false" @saved="onSaved" />
    <BotRunDialog :run="runShown" :bot="sel ?? null" @close="runOpen = null" />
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
.bt-acc { color: var(--ink); }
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

/* 名称很长时折行让位，状态与按钮保持一行。 */
.bt-detail-head h2 { min-width: 0; overflow-wrap: anywhere; }
.bt-detail-head .r { flex: none; }
.bt-detail-head .wb-btn { white-space: nowrap; }
.bt-detail { flex: 1 1 auto; min-height: 0; display: flex; flex-direction: column; padding: 12px 16px 16px; gap: 8px; }
.bt-summary { display: flex; flex-wrap: wrap; gap: 4px 18px; margin: 0; color: var(--ink-2); font-size: 12.5px; }
.bt-summary em { font-style: normal; }
.bt-brief { flex: none; margin: 0; color: var(--ink); font-size: 13px; line-height: 1.6; display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
.bt-runs { flex: 1 1 auto; min-height: 0; display: flex; flex-direction: column; }
.bt-runs-title { margin: 10px 0 8px; }
.bt-runrow { grid-template-columns: 104px minmax(0, 1.1fr) 92px 64px 104px minmax(0, 1.6fr); }
.bt-run-state { min-width: 5em; justify-content: center; }
.bt-ell { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink-2); font-size: 12.5px; }
.bt-none { padding: 28px 16px; color: var(--ink-2); font-size: 13px; text-align: center; }
.bt-more { margin: 0; padding: 10px; color: var(--ink-2); font-size: 12px; text-align: center; }

@media (max-width: 860px) {
  .bt-row { grid-template-columns: minmax(0, 1fr) 164px; }
  .bt-row:not(.bt-runrow) > :nth-child(2), .bt-row:not(.bt-runrow) > :nth-child(3), .bt-row:not(.bt-runrow) > :nth-child(4) { display: none; }
  .bt-runrow { grid-template-columns: 88px 86px minmax(0, 1fr); }
  .bt-runrow > :nth-child(2), .bt-runrow > :nth-child(4), .bt-runrow > :nth-child(5) { display: none; }
}
@media (max-width: 680px) {
  /* 总表一行放不下名称和两个按钮：按钮换到名称下面。 */
  .bt-row:not(.bt-runrow) { grid-template-columns: minmax(0, 1fr); gap: 8px; }
  .bt-acts { justify-content: flex-start; padding-left: 15px; }
  .bt-acts-h { display: none; }
  .bt-act { min-height: 32px; }
  /* 详情页头：名称和状态一行，四个按钮另起一行。 */
  .bt-detail-head .r { flex: 1 1 100%; flex-wrap: wrap; margin-left: 0; }
  .bt-runrow { grid-template-columns: 84px 112px minmax(0, 1fr); gap: 8px; }
}
</style>
