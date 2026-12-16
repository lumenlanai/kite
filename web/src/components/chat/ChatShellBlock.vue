<script setup lang="ts">
// 你在对话里运行的一条命令（输入框以 ! 开头发出的那一句）：命令行 + 输出，画在用户一侧，与用户气泡同列。
// 只呈现记录里有的东西：Claude 的记录没有退出码，就不写成功 / 失败；Codex 的记录有，才写「退出码 n」。
// 错误输出不用红色（没有退出码时它不等于失败）；没拿到结果、输出被截断都如实说，并给「到终端查看」。
import { computed, inject, ref } from 'vue'
import { interpolate, locale } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import { copyText } from '../../util/clipboard'
import { formatSize } from '../../util/attachmentKind'
import { chatBodyKey } from './chatBody'
import type { ConvShell } from '../../wire/events'

const props = defineProps<{
  /** 记录里认出来的命令（含状态与输出）；本机刚发出、还没进记录时没有。 */
  shell?: ConvShell
  /** 没有 shell 时画的命令原文（待发 / 排队 / 发送失败）。 */
  command?: string
  /** 能切到终端方式查看：太旧的电脑上没有这个入口。 */
  canOpenTerminal?: boolean
}>()
const emit = defineEmits<{ openTerminal: [] }>()
const w = computed(() => chatMessages[locale.value])
// 输出太长、全文另存时：给「查看完整输出」，点开是只读的预览弹框。
const body = inject(chatBodyKey, null)

// 折叠只按行数：默认前 6 行（与动作卡一致），标准输出在前、错误输出在后。
const FOLD_LINES = 6
const expanded = ref(false)
const linesOf = (s: string | undefined) => (s ? s.replace(/\n$/, '').split('\n') : [])
const outLines = computed(() => linesOf(props.shell?.stdout))
const errLines = computed(() => linesOf(props.shell?.stderr))
const totalLines = computed(() => outLines.value.length + errLines.value.length)
const folded = computed(() => totalLines.value > FOLD_LINES && !expanded.value)
const shownOut = computed(() => (folded.value ? outLines.value.slice(0, FOLD_LINES) : outLines.value).join('\n'))
const shownErr = computed(() => (folded.value ? errLines.value.slice(0, Math.max(0, FOLD_LINES - outLines.value.length)) : errLines.value).join('\n'))

const finished = computed(() => props.shell?.state === 'done' || props.shell?.state === 'failed' || props.shell?.state === 'interrupted')
const empty = computed(() => finished.value && totalLines.value === 0)
const commandText = computed(() => props.shell?.command ?? props.command ?? '')
const shownCommand = computed(() => (props.shell && !props.shell.command ? w.value.shellNoCommand : commandText.value))
const failed = computed(() => props.shell?.state === 'failed')
const chip = computed(() => {
  const sh = props.shell
  if (!sh) return ''
  if (sh.state === 'running') return w.value.shellRunning
  if (sh.exitCode !== undefined) return interpolate(w.value.shellExit, { code: String(sh.exitCode) })
  if (sh.state === 'interrupted') return w.value.shellInterrupted
  return ''
})
const unknown = computed(() => props.shell?.state === 'unknown')
const truncated = computed(() => !!props.shell?.truncated)
const outputText = computed(() => [props.shell?.stdout ?? '', props.shell?.stderr ?? ''].filter(Boolean).join('\n'))

const copied = ref<'' | 'command' | 'output'>('')
let timer: ReturnType<typeof setTimeout> | undefined
async function copy(what: 'command' | 'output') {
  const ok = await copyText(what === 'command' ? commandText.value : outputText.value)
  copied.value = ok ? what : ''
  clearTimeout(timer)
  if (ok) timer = setTimeout(() => (copied.value = ''), 1600)
}
</script>

<template>
  <section class="csb" :class="{ fail: failed }" :data-state="shell?.state ?? 'pending'" :aria-label="w.shellTitle" data-testid="chat-shell">
    <header class="csb-head">
      <i class="wb-ico csb-ico" style="--src: url(/icons/chat/terminal.svg)" aria-hidden="true"></i>
      <span class="csb-title">{{ w.shellTitle }}</span>
      <span v-if="chip" class="csb-chip" :class="{ run: shell?.state === 'running', bad: failed }" data-testid="chat-shell-chip">
        <i v-if="shell?.state === 'running'" class="csb-dot" aria-hidden="true"></i>{{ chip }}
      </span>
      <button v-if="commandText" type="button" class="csb-btn" data-testid="chat-shell-copy" @click="copy('command')">{{ copied === 'command' ? w.shellCopied : w.shellCopy }}</button>
    </header>
    <p class="csb-cmd" :class="{ none: shell && !shell.command }" data-testid="chat-shell-command"><span v-if="shell?.command || command" class="csb-bang" aria-hidden="true">! </span>{{ shownCommand }}</p>
    <div v-if="shell && (finished || unknown)" class="csb-body">
      <p v-if="empty" class="csb-soft" data-testid="chat-shell-empty">{{ w.shellNoOutput }}</p>
      <pre v-if="shownOut" class="csb-out" data-testid="chat-shell-stdout">{{ shownOut }}</pre>
      <template v-if="shownErr">
        <p class="csb-label">{{ w.shellStderr }}</p>
        <pre class="csb-out csb-err" data-testid="chat-shell-stderr">{{ shownErr }}</pre>
      </template>
      <p v-if="unknown" class="csb-soft" data-testid="chat-shell-unknown">{{ w.shellUnknown }}</p>
      <p v-if="truncated && !folded" class="csb-soft" data-testid="chat-shell-truncated">{{ w.shellTruncated }}</p>
      <div v-if="totalLines > FOLD_LINES || truncated || unknown || outputText || (body && shell.ref)" class="csb-foot">
        <button v-if="totalLines > FOLD_LINES" type="button" class="csb-btn" :aria-expanded="expanded" data-testid="chat-shell-fold" @click="expanded = !expanded">{{ expanded ? w.shellCollapse : interpolate(w.shellExpand, { n: String(totalLines) }) }}</button>
        <button v-if="(truncated || unknown) && canOpenTerminal" type="button" class="csb-btn" data-testid="chat-shell-terminal" @click="emit('openTerminal')">{{ w.shellOpenTerminal }}</button>
        <button v-if="body && shell.ref" type="button" class="csb-btn" data-testid="chat-shell-body" @click="body.open(shell.ref, w.bodyTitle)">{{ interpolate(w.bodyView, { size: formatSize(shell.ref.bytes) }) }}</button>
        <span class="csb-gap"></span>
        <button v-if="outputText" type="button" class="csb-btn" :title="truncated ? w.shellCopyPartial : undefined" data-testid="chat-shell-copy-output" @click="copy('output')">{{ copied === 'output' ? w.shellCopied : w.shellCopyOutput }}</button>
      </div>
    </div>
  </section>
</template>

<style scoped>
.csb {
  box-sizing: border-box; width: min(100%, 560px); min-width: 0; padding: 8px 12px 10px; border: 1px solid var(--line);
  border-radius: 14px; background: var(--paper-2); color: var(--ink);
}
.csb.fail { border-left: 3px solid var(--vermilion); }
.csb-head { display: flex; align-items: center; gap: 6px; min-width: 0; font-size: 12px; color: var(--ink-2); }
.csb-ico { flex: none; width: 15px; height: 15px; }
.csb-title { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.csb-chip { flex: none; display: inline-flex; align-items: center; gap: 5px; font-size: 12px; color: var(--ink-faint); }
.csb-chip.bad { color: var(--verm-ink); }
.csb-dot { width: 7px; height: 7px; border-radius: 50%; background: var(--azure); animation: csb-breathe 1.4s ease-in-out infinite; }
@keyframes csb-breathe { 50% { opacity: .35; } }
@media (prefers-reduced-motion: reduce) { .csb-dot { animation: none; } }
.csb-btn {
  flex: none; min-height: 28px; padding: 0 4px; border: 0; background: none; font: inherit; font-size: 12px; color: var(--azure-ink); cursor: pointer;
}
.csb-btn:focus-visible { outline: 2px solid var(--azure-ink); outline-offset: 2px; border-radius: 4px; }
.csb-cmd { margin: 4px 0 0; font: 13px/1.5 var(--mono); white-space: pre-wrap; overflow-wrap: anywhere; word-break: break-all; }
.csb-cmd.none { font-family: inherit; color: var(--ink-faint); }
.csb-bang { color: var(--azure-ink); font-weight: 600; }
.csb-body { margin-top: 8px; padding-top: 8px; border-top: 1px dashed var(--line); min-width: 0; }
.csb-out { margin: 0; font: 12px/1.5 var(--mono); color: var(--ink-2); white-space: pre-wrap; overflow-wrap: anywhere; word-break: break-all; }
.csb-err { color: var(--ink-faint); }
.csb-label { margin: 8px 0 2px; font-size: 11.5px; color: var(--ink-faint); }
.csb-soft { margin: 0; font-size: 12px; color: var(--ink-faint); }
.csb-out + .csb-soft, .csb-soft + .csb-soft { margin-top: 6px; }
.csb-foot { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 12px; margin-top: 6px; }
.csb-gap { flex: 1; }
</style>
