<script setup lang="ts">
// 授权终端弹框：在一台电脑上以管理员身份执行一项操作时，用户在这里输入那台电脑的登录密码。
// 弹框只是终端的一块显示：密码是按键，只经 kite.sendAdminInput 下发——不进草稿库、不写任何存储、不打日志，
// 终端不回显、关闭即销毁。状态行与终端、按钮的位置固定，状态变化只改状态行的文字。
// 外壳写法同 MachineRestartDialog：挂到 body、窄屏从底部升起。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import type { Terminal } from '@xterm/xterm'
import type { FitAddon } from '@xterm/addon-fit'
import { useXtermSurface } from '../composables/useXtermSurface'
import { useTermPrefsStore } from '../stores/termPrefs'
import { useOpPasswordStore } from '../stores/opPassword'
import { getOpPwStatus } from '../api/opPassword'
import { ADMIN_TERMINAL_STATES, adminRunErrorText, adminStatePill, cancelAdminRun, openAdminRun } from '../api/adminRuns'
import { kite } from '../api/ws'
import { locale, t } from '../i18n'
import type { DecisionAccessAdmin } from '../wire/events'

const props = defineProps<{ machineName: string; admin: DecisionAccessAdmin }>()
const emit = defineEmits<{ close: [] }>()

/** 终端固定 12 行：行数不随状态变，列数跟着弹框宽度。 */
const ROWS = 12
const prefs = useTermPrefsStore().prefs
const { termTheme, createSurface } = useXtermSurface()

const host = ref<HTMLElement | null>(null)
const busy = ref(false)
const failure = ref('')
const movedAway = ref(false)
let term: Terminal | null = null
let fit: FitAddon | null = null
let observer: ResizeObserver | null = null
let stopOutput: (() => void) | null = null
let stopDetached: (() => void) | null = null
let lastSeq = -1
let lastCols = 0
let opened = false

const runId = computed(() => props.admin.runId)
const state = computed(() => props.admin.state)
const ended = computed(() => ADMIN_TERMINAL_STATES.includes(state.value))
const typing = computed(() => state.value === 'awaiting_password' && !movedAway.value)
const summary = computed(() => props.admin.summary[locale.value] ?? props.admin.summary.zh ?? props.admin.summary.en ?? '')
const pill = computed(() => adminStatePill(props.admin))

// 状态行永远是一行、始终在：没有任何一种状态会让它消失或换行。
const line = computed(() => {
  if (failure.value) return failure.value
  if (movedAway.value) return t('adminRun.dialog.movedAway')
  if (state.value === 'awaiting_password') return t('adminRun.dialog.line.password')
  if (state.value === 'running' && !props.admin.unreachable) return t('adminRun.dialog.line.running')
  if (ended.value || state.value === 'running') return t(pill.value.key, pill.value.params)
  return t('adminRun.dialog.line.starting')
})
const tone = computed(() => (failure.value ? 'warn' : ended.value ? pill.value.tone : 'info'))

function b64ToBytes(b64: string): Uint8Array {
  const bin = atob(b64)
  const out = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i)
  return out
}

// 把弹框宽度能放下的列数交给终端；行数固定。列数变了才告诉那台电脑。
function layout() {
  if (!term || !fit) return
  let cols = term.cols
  try {
    const dims = fit.proposeDimensions()
    if (dims && Number.isFinite(dims.cols) && dims.cols > 0) cols = dims.cols
  } catch {
    /* 容器还没有尺寸：沿用当前列数 */
  }
  if (cols !== term.cols || term.rows !== ROWS) {
    try {
      term.resize(cols, ROWS)
    } catch {
      /* 渲染器内部异常：下一次尺寸变化再试 */
    }
  }
  if (lastCols && cols !== lastCols) kite.sendAdminResize(runId.value, cols, ROWS)
  lastCols = cols
}

function buildTerminal() {
  if (!host.value) return
  const surface = createSurface({
    fontFamily: prefs.fontFamily,
    fontSize: prefs.fontSize,
    lineHeight: prefs.lineHeight,
    theme: termTheme(prefs.bgColor, false),
    // 屏幕阅读器模式会把终端里的字符复制进页面的另一块可读区域；这里不允许。
    screenReaderMode: false,
  })
  term = surface.term
  fit = surface.fit
  term.resize(80, ROWS)
  term.open(host.value)
  // 手机输入法的联想、自动更正、首字母大写都会学习输入过的字：全部关掉。
  const input = term.textarea
  if (input) {
    input.setAttribute('autocomplete', 'off')
    input.setAttribute('autocorrect', 'off')
    input.setAttribute('autocapitalize', 'off')
    input.setAttribute('spellcheck', 'false')
  }
  // 按键只在等密码时下发；其余时候终端只读，按键直接丢弃。
  term.onData((data) => {
    if (typing.value) kite.sendAdminInput(runId.value, data)
  })
  layout()
  if (typeof ResizeObserver !== 'undefined') {
    observer = new ResizeObserver(() => layout())
    observer.observe(host.value)
  }
  stopOutput = kite.onAdminOutput(runId.value, (o) => {
    if (!term) return
    if (o.reset) {
      term.reset()
      lastSeq = -1
    }
    if (o.seq <= lastSeq) return
    lastSeq = o.seq
    term.write(b64ToBytes(o.data))
  })
  stopDetached = kite.onAdminDetached(runId.value, () => {
    movedAway.value = true
  })
}

async function passOperationPassword(): Promise<boolean> {
  const status = await getOpPwStatus()
  return await useOpPasswordStore().runChallenge(status.hasPin)
}

// 打开授权终端：本连接成为这次申请的查看者。没过操作密码门就先弹操作密码框，通过后只重发一次。
async function openTerminal() {
  failure.value = ''
  try {
    let result = await openAdminRun(runId.value, term?.cols ?? 80, ROWS)
    if (!result.ok && result.code === 'op_password_required') {
      if (!(await passOperationPassword())) {
        emit('close')
        return
      }
      result = await openAdminRun(runId.value, term?.cols ?? 80, ROWS)
    }
    if (!result.ok) failure.value = adminRunErrorText(result.code ?? '', undefined, t('adminRun.err.template_unavailable'))
    else void nextTick(focusTerminal)
  } catch {
    failure.value = t('adminRun.err.template_unavailable')
  }
}

function focusTerminal() {
  try {
    term?.focus()
  } catch {
    /* 终端还没挂上：什么都不做 */
  }
}

// 申请准备好（等你处理）就打开；已经有人在输密码时同样打开，只是把查看者换到这里。每次挂载只开一次。
function maybeOpen() {
  if (opened || ended.value) return
  if (state.value !== 'requested' && state.value !== 'awaiting_password') return
  opened = true
  void openTerminal()
}

async function cancel() {
  if (busy.value) return
  busy.value = true
  try {
    await cancelAdminRun(runId.value)
  } catch {
    /* 结果以状态变化为准：没取消成功状态不会变 */
  } finally {
    busy.value = false
  }
}

function close() {
  emit('close')
}

watch(state, () => maybeOpen())
onMounted(() => {
  buildTerminal()
  maybeOpen()
})
onBeforeUnmount(() => {
  // 弹框关闭（或组件卸载）时告诉 relay 一次；已经被别处接走（收到 detached）就不再发。
  if (opened && !movedAway.value) kite.sendAdminClose(runId.value)
  observer?.disconnect()
  stopOutput?.()
  stopDetached?.()
  term?.dispose()
  term = null
  fit = null
})

defineExpose({ terminal: () => term })
</script>

<template>
  <Teleport to="body">
    <div class="ad-mask" data-testid="admin-terminal-dialog">
      <section class="ad" role="dialog" aria-modal="true" :aria-label="t('adminRun.dialog.title', { machine: machineName })">
        <header class="ad-head">
          <h2 class="ad-title">{{ t('adminRun.dialog.title', { machine: machineName }) }}</h2>
          <p class="ad-sub" :title="summary" data-testid="admin-dialog-summary">{{ summary }}</p>
        </header>
        <div class="ad-body">
          <div class="ad-term" data-testid="admin-terminal" @click="focusTerminal">
            <div ref="host" class="ad-host"></div>
          </div>
          <p class="ad-line" :data-tone="tone" role="status" data-testid="admin-line"><i class="ad-dot" aria-hidden="true"></i><span class="ad-line-t">{{ line }}</span></p>
          <p class="ad-transit" data-testid="admin-transit">{{ t('adminRun.dialog.transit') }}</p>
        </div>
        <footer class="ad-acts">
          <button type="button" class="ad-btn" :class="{ 'ad-off': ended }" :disabled="busy || ended" :tabindex="ended ? -1 : 0" :aria-hidden="ended || undefined" data-testid="admin-cancel" @click="cancel">{{ t('adminRun.dialog.cancel') }}</button>
          <button type="button" class="ad-btn primary" data-testid="admin-close" @click="close">{{ t('adminRun.dialog.close') }}</button>
        </footer>
      </section>
    </div>
  </Teleport>
</template>

<style scoped>
.ad-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.ad { box-sizing: border-box; width: min(640px, 100%); max-height: calc(100dvh - 40px); display: flex; flex-direction: column; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 14px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); overflow: hidden; }
.ad-head { flex: none; padding: 20px 24px 10px; }
.ad-title { margin: 0; font-size: 16px; font-weight: 600; overflow-wrap: anywhere; }
.ad-sub { margin: 2px 0 0; min-height: 1.5em; font-size: 12.5px; color: var(--ink-faint); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ad-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 4px 24px 8px; overscroll-behavior: contain; }
/* 终端固定 12 行的高度：行高 17px × 12 + 上下内边距。 */
.ad-term { box-sizing: border-box; height: 220px; padding: 8px; overflow: hidden; background: var(--paper); border: 1px solid var(--line); border-radius: 10px; }
.ad-host { width: 100%; height: 100%; overflow: hidden; }
/* 状态行：始终一行、高度固定，文字长了省略，不换行。 */
.ad-line { display: flex; align-items: center; gap: 8px; height: 22px; margin: 10px 0 2px; font-size: 13px; color: var(--ink-2); }
.ad-line-t { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ad-dot { flex: none; width: 8px; height: 8px; border-radius: 50%; background: var(--azure); }
.ad-line[data-tone='done'] .ad-dot { background: var(--teal-ink); }
.ad-line[data-tone='warn'] .ad-dot { background: var(--gold-ink); }
.ad-line[data-tone='muted'] .ad-dot { background: var(--ink-faint); }
.ad-transit { margin: 0 0 8px; min-height: 1.6em; font-size: 12px; line-height: 1.6; color: var(--ink-faint); }
.ad-acts { flex: none; display: flex; justify-content: flex-end; gap: 10px; padding: 12px 24px 18px; border-top: 1px solid var(--line); }
.ad-btn { padding: 8px 16px; font: inherit; font-size: 13px; color: var(--ink-2); background: var(--paper-2); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.ad-btn.primary { color: #fff; background: var(--azure); border-color: var(--azure); }
.ad-btn:disabled { opacity: .58; cursor: default; }
/* 结束后「取消执行」位置留空：留着占位，不让「关闭」挪位置。 */
.ad-btn.ad-off { visibility: hidden; }
.ad :focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
@media (max-width: 600px) {
  .ad-mask { align-items: flex-end; padding: 0; }
  .ad { width: 100%; max-height: 92dvh; border-radius: 16px 16px 0 0; }
  .ad-head { padding: 16px 16px 8px; }
  .ad-body { padding: 4px 16px 8px; }
  .ad-acts { padding: 10px 16px calc(12px + env(safe-area-inset-bottom, 0px)); }
}
</style>
