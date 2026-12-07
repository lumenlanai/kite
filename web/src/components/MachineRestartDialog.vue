<script setup lang="ts">
// 重启接入程序：先预览会断开什么，再确认。设备页、行动「设备」页签、左栏机器菜单共用这一个弹框，
// 预览与确认走 restart-plan / planToken 那条冻结的接口（api/machine）。
// 能远程重启：首行给结论「将断开 N 个会话，其中 M 个无法保证恢复上下文」，明细默认收起，展开后按
// 「可恢复 / 无法保证恢复」两组列出，每行只放 会话名 · 智能体；标题与按钮固定，列表区内部滚动。
// 不能远程重启（电脑连不上，或云鸢版本太旧）：不给重启按钮，只给要在这台电脑上执行的命令。
// 确认之后的进度（正在重启… → 已重新连上）由 stores/machineRestart 记，机器行上显示。
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import CopyButton from './CopyButton.vue'
import { confirmMachineRestart, previewMachineRestart, type MachineRestartDispatch, type MachineRestartPlan } from '../api/machine'
import { useMachineRestartStore } from '../stores/machineRestart'
import { listTime } from '../views/actionCenter/timeText'
import { t, tn } from '../i18n'

const props = defineProps<{ machineId: string; label: string }>()
const emit = defineEmits<{ close: []; dispatched: [MachineRestartDispatch] }>()
const runs = useMachineRestartStore()

const phase = ref<'loading' | 'ready' | 'failed'>('loading')
const plan = ref<MachineRestartPlan | null>(null)
const mode = ref<'now' | 'drain'>('now')
const busy = ref(false)
const error = ref('')
const key = ref('')
const root = ref<HTMLElement | null>(null)
const expanded = ref(false)
const peek = ref('')
const remoteOpen = ref(false)
let generation = 0

const manual = computed(() => plan.value?.method === 'manual')
const sessions = computed(() => plan.value?.sessions ?? [])
const restorable = computed(() => sessions.value.filter((s) => s.resumable))
const unrestorable = computed(() => sessions.value.filter((s) => !s.resumable))
const groups = computed(() => [
  { id: 'restorable', rows: restorable.value, label: 'restart.groupRestorable' as const },
  { id: 'unrestorable', rows: unrestorable.value, label: 'restart.groupUnrestorable' as const },
])
const hosted = computed(() => plan.value?.hostedActions ?? [])
const remoteCmds = computed(() => plan.value?.activeRemoteCommands ?? [])
const pending = computed(() => !!plan.value?.pendingRestartId)
const summary = computed(() =>
  unrestorable.value.length
    ? tn('restart.summary', sessions.value.length, { m: unrestorable.value.length })
    : tn('restart.summaryAllOk', sessions.value.length),
)
const manualIntro = computed(() => {
  const reason = plan.value?.reason
  if (reason === 'machine_offline') return t('restart.manualOffline')
  if (reason === 'restart_plan_unsupported') return t('restart.manualOld')
  if (reason === 'restart_audit_unavailable') return t('restart.manualSyncing')
  return t('restart.manualOther') // 没见过的原因码：不露码，给通用说法
})
const canConfirm = computed(() => phase.value === 'ready' && !manual.value && !!plan.value?.planToken && !busy.value)
const nameOf = (s: { title?: string }) => s.title?.trim() || t('restart.unnamed')

async function load() {
  const mine = ++generation
  phase.value = 'loading'
  error.value = ''
  plan.value = null
  expanded.value = false
  remoteOpen.value = false
  peek.value = ''
  try {
    const p = await previewMachineRestart(props.machineId)
    if (mine !== generation) return
    plan.value = p
    key.value = crypto.randomUUID()
    mode.value = 'now'
    phase.value = 'ready'
    void nextTick(() => root.value?.querySelector<HTMLElement>('[data-autofocus]')?.focus())
  } catch (e) {
    if (mine !== generation) return
    error.value = (e as Error).message
    phase.value = 'failed'
  }
}

async function confirm() {
  const p = plan.value
  if (!canConfirm.value || !p?.planToken) return
  busy.value = true
  error.value = ''
  try {
    const out = await confirmMachineRestart(props.machineId, { planToken: p.planToken, mode: mode.value, idempotencyKey: key.value })
    runs.begin(props.machineId, mode.value, out)
    emit('dispatched', out)
    emit('close')
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    busy.value = false
  }
}

async function cancelPending() {
  busy.value = true
  error.value = ''
  try {
    await runs.cancelDrain(props.machineId)
    emit('close')
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    busy.value = false
  }
}

// 会话名单行省略；悬停看全名（title），触屏长按在列表下方给出完整名称。
let pressTimer: ReturnType<typeof setTimeout> | undefined
function pressStart(e: PointerEvent, name: string) {
  if (e.pointerType !== 'touch') return
  clearTimeout(pressTimer)
  pressTimer = setTimeout(() => { peek.value = name }, 450)
}
function pressEnd() {
  clearTimeout(pressTimer)
}

function close() {
  if (busy.value) return
  emit('close')
}
function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape') close()
}
onMounted(() => {
  window.addEventListener('keydown', onKey)
  void load()
})
onBeforeUnmount(() => {
  generation++
  clearTimeout(pressTimer)
  window.removeEventListener('keydown', onKey)
})
</script>

<template>
  <!-- 挂到 body：行动页等祖先带动画 / 变换时，position:fixed 会按那个祖先算，弹框的标题和按钮就会滚出视口。 -->
  <Teleport to="body">
  <div class="rd-mask" data-testid="restart-dialog" @click.self="close">
    <section ref="root" class="rd" role="dialog" aria-modal="true" :aria-label="manual ? t('restart.manualTitle') : t('fleet.restart.dialogTitle')" :aria-busy="phase === 'loading'">
      <header class="rd-head">
        <h2 class="rd-title">{{ manual ? t('restart.manualTitle') : t('fleet.restart.dialogTitle') }}</h2>
        <p v-if="label" class="rd-sub" :title="label" data-testid="restart-label">{{ label }}</p>
      </header>

      <div class="rd-body" data-testid="restart-body">
        <p v-if="phase === 'loading'" class="rd-faint" role="status" data-testid="restart-loading">{{ t('restart.loading') }}</p>

        <p v-else-if="phase === 'failed'" class="rd-err" role="alert" data-testid="restart-failed">{{ error || t('restart.loadFailed') }}</p>

        <template v-else-if="plan && manual">
          <div data-testid="restart-manual">
            <p class="rd-text">{{ manualIntro }}</p>
            <p class="rd-text">{{ t('restart.manualAsk') }}</p>
          </div>
          <ul v-if="plan.manualSteps.length" class="rd-steps">
            <li v-for="s in plan.manualSteps" :key="s.os" data-testid="restart-step">
              <span class="rd-os">{{ s.label }}</span>
              <code class="rd-cmd">{{ s.cmd }}</code>
              <CopyButton :text="s.cmd" />
            </li>
          </ul>
          <p v-else class="rd-faint">{{ t('restart.stepsNone') }}</p>
        </template>

        <template v-else-if="plan">
          <p v-if="pending" class="rd-note" role="status" data-testid="restart-pending">{{ t('restart.pending') }}</p>

          <p v-if="sessions.length" class="rd-summary" data-testid="restart-summary">{{ summary }}</p>
          <p v-else class="rd-text" data-testid="restart-no-sessions">{{ t('restart.noSessions') }}</p>
          <p class="rd-text" data-testid="restart-idle">{{ t('restart.idleToo') }}</p>
          <div v-if="remoteCmds.length" class="rd-text" data-testid="restart-remote-commands">
            <span data-testid="restart-remote-count">{{ tn('restart.remoteCommands', remoteCmds.length) }}</span>
            <button type="button" class="rd-link" :aria-expanded="remoteOpen" data-testid="restart-remote-toggle" @click="remoteOpen = !remoteOpen">{{ remoteOpen ? t('restart.remoteHide') : t('restart.remoteShow') }}</button>
            <ul v-if="remoteOpen" class="rd-remote" data-testid="restart-remote-list">
              <li v-for="c in remoteCmds" :key="c.id" data-testid="restart-remote-row"><span class="rd-row-name" :title="c.summary || t('restart.remoteUnnamed')">{{ c.summary || t('restart.remoteUnnamed') }}</span><span v-if="c.startedAt" class="rd-row-agent">&nbsp;·&nbsp;{{ listTime(c.startedAt) }}</span></li>
            </ul>
          </div>
          <p class="rd-text" data-testid="restart-auto-back">{{ t('restart.autoBack') }}</p>

          <template v-if="sessions.length">
            <button type="button" class="rd-toggle" :aria-expanded="expanded" aria-controls="rd-details" data-testid="restart-details-toggle" @click="expanded = !expanded">
              <i class="rd-caret" :class="{ open: expanded }" aria-hidden="true"></i>{{ expanded ? t('restart.detailsHide') : t('restart.detailsShow') }}
            </button>
            <div v-if="expanded" id="rd-details" class="rd-details" data-testid="restart-details">
              <template v-for="g in groups" :key="g.id">
                <section v-if="g.rows.length" class="rd-group" :data-testid="`restart-group-${g.id}`">
                  <h3 class="rd-group-h">{{ t(g.label, { n: g.rows.length }) }}</h3>
                  <ul class="rd-rows">
                    <li
                      v-for="s in g.rows" :key="s.id" class="rd-row" data-testid="restart-row"
                      @pointerdown="pressStart($event, nameOf(s))" @pointerup="pressEnd" @pointercancel="pressEnd" @pointerleave="pressEnd" @contextmenu.prevent="peek = nameOf(s)"
                    >
                      <span class="rd-row-name" :title="nameOf(s)">{{ nameOf(s) }}</span>
                      <span class="rd-row-agent">&nbsp;·&nbsp;{{ s.agent }}</span>
                    </li>
                  </ul>
                </section>
              </template>
              <p v-if="peek" class="rd-peek" role="status" data-testid="restart-peek">{{ t('restart.peek', { name: peek }) }}</p>
            </div>
          </template>

          <ul v-if="hosted.length" class="rd-hosted" data-testid="restart-hosted">
            <li v-for="a in hosted" :key="a.id">{{ t('fleet.restart.hosted', { action: a.codename || t('fleet.restart.unnamedAction') }) }}</li>
          </ul>

          <fieldset v-if="sessions.length" class="rd-modes">
            <label class="rd-mode" :class="{ on: mode === 'now' }">
              <input v-model="mode" type="radio" name="restart-mode" value="now" data-testid="restart-mode-now" data-autofocus />
              <span><b>{{ t('restart.modeNow') }}</b><small>{{ t('restart.modeNowHint') }}</small></span>
            </label>
            <label class="rd-mode" :class="{ on: mode === 'drain' }">
              <input v-model="mode" type="radio" name="restart-mode" value="drain" data-testid="restart-mode-drain" />
              <span><b>{{ t('restart.modeDrain') }}</b><small>{{ t('restart.modeDrainHint') }}</small></span>
            </label>
          </fieldset>
          <p v-if="error" class="rd-err" role="alert" data-testid="restart-error">{{ error }}</p>
        </template>
      </div>

      <footer class="rd-acts">
        <button v-if="phase === 'failed' || (plan && !manual && error)" type="button" class="rd-btn" data-testid="restart-retry" @click="load">{{ t('restart.retry') }}</button>
        <button v-if="plan && !manual && pending" type="button" class="rd-btn" :disabled="busy" data-testid="restart-cancel-pending" @click="cancelPending">{{ t('restart.cancelPending') }}</button>
        <button type="button" class="rd-btn" :disabled="busy" data-testid="restart-cancel" @click="close">{{ manual || phase === 'failed' ? t('common.close') : t('common.cancel') }}</button>
        <button v-if="plan && !manual" type="button" class="rd-btn primary" :disabled="!canConfirm" data-testid="restart-confirm" :data-autofocus="sessions.length ? undefined : ''" @click="confirm">{{ busy ? t('restart.confirming') : t('fleet.restart.dialogConfirm') }}</button>
      </footer>
    </section>
  </div>
  </Teleport>
</template>

<style scoped>
.rd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.rd { box-sizing: border-box; width: min(520px, 100%); max-height: calc(100dvh - 40px); display: flex; flex-direction: column; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 14px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); overflow: hidden; }
.rd-head { flex: none; padding: 20px 24px 10px; }
.rd-title { margin: 0; font-size: 16px; font-weight: 600; overflow-wrap: anywhere; }
.rd-sub { margin: 2px 0 0; font-size: 12.5px; color: var(--ink-faint); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.rd-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 4px 24px 8px; overscroll-behavior: contain; }
/* 中文按短语折行（只在标点处断，不把「重启」拆开），实在放不下才在任意处断；拉丁文照常按词。 */
.rd-text { margin: 0 0 8px; font-size: 13px; line-height: 1.65; color: var(--ink-2); word-break: keep-all; overflow-wrap: anywhere; text-wrap: pretty; }
.rd-summary { margin: 0 0 6px; font-size: 14px; font-weight: 600; line-height: 1.55; color: var(--ink); overflow-wrap: anywhere; }
.rd-faint { margin: 0 0 10px; font-size: 13px; color: var(--ink-faint); }
.rd-note { margin: 0 0 12px; padding: 8px 10px; font-size: 13px; line-height: 1.55; color: var(--ink-2); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; }
.rd-err { margin: 0 0 10px; font-size: 13px; line-height: 1.6; color: var(--vermilion); overflow-wrap: anywhere; }
.rd-toggle { display: inline-flex; align-items: center; gap: 6px; margin: 0 0 8px; padding: 2px 0; font: inherit; font-size: 13px; color: var(--azure); background: none; border: 0; cursor: pointer; }
.rd-caret { width: 6px; height: 6px; border-right: 1.5px solid currentColor; border-bottom: 1.5px solid currentColor; transform: rotate(-45deg); transition: transform .15s; }
.rd-caret.open { transform: rotate(45deg); }
.rd-details { margin: 0 0 10px; padding: 8px 10px; background: var(--paper); border: 1px solid var(--line); border-radius: 10px; min-width: 0; max-height: min(18dvh, 160px); overflow-y: auto; overscroll-behavior: contain; }
.rd-group + .rd-group { margin-top: 10px; }
.rd-group-h { margin: 0 0 4px; font-size: 12px; font-weight: 600; color: var(--ink-faint); }
.rd-rows { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 3px; }
.rd-row { display: flex; align-items: baseline; min-width: 0; font-size: 13px; line-height: 1.55; color: var(--ink-2); -webkit-touch-callout: none; user-select: none; }
.rd-row-name { flex: 0 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink); }
.rd-row-agent { flex: none; color: var(--ink-faint); font-size: 12.5px; }
.rd-link { margin-left: 8px; padding: 0; font: inherit; color: var(--azure); background: none; border: 0; cursor: pointer; text-decoration: underline; text-underline-offset: 2px; }
.rd-remote { list-style: none; margin: 6px 0 0; padding: 0; display: flex; flex-direction: column; gap: 3px; max-height: 96px; overflow-y: auto; }
.rd-remote li { display: flex; align-items: baseline; min-width: 0; font-size: 13px; line-height: 1.55; }
.rd-peek { margin: 8px 0 0; padding-top: 6px; border-top: 1px dashed var(--line); font-size: 12.5px; line-height: 1.55; color: var(--ink-2); overflow-wrap: anywhere; }
.rd-hosted, .rd-steps { list-style: none; margin: 0 0 12px; padding: 0; display: flex; flex-direction: column; gap: 6px; }
.rd-hosted li { font-size: 13px; line-height: 1.6; color: var(--ink-2); overflow-wrap: anywhere; }
.rd-modes { margin: 4px 0 8px; padding: 0; border: 0; display: flex; flex-direction: column; gap: 8px; min-width: 0; }
.rd-mode { display: flex; align-items: flex-start; gap: 10px; padding: 9px 11px; border: 1px solid var(--line); border-radius: 10px; cursor: pointer; min-width: 0; }
.rd-mode.on { border-color: var(--azure); background: var(--paper); }
.rd-mode input { margin-top: 3px; flex: none; }
.rd-mode span { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
.rd-mode b { font-size: 13px; font-weight: 600; }
.rd-mode small { font-size: 12px; line-height: 1.5; color: var(--ink-2); }
/* 三行共用一套列宽（主持转用户 v5 评审 C）：系统名一列定宽，命令框左边缘上下对齐；
   系统名与复制钮都贴命令框第一行，命令折成多行时也不往下漂。 */
.rd-steps li { display: grid; grid-template-columns: 4.75em minmax(0, 1fr) auto; align-items: start; gap: 4px 10px; }
.rd-os { font-size: 12px; line-height: 1.55; color: var(--ink-2); padding-top: 5px; white-space: nowrap; }
.rd-steps :deep(button) { margin-top: 1px; }
.rd-cmd { min-width: 0; padding: 4px 14px 4px 8px; font: 12px/1.55 ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 6px; overflow-wrap: anywhere; white-space: pre-wrap; }
.rd-acts { flex: none; display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 10px; padding: 12px 24px 18px; border-top: 1px solid var(--line); }
.rd-btn { padding: 8px 16px; font: inherit; font-size: 13px; color: var(--ink-2); background: var(--paper-2); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.rd-btn.primary { color: #fff; background: var(--azure); border-color: var(--azure); }
.rd-btn:disabled { opacity: .58; cursor: default; }
.rd :focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
@media (max-width: 600px) {
  .rd-mask { align-items: flex-end; padding: 0; }
  .rd { width: 100%; max-height: 88dvh; border-radius: 16px 16px 0 0; }
  .rd-head { padding: 16px 16px 8px; }
  .rd-body { padding: 4px 16px 8px; }
  .rd-acts { padding: 10px 16px calc(12px + env(safe-area-inset-bottom, 0px)); }
}
</style>
