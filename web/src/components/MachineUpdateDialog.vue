<script setup lang="ts">
// 更新这台电脑上的云鸢：先预览会打断谁，再确认。设备页、机群树、右键菜单、机器设置共用这一个弹框。
// 预览与确认都走服务端同一份冻结的范围（api/machineUpdate）：确认只带预览给的确认票，
// 预览之后这台电脑上的对话有变化，服务端回「已过期」，这里不关框、自动重新预览，让人再看一眼再点。
// 同一张票只发一次请求（api 层按票去重 + 这里 busy 期间不响应第二次点击）。
// 列表区自己滚动，标题与按钮固定；窄屏变成底部抽屉。
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRoute } from 'vue-router'
import {
  confirmMachineUpdate, machineUpdateErrorMessage, previewMachineUpdate, MachineUpdateError,
  type MachineUpdateMode, type MachineUpdateOutcome, type MachineUpdatePreview, type MachineUpdateSessionRow,
} from '../api/machineUpdate'
import { t, tn, type MessageKey } from '../i18n'
import { formatDateTime } from '../util/datetime'
import { pushLayer } from '../util/layerStack'
import { machineUpdateNote, updateAfterText, updateWaitedText } from '../util/machineUpgrade'
import type { Machine } from '../wire/view'

const props = defineProps<{ machine: Machine; initialMode?: MachineUpdateMode }>()
const emit = defineEmits<{ close: []; done: [message: string] }>()
const route = useRoute()

// 安装时机由电脑的当前状态和最新预览决定。
const modes = computed<MachineUpdateMode[]>(() => {
  switch (props.machine.updateState) {
    case 'window': return ['now', 'skip']
    case 'busy': return props.machine.updateWindowUntil ? ['when_idle', 'now', 'skip'] : ['when_idle', 'now']
    case 'unavailable': return props.machine.updateUnavailable === 'bad_version' && props.machine.upgradeBlockersKnown ? ['now'] : []
    case 'scheduled': return props.machine.updateWindowUntil ? ['cancel', 'now', 'skip'] : ['cancel', 'now']
    default: return ['now']
  }
})
const mode = ref<MachineUpdateMode | undefined>(props.initialMode && modes.value.includes(props.initialMode) ? props.initialMode : modes.value[0])

const phase = ref<'loading' | 'ready' | 'failed'>('loading')
const plan = ref<MachineUpdatePreview | null>(null)
const busy = ref(false)
// 一张票结算过就不再响应：成功后到父级关框之间那一小段，再点不能把同一件事再办一次。
const settled = ref(false)
const error = ref('')
const notice = ref('')
const backoff = ref(false)
const retryReady = ref(false)
let staleRetried = false
let noticeTimer: ReturnType<typeof setTimeout> | undefined
let retryTimer: ReturnType<typeof setTimeout> | undefined
const root = ref<HTMLElement | null>(null)
let generation = 0

const rows = computed(() => plan.value?.sessions ?? [])
const anyWorking = computed(() => rows.value.some((r) => r.activity === 'working'))
const target = computed(() => plan.value?.machine.targetVersion ?? props.machine.upgradePendingTarget ?? '')
const name = computed(() => plan.value?.machine.name || props.machine.displayName || props.machine.hostname || '')
const waited = computed(() => updateWaitedText(plan.value?.waitingSince ?? props.machine.updateWaitingSince))
const watchingHere = computed(() => !!plan.value?.yourConversationInterrupted || (typeof route.query.session === 'string' && rows.value.some((r) => r.sessionId === route.query.session)))

const title = computed(() => {
  if (!mode.value) return t('dev.update.menu')
  if (mode.value === 'skip') return t('dev.update.dlg.titleSkip', { v: target.value })
  const key: MessageKey = mode.value === 'cancel' ? 'dev.update.dlg.titleCancel' : mode.value === 'when_idle' ? 'dev.update.dlg.titleWhenIdle' : 'dev.update.dlg.titleNow'
  return t(key, { v: target.value })
})
const body = computed(() => {
  if (mode.value === 'skip') return t('dev.update.dlg.bodySkip')
  if (mode.value === 'cancel') return t(props.machine.updateHeld ? 'dev.update.dlg.bodyCancel' : 'dev.update.dlg.bodyCancelAuto')
  if (mode.value === 'when_idle') {
    return [t('dev.update.dlg.bodyWhenIdle'), props.machine.updateHeld ? '' : t('dev.update.dlg.autoStill')].filter(Boolean).join(' ')
  }
  const key = plan.value?.releaseJobs?.length ? 'dev.update.dlg.bodyNowRelease' : anyWorking.value ? 'dev.update.dlg.bodyNowBusy' : 'dev.update.dlg.bodyNow'
  const pending = plan.value?.pendingStarts ?? 0
  return [t(key), pending ? t('dev.update.dlg.starting', { n: pending }) : '', plan.value?.failedHere ? t('dev.update.dlg.failedHere') : '']
    .filter(Boolean).join(' ')
})
// 自动更新已暂停：正文首行说明「只更新这一台」，并把对话情况换成不提「会自动更新」的那句。
const held = computed(() => !!props.machine.updateHeld && mode.value !== 'cancel')
const heldLine = computed(() => {
  const note = machineUpdateNote(props.machine)
  const unknownActivity = props.machine.updateState === 'unavailable' && props.machine.updateUnavailable === 'activity_unknown'
  if (!note || !(['busy', 'idle'].includes(props.machine.updateState ?? '') || unknownActivity)) return ''
  const n = note.params.n
  return typeof n === 'number' ? tn(note.key, n) : t(note.key, note.params)
})
const confirmLabel = computed(() => {
  if (busy.value) return t('dev.update.dlg.confirming')
  if (mode.value === 'skip') return t('dev.update.act.skip')
  if (mode.value === 'cancel') return t('dev.update.act.cancel')
  if (mode.value === 'when_idle') return t('dev.update.act.whenIdle')
  return ['busy', 'window'].includes(props.machine.updateState ?? '') ? t('dev.update.act.now') : t('dev.update.act.install')
})
const modeLabels: Record<MachineUpdateMode, MessageKey> = {
  now: 'dev.update.act.now', when_idle: 'dev.update.act.whenIdle', cancel: 'dev.update.act.cancel', skip: 'dev.update.act.skip',
}
const danger = computed(() => mode.value === 'now' && anyWorking.value)
const canConfirm = computed(() => phase.value === 'ready' && !!plan.value?.confirmationToken && !busy.value && !settled.value && !backoff.value)

const afterText = (r: MachineUpdateSessionRow) => updateAfterText(r.afterUpdate, r.notResumedReason)
const workingReasons: Partial<Record<NonNullable<MachineUpdateSessionRow['workingReason']>, MessageKey>> = {
  turn: 'dev.update.row.why.turn',
  background_shells: 'dev.update.row.why.background_shells',
  composing: 'dev.update.row.why.composing',
  shell: 'dev.update.row.why.shell',
  recent_io: 'dev.update.row.why.recent_io',
}
const activityText = (r: MachineUpdateSessionRow) =>
  t(r.activity === 'idle' ? 'dev.update.row.idle' : (r.workingReason && workingReasons[r.workingReason]) || 'dev.update.row.working')
const nameOf = (r: MachineUpdateSessionRow) => r.title?.trim() || t('dev.update.row.untitled')

async function load() {
  const mine = ++generation
  phase.value = 'loading'
  error.value = ''
  plan.value = null
  if (!mode.value) {
    error.value = t(props.machine.updateUnavailable === 'activity_unknown' ? 'dev.update.manual.unknown' : 'dev.update.err.unavailable')
    phase.value = 'failed'
    return
  }
  try {
    const p = await previewMachineUpdate(props.machine.id, mode.value)
    if (mine !== generation) return
    plan.value = p
    phase.value = 'ready'
    void nextTick(() => root.value?.querySelector<HTMLElement>('[data-autofocus]')?.focus())
  } catch (e) {
    if (mine !== generation) return
    if (e instanceof MachineUpdateError && e.code === 'preview_stale') {
      await reloadStale()
      return
    }
    error.value = e instanceof MachineUpdateError ? e.message : t('dev.update.err.generic')
    phase.value = 'failed'
    if (!mode.value || !modes.value.includes(mode.value)) mode.value = modes.value[0]
  }
}

async function reloadStale() {
  clearTimeout(noticeTimer)
  notice.value = t('dev.update.dlg.stale')
  noticeTimer = setTimeout(() => { notice.value = '' }, 4000)
  plan.value = null
  if (!staleRetried) {
    staleRetried = true
    await load()
    return
  }
  if (!mode.value || !modes.value.includes(mode.value)) mode.value = modes.value[0]
  phase.value = 'failed'
}

function repreview() {
  clearTimeout(noticeTimer)
  clearTimeout(retryTimer)
  notice.value = ''
  backoff.value = false
  retryReady.value = false
  staleRetried = false
  void load()
}

function pick(m: MachineUpdateMode) {
  if (busy.value || backoff.value || m === mode.value) return
  mode.value = m
  repreview()
}

async function confirm() {
  const p = plan.value
  if (!canConfirm.value || !p) return
  busy.value = true
  error.value = ''
  clearTimeout(noticeTimer)
  notice.value = ''
  try {
    const out = await confirmMachineUpdate(props.machine.id, p.confirmationToken)
    if (out.kind === 'stale') {
      busy.value = false
      await reloadStale()
      return
    }
    if (out.kind === 'backoff') {
      backoff.value = true
      notice.value = t('dev.update.err.backoff', { t: formatDateTime(out.nextAt) })
      retryTimer = setTimeout(() => { retryReady.value = true }, Math.max(0, Date.parse(out.nextAt) - Date.now()))
      return
    }
    const done: Record<Exclude<MachineUpdateOutcome['kind'], 'stale' | 'backoff'>, MessageKey> = {
      started: 'dev.update.done.now', scheduled: 'dev.update.done.whenIdle', cancelled: 'dev.update.done.cancelled', skipped: 'dev.update.done.skipped', unknown: 'dev.update.done.unknown', current: 'dev.update.done.current',
    }
    settled.value = true
    const message = out.kind === 'scheduled' && out.waitingFor === 'release_job'
      ? t('dev.update.done.afterRelease', { v: target.value })
      : t(out.kind === 'cancelled' && !props.machine.updateHeld ? 'dev.update.done.cancelledAuto' : done[out.kind])
    emit('done', message)
    emit('close')
  } catch (e) {
    error.value = e instanceof MachineUpdateError ? e.message : machineUpdateErrorMessage('')
  } finally {
    busy.value = false
  }
}

function close() {
  if (busy.value) return
  emit('close')
}

let pop: (() => void) | null = null
onMounted(() => {
  pop = pushLayer({ inside: () => [root.value], close, modal: true })
  void load()
})
onBeforeUnmount(() => {
  generation++
  clearTimeout(noticeTimer)
  clearTimeout(retryTimer)
  pop?.()
})
</script>

<template>
  <!-- 挂到 body：祖先带动画 / 变换时 position:fixed 会按那个祖先算，标题和按钮就会滚出视口。 -->
  <Teleport to="body">
    <div class="mud-mask" data-testid="update-dialog" @click.self="close">
      <section ref="root" class="mud" role="dialog" aria-modal="true" :aria-label="title" :aria-busy="phase === 'loading'" tabindex="-1">
        <header class="mud-head">
          <h2 class="mud-title" data-testid="update-title">{{ title }}</h2>
          <p v-if="name" class="mud-sub" :title="name">{{ name }}</p>
          <p v-if="notice" class="mud-note mud-popover" role="status" :data-testid="backoff ? 'update-backoff' : 'update-stale'">{{ notice }}</p>
        </header>

        <div class="mud-body" data-testid="update-body">
          <p v-if="phase === 'loading'" class="mud-faint" role="status" data-testid="update-loading">{{ t('dev.update.dlg.loading') }}</p>
          <p v-else-if="phase === 'failed'" class="mud-err" role="alert" data-testid="update-failed">{{ error || t('dev.update.dlg.loadFailed') }}</p>

          <template v-else-if="plan">
            <p v-if="held" class="mud-text" data-testid="update-held-note">{{ t('dev.update.held.note') }}</p>
            <p v-if="held && heldLine" class="mud-text" data-testid="update-held-line">{{ heldLine }}</p>
            <p class="mud-text">{{ body }}</p>
            <p v-if="waited && mode !== 'cancel' && mode !== 'skip'" class="mud-faint" data-testid="update-waited">{{ t('dev.update.waited', { d: waited }) }}</p>

            <fieldset v-if="modes.length > 1" class="mud-modes">
              <legend class="mud-legend">{{ t('dev.update.dlg.modeLabel') }}</legend>
              <label v-for="m in modes" :key="m" class="mud-mode" :class="{ on: mode === m }">
                <input type="radio" name="update-mode" :value="m" :checked="mode === m" :disabled="busy || backoff" :data-testid="`update-mode-${m}`" @change="pick(m)" />
                <span>{{ t(modeLabels[m]) }}</span>
              </label>
            </fieldset>

            <template v-if="mode !== 'cancel' && mode !== 'skip'">
              <p v-if="!rows.length" class="mud-text" data-testid="update-no-sessions">{{ t('dev.update.dlg.noSessions') }}</p>
              <template v-else>
                <h3 class="mud-h">{{ t('dev.update.dlg.sessions') }}<b>{{ rows.length }}</b></h3>
                <ul class="mud-list" data-testid="update-list">
                  <li v-for="r in rows" :key="r.sessionId" class="mud-row" data-testid="update-row" :data-activity="r.activity" :data-after="r.afterUpdate">
                    <span class="mud-row-name" :title="nameOf(r)">{{ nameOf(r) }}</span>
                    <span class="mud-row-meta">{{ r.agent }}<span class="mud-act" :class="r.activity">{{ activityText(r) }}</span><span class="mud-after" :class="r.afterUpdate">{{ afterText(r) }}</span></span>
                  </li>
                </ul>
              </template>
              <p v-if="watchingHere" class="mud-note" data-testid="update-yours">{{ t('dev.update.dlg.yours') }}</p>
            </template>
          </template>
          <p v-if="error && phase === 'ready'" class="mud-err" role="alert" data-testid="update-error">{{ error }}</p>
        </div>

        <footer class="mud-acts">
          <button v-if="phase === 'failed' || backoff || (phase === 'ready' && error)" type="button" class="mud-btn" data-testid="update-retry" :disabled="backoff && !retryReady" @click="repreview">{{ t(backoff || staleRetried ? 'dev.update.dlg.repreview' : 'dev.update.dlg.retry') }}</button>
          <button type="button" class="mud-btn" :disabled="busy" data-testid="update-cancel" @click="close">{{ phase === 'failed' ? t('dev.update.dlg.close') : t('common.cancel') }}</button>
          <button v-if="phase !== 'failed' || staleRetried" type="button" class="mud-btn primary" :class="{ danger }" :disabled="!canConfirm" data-autofocus data-testid="update-confirm" @click="confirm">{{ confirmLabel }}</button>
        </footer>
      </section>
    </div>
  </Teleport>
</template>

<style scoped>
.mud-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.mud { box-sizing: border-box; width: min(520px, 100%); max-height: calc(100dvh - 40px); display: flex; flex-direction: column; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 14px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); overflow: hidden; outline: 0; }
.mud-head { position: relative; flex: none; padding: 20px 24px 10px; }
.mud-popover { position: absolute; z-index: 1; top: 100%; inset-inline: 24px; pointer-events: none; }
.mud-title { margin: 0; font-size: 16px; font-weight: 600; overflow-wrap: anywhere; }
.mud-sub { margin: 2px 0 0; font-size: 12.5px; color: var(--ink-faint); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.mud-body { flex: 1 1 auto; min-height: 0; display: flex; flex-direction: column; padding: 4px 24px 8px; overflow-y: auto; overscroll-behavior: contain; }
.mud-text { margin: 0 0 8px; font-size: 13px; line-height: 1.65; color: var(--ink-2); word-break: keep-all; overflow-wrap: anywhere; text-wrap: pretty; }
.mud-faint { margin: 0 0 10px; font-size: 13px; color: var(--ink-faint); }
.mud-note { margin: 0 0 10px; padding: 8px 10px; font-size: 13px; line-height: 1.55; color: var(--ink-2); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; }
.mud-err { margin: 0 0 10px; font-size: 13px; line-height: 1.6; color: var(--vermilion); overflow-wrap: anywhere; }
.mud-h { display: flex; align-items: center; gap: 8px; margin: 4px 0 6px; font-size: 12px; font-weight: 600; color: var(--ink-faint); }
.mud-h b { padding: 0 7px; font-size: 11.5px; line-height: 18px; border-radius: 999px; background: var(--paper-3); color: var(--ink-2); }
/* 会话列表自己滚动：对话很多时只有这一块滚，标题与按钮不动。 */
.mud-list { list-style: none; margin: 0 0 10px; padding: 4px 10px; display: flex; flex-direction: column; gap: 0; min-height: 0; max-height: min(40dvh, 320px); overflow-y: auto; overscroll-behavior: contain; background: var(--paper); border: 1px solid var(--line); border-radius: 10px; }
.mud-row { display: flex; flex-direction: column; gap: 1px; padding: 6px 0; min-width: 0; }
.mud-row + .mud-row { border-top: 1px solid var(--line); }
.mud-row-name { font-size: 13px; line-height: 1.5; color: var(--ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.mud-row-meta { display: flex; flex-wrap: wrap; align-items: baseline; gap: 0 10px; font-size: 12px; line-height: 1.55; color: var(--ink-faint); }
.mud-act.working { color: var(--gold-ink, var(--gold)); }
.mud-after.not_resumed { color: var(--ink-2); }
.mud-modes { margin: 4px 0 10px; padding: 0; border: 0; display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.mud-legend { padding: 0; margin-bottom: 4px; font-size: 12px; font-weight: 600; color: var(--ink-faint); }
.mud-mode { display: flex; align-items: center; gap: 10px; padding: 8px 11px; font-size: 13px; border: 1px solid var(--line); border-radius: 10px; cursor: pointer; min-width: 0; }
.mud-mode.on { border-color: var(--azure); background: var(--paper); }
.mud-mode input { flex: none; }
.mud-acts { flex: none; display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 10px; padding: 12px 24px 18px; border-top: 1px solid var(--line); }
.mud-btn { padding: 8px 16px; font: inherit; font-size: 13px; color: var(--ink-2); background: var(--paper-2); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.mud-btn.primary { color: #fff; background: var(--azure); border-color: var(--azure); }
.mud-btn.primary.danger { background: var(--vermilion); border-color: var(--vermilion); }
.mud-btn:disabled { opacity: .58; cursor: default; }
.mud :focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
@media (max-width: 640px) {
  .mud-mask { align-items: flex-end; padding: 0; }
  .mud { width: 100%; max-height: 88dvh; border-radius: 16px 16px 0 0; }
  .mud-head { padding: 16px 16px 8px; }
  .mud-body { padding: 4px 16px 8px; }
  .mud-list { max-height: 50dvh; }
  .mud-acts { padding: 10px 16px calc(12px + env(safe-area-inset-bottom, 0px)); flex-direction: column-reverse; }
  .mud-btn { width: 100%; padding: 10px 16px; }
}
</style>
