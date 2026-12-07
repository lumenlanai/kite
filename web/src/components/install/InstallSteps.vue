<script setup lang="ts">
// 「添加电脑」的共用内容：系统切换、分步命令、有效期行、接入状态条。
// 单人版弹框、空设备页、团队版弹框三处都用它，调用方只传数据。
//   · 命令框随内容完整展开（自动换行、框内不滚动），复制钮贴在框右上角；滚动只发生在外层弹框主体。
//   · 状态条经 Teleport 放进弹框底部固定区；空设备页（embedded）就地显示。
//   · 提示（复制气泡、「怎么排查」浮层）都是浮在上面的，出现和消失不改变任何区块的位置与高度。
import { computed, inject, ref, watch } from 'vue'
import AnchoredPopover from '../AnchoredPopover.vue'
import { t, type MessageKey } from '../../i18n'
import type { EnrollProgress, EnrollProgressState, InstallOS } from '../../api/onboard'
import { isClaimedState, isUnusableState } from '../../composables/useEnrollProgress'
import { INSTALL_STATUS_TARGET, type InstallStep } from './installSteps'

const props = defineProps<{
  steps: InstallStep[]
  /** 有效期那一行左边的文字；空串 = 不显示。 */
  validityText: string
  regenerateDisabled: boolean
  generating: boolean
  progress: EnrollProgress | null
  /** 连续查不到进度：状态条换成「暂时查不到进度」。 */
  progressError: boolean
  /** 签发失败：整个命令区换成这段错误加重试。 */
  error?: string
  /** 空设备页：状态条就地显示，不进弹框底部。 */
  embedded?: boolean
}>()
const os = defineModel<InstallOS>('os', { required: true })
const emit = defineEmits<{ regenerate: []; view: [machineId: string] }>()

const OS_TABS: { id: InstallOS; label: string }[] = [
  { id: 'macos', label: 'macOS' },
  { id: 'linux', label: 'Linux' },
  { id: 'windows', label: 'Windows' },
]

// ── 当前显示哪一态（状态本身由服务端推导，这里只翻译成显示）──
const state = computed<EnrollProgressState | 'generating'>(() => (props.generating ? 'generating' : (props.progress?.state ?? 'waiting')))
const used = computed(() => state.value !== 'generating' && isClaimedState(state.value))
const unusable = computed(() => state.value !== 'generating' && isUnusableState(state.value))

// 有信任步骤才给步骤编号；还没拿到命令时先放一个空的安装步骤占位。
const numbered = computed(() => props.steps.some((s) => s.kind === 'trust'))
const shownSteps = computed<InstallStep[]>(() => (props.steps.length ? props.steps : [{ kind: 'install', command: '' }]))

// 命令框高度按最近一次见到的命令全文留着：命令变成「已用过 / 请先重新生成」、重新生成中，框都不缩，
// 它下面的有效期行、底部状态条不跟着动（提示前后布局不变）。
const lastCommand = ref<Record<string, string>>({})
watch(
  [() => props.steps, os],
  () => {
    for (const s of props.steps) if (s.command) lastCommand.value[`${s.kind}:${os.value}`] = s.command
  },
  { immediate: true, deep: true },
)
const sizeText = (s: InstallStep) => s.command || lastCommand.value[`${s.kind}:${os.value}`] || ''

function boxText(s: InstallStep): string {
  if (s.kind === 'install') {
    if (props.generating) return t('addComputer.generating')
    if (used.value) return t('addComputer.used')
    if (unusable.value) return t('addComputer.unusable')
  }
  return s.command || t('addComputer.generating')
}
const isCommand = (s: InstallStep) => !!s.command && boxText(s) === s.command

function stepTitle(s: InstallStep, i: number): string {
  const name = t(s.kind === 'trust' ? 'addComputer.step.trust' : 'addComputer.step.install')
  return numbered.value ? `${i + 1} · ${name}` : name
}
const trustText = computed(() => t(`addComputer.trust.${os.value}` as MessageKey))
const HELP_KEYS: MessageKey[] = ['addComputer.help.status', 'addComputer.help.reconnect']
function whereText(s: InstallStep, i: number): string {
  if (s.kind === 'install' && i > 0) return t('addComputer.where.same')
  return t(`addComputer.where.${os.value}` as MessageKey)
}

// ── 复制（气泡浮在命令框上方，不占位）──
const copiedKey = ref('')
let copiedTimer: ReturnType<typeof setTimeout> | undefined
function copy(text: string, key: string) {
  if (!text) return
  if (typeof navigator !== 'undefined' && navigator.clipboard) void navigator.clipboard.writeText(text).catch(() => {})
  copiedKey.value = key
  clearTimeout(copiedTimer)
  copiedTimer = setTimeout(() => (copiedKey.value = ''), 1400)
}

// ── 状态条 ──
type Tone = 'idle' | 'busy' | 'ok' | 'warn'
const NAME_MARK = ''
const status = computed<{ tone: Tone; key: MessageKey; action: '' | 'view' | 'help'; named: boolean }>(() => {
  if (props.progressError) return { tone: 'idle', key: 'addComputer.status.unreachable', action: '', named: false }
  const s = state.value
  const name = !!props.progress?.machineName
  switch (s) {
    case 'installing':
      return { tone: 'busy', key: 'addComputer.status.installing', action: '', named: false }
    case 'connecting':
      return { tone: 'busy', key: 'addComputer.status.connecting', action: '', named: false }
    case 'connected':
      return { tone: 'ok', key: name ? 'addComputer.status.connected' : 'addComputer.status.connectedNoName', action: name && props.progress?.machineId ? 'view' : '', named: name }
    case 'offline':
      return { tone: 'warn', key: name ? 'addComputer.status.offline' : 'addComputer.status.offlineNoName', action: name && props.progress?.machineId ? 'view' : '', named: name }
    case 'stalled':
      return { tone: 'warn', key: 'addComputer.status.stalled', action: 'help', named: false }
    case 'expired':
    case 'replaced':
    case 'revoked':
    case 'exhausted':
      return { tone: 'warn', key: `addComputer.status.${s}` as MessageKey, action: '', named: false }
    default:
      return { tone: 'idle', key: 'addComputer.status.waiting', action: '', named: false }
  }
})
// 机器名单独成一段（自己省略号截断），前后的话完整显示。
const statusParts = computed(() => {
  const text = t(status.value.key, { name: NAME_MARK })
  const at = text.indexOf(NAME_MARK)
  return at < 0 ? { before: text, after: '' } : { before: text.slice(0, at), after: text.slice(at + 1) }
})

const hosted = inject(INSTALL_STATUS_TARGET, null)
const teleportTo = computed(() => (!props.embedded && hosted?.value ? hosted.value : 'body'))
const teleportOff = computed(() => props.embedded || !hosted?.value)

// ── 「怎么排查」浮层 ──
const helpOpen = ref(false)
const helpAnchor = ref<HTMLElement | null>(null)
type HelpCmd = 'status' | 'logout' | 'uninstall'
const daemon = computed(() => (os.value === 'windows' ? '& "$env:LOCALAPPDATA\\Kite\\bin\\kite-daemon.exe"' : 'kite-daemon'))
const helpCommand = (c: HelpCmd) => `${daemon.value} ${c === 'uninstall' ? 'service uninstall' : c}`
function helpSegments(key: MessageKey): { text: string; cmd: HelpCmd | '' }[] {
  return t(key)
    .split(/(\{(?:status|logout|uninstall)\})/)
    .filter(Boolean)
    .map((p) => {
      const m = /^\{(status|logout|uninstall)\}$/.exec(p)
      return m ? { text: '', cmd: m[1] as HelpCmd } : { text: p, cmd: '' }
    })
}
</script>

<template>
  <div class="is" data-testid="install-steps">
    <div v-if="error" class="is-err" data-testid="install-error">
      <button type="button" class="is-retry" :disabled="generating" @click="emit('regenerate')">
        {{ generating ? t('onboard.gen.loading') : t('onboard.gen.retry') }}
      </button>
      <span class="is-err-text">{{ error }}</span>
    </div>

    <template v-else>
      <div class="is-tabs" role="tablist">
        <button
          v-for="tab in OS_TABS"
          :key="tab.id"
          type="button"
          role="tab"
          class="is-tab"
          :class="{ on: os === tab.id }"
          :aria-selected="os === tab.id"
          @click="os = tab.id"
        >
          {{ tab.label }}
        </button>
      </div>

      <section v-for="(s, i) in shownSteps" :key="s.kind" class="is-step" :data-kind="s.kind" data-testid="install-step">
        <h4 class="is-title" data-testid="install-step-title">{{ stepTitle(s, i) }}</h4>
        <p class="is-where">{{ whereText(s, i) }}</p>
        <div class="is-box" data-testid="install-box">
          <div class="is-cmdwrap">
            <code class="is-cmd mono ghost" aria-hidden="true">{{ sizeText(s) }}</code>
            <code class="is-cmd mono" data-testid="install-cmd">{{ boxText(s) }}</code>
          </div>
          <button type="button" class="is-copy" data-testid="install-copy" :disabled="!isCommand(s)" @click="copy(s.command, s.kind)">
            {{ t('addComputer.copy') }}
          </button>
          <span v-if="copiedKey === s.kind" class="is-bubble" role="status" data-testid="install-bubble">{{ t('addComputer.copied') }}</span>
        </div>
        <p v-if="s.kind === 'trust'" class="is-trust">{{ trustText }}</p>
      </section>

      <div class="is-validity" data-testid="install-validity">
        <span class="is-validity-text">{{ validityText }}</span>
        <button
          type="button"
          class="is-regen"
          data-testid="install-regenerate"
          :disabled="regenerateDisabled || generating"
          :title="t('onboard.code.regenerateTip')"
          @click="emit('regenerate')"
        >
          {{ t('onboard.code.regenerate') }}
        </button>
      </div>

      <Teleport :to="teleportTo" :disabled="teleportOff">
        <div class="is-status" :class="{ inline: teleportOff }" :data-tone="status.tone" :data-state="state" role="status" data-testid="install-status">
          <span class="is-dot" :class="status.tone" aria-hidden="true">{{ status.tone === 'ok' ? '✓' : '' }}</span>
          <p class="is-st-text" data-testid="install-status-text">
            {{ statusParts.before }}<span v-if="status.named" class="is-name">{{ progress?.machineName }}</span>{{ statusParts.after }}
            <button v-if="status.action === 'view'" type="button" class="is-link" @click="emit('view', progress?.machineId ?? '')">
              {{ t('addComputer.status.view') }}
            </button>
            <button v-else-if="status.action === 'help'" ref="helpAnchor" type="button" class="is-link" @click="helpOpen = !helpOpen">
              {{ t('addComputer.status.help') }}
            </button>
          </p>
        </div>
      </Teleport>
    </template>

    <AnchoredPopover :open="helpOpen" :anchor="helpAnchor" :width="340" placement="top-start" role="dialog" :label="t('addComputer.status.help')" testid="install-help" @close="helpOpen = false">
      <div class="is-help">
        <p class="is-help-body">{{ t('addComputer.help.body') }}</p>
        <p v-for="key in HELP_KEYS" :key="key" class="is-help-row">
          <template v-for="(seg, i) in helpSegments(key)" :key="i">
            <span v-if="!seg.cmd">{{ seg.text }}</span>
            <span v-else class="is-help-cmd">
              <code class="mono">{{ helpCommand(seg.cmd) }}</code>
              <button type="button" class="is-copy sm" @click="copy(helpCommand(seg.cmd), `help-${seg.cmd}`)">{{ t('addComputer.copy') }}</button>
              <span v-if="copiedKey === `help-${seg.cmd}`" class="is-bubble" role="status">{{ t('addComputer.copied') }}</span>
            </span>
          </template>
        </p>
      </div>
    </AnchoredPopover>
  </div>
</template>

<style scoped>
.is {
  min-width: 0;
}
.is-tabs {
  display: flex;
  gap: 4px;
  border-bottom: 1px solid var(--line);
}
.is-tab {
  font-size: 13px;
  color: var(--ink-2);
  background: none;
  border: none;
  border-bottom: 2px solid transparent;
  padding: 7px 13px;
  cursor: pointer;
  font-family: inherit;
}
.is-tab.on {
  color: var(--ink);
  font-weight: 600;
  border-bottom-color: var(--azure);
}

.is-step {
  margin-top: 16px;
}
.is-title {
  font-size: 13.5px;
  font-weight: 600;
  color: var(--ink);
  margin: 0 0 4px;
}
.is-where {
  font-size: 12.5px;
  line-height: 1.55;
  color: var(--ink-2);
  margin: 0 0 8px;
}
/* 命令框：文字完整展开（自动换行，框内不滚动），复制钮贴在右上角、与文字并排。 */
.is-box {
  position: relative;
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  align-items: start;
  gap: 10px;
  padding: 6px 8px 6px 12px;
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 8px;
}
.is-cmdwrap {
  display: grid;
  min-width: 0;
}
.is-cmdwrap > .is-cmd {
  grid-area: 1 / 1;
}
.is-cmd.ghost {
  visibility: hidden;
}
.is-cmd {
  min-width: 0;
  font-size: 12.5px;
  line-height: 1.55;
  color: var(--cmd-ink);
  white-space: pre-wrap;
  overflow-wrap: anywhere;
  word-break: break-all;
  padding: 3px 0;
}
.is-copy {
  align-self: start;
  font-size: 11.5px;
  color: var(--azure);
  background: var(--paper-2);
  border: 1px solid var(--azure-soft);
  border-radius: 7px;
  padding: 3px 11px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.is-copy.sm {
  margin-left: 6px;
  padding: 1px 8px;
}
.is-copy:hover:not(:disabled) {
  background: var(--azure-wash);
}
.is-copy:disabled {
  opacity: 0.55;
  cursor: not-allowed;
}
/* 复制气泡：浮在命令框右上角上方，不占位。 */
.is-bubble {
  position: absolute;
  right: 8px;
  bottom: calc(100% + 4px);
  z-index: 1;
  font-size: 11.5px;
  line-height: 1;
  color: var(--paper-2);
  background: var(--ink);
  border-radius: 6px;
  padding: 5px 9px;
  white-space: nowrap;
  pointer-events: none;
}
.is-trust {
  font-size: 12px;
  line-height: 1.55;
  color: var(--ink-faint);
  margin: 6px 0 0;
}

/* 有效期行：定高，两个控件任何状态都在。 */
.is-validity {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  height: 36px;
  margin-top: 10px;
}
.is-validity-text {
  min-width: 0;
  font-size: 12px;
  line-height: 1.4;
  color: var(--ink-2);
}
.is-regen {
  flex: none;
  font-size: 12px;
  color: var(--azure);
  background: none;
  border: 1px solid var(--azure-soft);
  border-radius: 6px;
  padding: 2px 10px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.is-regen:hover:not(:disabled) {
  background: var(--azure-wash);
}
.is-regen:disabled {
  opacity: 0.55;
  cursor: not-allowed;
}

/* 状态条：定高两行；文字里的链接跟在句末一起换行。 */
.is-status {
  box-sizing: border-box;
  display: flex;
  align-items: center;
  gap: 8px;
  height: 38px;
  min-width: 0;
  font-size: 12.5px;
}

.is-status.inline {
  height: 42px;
  margin-top: 10px;
  padding: 0 12px;
  border: 1px solid var(--line);
  border-radius: 8px;
  background: var(--paper);
}
.is-dot {
  flex: none;
  width: 14px;
  height: 14px;
  box-sizing: border-box;
  border-radius: 999px;
  border: 1.5px solid var(--ink-faint);
  font-size: 10px;
  line-height: 11px;
  text-align: center;
  color: var(--on-accent);
}
.is-dot.busy {
  border-color: var(--azure-soft);
  border-top-color: var(--azure);
  animation: is-spin 0.9s linear infinite;
}
.is-dot.ok {
  border-color: var(--teal);
  background: var(--teal);
}
.is-dot.warn {
  border-color: var(--gold);
  background: var(--gold);
}
@keyframes is-spin {
  to {
    transform: rotate(360deg);
  }
}
@media (prefers-reduced-motion: reduce) {
  .is-dot.busy {
    animation: none;
  }
}
.is-st-text {
  flex: 1;
  min-width: 0;
  margin: 0;
  line-height: 18px;
  color: var(--ink-2);
}
.is-status[data-tone='ok'] .is-st-text {
  color: var(--ink);
}
.is-status[data-tone='warn'] .is-st-text {
  color: var(--gold-ink);
}
.is-name {
  display: inline-block;
  max-width: 9em;
  vertical-align: bottom;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.is-link {
  display: inline;
  margin-left: 4px;
  padding: 0;
  font-size: inherit;
  font-family: inherit;
  color: var(--azure);
  background: none;
  border: none;
  cursor: pointer;
  text-decoration: underline;
  white-space: nowrap;
}

.is-err {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-top: 16px;
}
.is-retry {
  flex: none;
  font-size: 13px;
  color: var(--azure);
  background: var(--paper-2);
  border: 1px solid var(--azure-soft);
  border-radius: 8px;
  padding: 6px 14px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.is-err-text {
  min-width: 0;
  font-size: 12.5px;
  line-height: 1.5;
  color: var(--vermilion);
}

.is-help {
  padding: 12px 14px;
  font-size: 12.5px;
  line-height: 1.6;
  color: var(--ink-2);
}
.is-help p {
  margin: 0 0 8px;
}
.is-help p:last-child {
  margin-bottom: 0;
}
.is-help-cmd {
  position: relative;
  display: block;
  margin: 4px 0;
}
.is-help-cmd code {
  font-size: 12px;
  color: var(--cmd-ink);
  white-space: pre-wrap;
  overflow-wrap: anywhere;
  word-break: break-all;
}
</style>
