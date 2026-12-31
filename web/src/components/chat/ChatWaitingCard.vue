<script setup lang="ts">
// 智能体在等你决定：审批与普通选项画成统一的决策卡；按钮只来自认得出的菜单。
// 提问（waitKind=question，含多选、自己填写、聊聊这个问题）不在这里，一律是 ChatQuestionCard。
// 认得出是菜单却拿不到选项：给问题原文，如实说要在极客模式里回答，并给一键换过去（不静默、不给终端入口）。答完收成一行。
// 问题一行；要批准的命令另起一块等宽代码，不混进问题的标题字号里。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import DecisionCard, { type LocalDecisionHooks } from '../agentloop/DecisionCard.vue'
import { interpolate, locale } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import { glossOption } from '../../util/optionGloss'
import { asksBlockedRun } from '../../util/menuAnswerFailure'
import { parseToolField, toolFieldOptionKey } from '../../util/toolField'
import type { DecisionView } from '../../wire/events'
import ChatModeText from './ChatModeText.vue'
import type { ChatEntry } from './chatTypes'

type Waiting = Extract<ChatEntry, { kind: 'waiting' }>
const props = defineProps<{ entry: Waiting; agent: string; localState?: { pending?: string }; geekless?: boolean }>()
const emit = defineEmits<{ pick: [index: number]; geek: []; update: [] }>()
const words = computed(() => chatMessages[locale.value])
const createdAt = new Date().toISOString()

// 收卡后那一行写明结果：自动拒绝、被拒绝、已回答；问题自己没了（撤回）如实说已取消。relay 与 daemon 只给结果代码，文案在这里查。
const closedByCode = computed(() => props.entry.answer === 'denied' || props.entry.answer === 'auto_denied')
// 收卡图标跟着结局走：回答了是对勾，被拒绝（含自动拒绝）是朱红的叉，问题自己没了（取消）是淡色的叉；
// 这一轮结束时还没答（ended）是空心圆，只说事实，不说成取消。
const closedTone = computed(() => (props.entry.state === 'withdrawn' ? 'void' : props.entry.state === 'ended' ? 'idle' : closedByCode.value ? 'deny' : 'ok'))
const closedWord = computed(() => {
  if (props.entry.state === 'withdrawn') return words.value.waitWithdrawn
  if (props.entry.state === 'ended') return words.value.waitEnded
  if (props.entry.answer === 'auto_denied') return words.value.waitAutoDenied
  if (props.entry.answer === 'denied') return words.value.waitDenied
  return words.value.waitAnswered
})

// 确认命令的卡由 daemon 开出，问题文字不带（命令本身在卡里另起一块）；这里补一句用户话。
// 工具授权面板（要从某个网址取文件）：题面换成一句用户话，网址与来源原样放在卡里，四个选项说人话。
const field = computed(() => (props.entry.waitKind === 'approval' ? parseToolField(props.entry.prompt) : null))
// 在等确认、但这一框没法在这里答（没有题面、命令、参数和选项）：只说在等你、是哪个工具，请到终端处理。
const unanswerable = computed(() => props.entry.waitKind === 'approval' && !props.entry.prompt && !props.entry.detail && !props.entry.options.length)
const toolName = computed(() => props.entry.tool?.replace(/^mcp__/, '').split('__').join(' · '))
// 授权钩子接住的文件与网络工具：题面直接说要做什么。
const TOOL_ASK = {
  Edit: 'waitChangeFile', Write: 'waitChangeFile', NotebookEdit: 'waitChangeFile',
  Read: 'waitReadFile', WebFetch: 'waitOpenUrl', WebSearch: 'waitWebSearch',
} as const
const question = computed(() => {
  if (field.value) return words.value.toolFieldDownload
  if (asksBlockedRun(props.entry)) return words.value.waitRunBlocked
  if (unanswerable.value) return toolName.value ? interpolate(words.value.waitConfirmTool, { tool: toolName.value }) : words.value.waitConfirm
  const asked = TOOL_ASK[(props.entry.tool ?? '') as keyof typeof TOOL_ASK]
  if (asked) return words.value[asked]
  if (toolName.value) return interpolate(words.value.waitTool, { tool: toolName.value })
  return props.entry.prompt || (props.entry.waitKind === 'approval' ? words.value.waitRun : '')
})
// 长命令：有风险提醒的整段展开；其余超出的收起，块底写还有几行（算不准就写「展开全部」），点一下整段展开。
const cmd = ref<HTMLElement | null>(null)
const opened = ref(false)
/** 收起时看不到的行数；0 = 没超出，null = 超出了但算不准。 */
const hidden = ref<number | null>(0)
const expanded = computed(() => opened.value || props.entry.risk === 'high')
const moreText = computed(() => {
  if (hidden.value === null) return words.value.waitShowAll
  return hidden.value === 1 ? words.value.waitMoreLine : interpolate(words.value.waitMoreLines, { n: String(hidden.value) })
})
function measure() {
  const el = cmd.value
  if (!el || expanded.value) return
  const over = el.scrollHeight - el.clientHeight
  if (over <= 1) {
    hidden.value = 0
    return
  }
  const line = parseFloat(getComputedStyle(el).lineHeight)
  hidden.value = line > 0 ? Math.max(1, Math.round(over / line)) : null
}
// 宽度变了会重新折行，要重量一次。
const resized = typeof ResizeObserver === 'undefined' ? undefined : new ResizeObserver(measure)
watch(() => props.entry.id, () => (opened.value = false))
watch([cmd, () => props.entry.detail], () => {
  resized?.disconnect()
  if (cmd.value) resized?.observe(cmd.value)
  measure()
}, { flush: 'post' })
onBeforeUnmount(() => resized?.disconnect())
const plainOptions = computed(() => props.entry.options)
const optionText = (label: string) => {
  const key = field.value ? toolFieldOptionKey(label) : undefined
  return key ? words.value[key] : glossOption(label, locale.value)
}

const decision = computed<DecisionView>(() => ({
  id: props.entry.id,
  status: 'pending',
  question: question.value,
  // 终端原生的英文选项，中文界面下在原文后补一句中文释义；按钮点下去选的仍是那一项。
  options: plainOptions.value.map((o) => optionText(o.label)),
  asker: { kind: 'session', name: props.agent },
  createdAt,
}))
const local = computed<LocalDecisionHooks>(() => ({
  pick: (_opt: string, i: number) => {
    const o = plainOptions.value[i]
    if (o) emit('pick', o.index)
  },
  busy: !!props.localState?.pending,
  // 面板自带的英文说明不照搬到用户界面。
  hints: plainOptions.value.map((o) => (field.value ? undefined : o.hint)),
  askedLabel: interpolate(words.value.waitAsked, { agent: props.agent }),
}))
</script>

<template>
  <div class="cwc" data-testid="chat-waiting" :data-state="entry.state === 'open' && localState?.pending ? 'sent' : entry.state">
    <p v-if="entry.state === 'open' && localState?.pending" class="cwc-done cwc-done-sent" data-testid="chat-waiting-sent">
      <span class="cwc-check cwc-check-ok" aria-hidden="true"></span>
      <span class="cwc-label">{{ interpolate(words.waitSent, { answer: localState.pending }) }}</span>
    </p>
    <DecisionCard v-else-if="entry.state === 'open'" :decision="decision" :local="local">
      <template v-if="field" #detail>
        <dl class="cwc-field" data-testid="chat-waiting-field">
          <dt>{{ words.toolFieldUrl }}</dt>
          <dd data-testid="chat-waiting-field-url">{{ field.url }}</dd>
          <template v-if="field.origin">
            <dt>{{ words.toolFieldOrigin }}</dt>
            <dd data-testid="chat-waiting-field-origin">{{ field.origin }}</dd>
          </template>
        </dl>
      </template>
      <template v-else-if="entry.detail" #detail>
        <div v-if="entry.waitKind === 'approval'" class="cwc-cmd">
          <pre data-testid="chat-waiting-command"><code ref="cmd" :class="{ 'cwc-clip': !expanded }">{{ entry.detail }}</code></pre>
          <button v-if="!expanded && hidden !== 0" type="button" class="cwc-more" data-testid="chat-waiting-command-more" @click="opened = true">{{ moreText }}</button>
        </div>
        <p v-else class="cwc-detail">{{ entry.detail }}</p>
      </template>
      <template v-if="!entry.options.length" #foot>
        <div class="cwc-geek" data-testid="chat-waiting-geek">
          <template v-if="geekless">
            <p>{{ words.waitNeedUpdate }}</p>
            <button type="button" class="cwc-geek-btn" data-testid="chat-waiting-to-update" @click="emit('update')">{{ words.toUpdate }}</button>
          </template>
          <template v-else>
            <p><ChatModeText :tpl="unanswerable ? words.waitConfirmInGeek : words.waitInGeek" /></p>
            <button type="button" class="cwc-geek-btn" data-testid="chat-waiting-to-geek" @click="emit('geek')"><ChatModeText :tpl="words.toGeek" /></button>
          </template>
        </div>
      </template>
    </DecisionCard>
    <p v-if="entry.state !== 'open'" class="cwc-done">
      <span class="cwc-check" :class="`cwc-check-${closedTone}`" data-testid="chat-waiting-closed-icon" :data-tone="closedTone" aria-hidden="true"></span>
      <span class="cwc-label" data-testid="chat-waiting-closed">{{ closedWord }}</span>
      <span class="cwc-q">{{ question.split('\n')[0] }}</span>
      <span v-if="entry.answer && !closedByCode" class="cwc-a">{{ entry.answer }}</span>
    </p>
  </div>
</template>

<style scoped>
.cwc { min-width: 0; margin: 4px 0; }
.cwc-cmd { flex: none; min-width: 0; border-radius: 8px; background: var(--paper-3); }
.cwc-cmd pre {
  margin: 0; padding: 8px 11px;
  font: 12.5px/1.5 var(--mono); font-weight: 400; color: var(--ink); white-space: pre-wrap; word-break: break-all;
}
.cwc-cmd code { display: block; font: inherit; }
/* 收起时正好 7 整行（行高 1.5），不露半行。 */
.cwc-cmd code.cwc-clip { max-height: 10.5em; overflow: hidden; }
.cwc-more {
  display: block; width: 100%; padding: 6px 11px; border: 0; border-top: 1px solid var(--line-2); background: none;
  font: inherit; font-size: 12.5px; font-weight: 600; color: var(--azure-ink); cursor: pointer;
}
.cwc-field { display: grid; grid-template-columns: auto minmax(0, 1fr); gap: 4px 10px; margin: 0; font-size: 13px; }
.cwc-field dt { color: var(--ink-2); }
.cwc-field dd { margin: 0; min-width: 0; font: 12.5px/1.5 var(--mono); color: var(--ink); overflow-wrap: anywhere; word-break: break-all; }
.cwc-detail { margin: 0; font-size: 13px; color: var(--ink-2); }
.cwc-geek { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 12px; }
.cwc-geek p { margin: 0; font-size: 13px; color: var(--ink-2); }
.cwc-geek-btn {
  flex: none; padding: 5px 12px; border: 1px solid var(--azure-ink); border-radius: 8px; background: var(--paper-2);
  font: inherit; font-size: 13px; font-weight: 600; color: var(--azure-ink); cursor: pointer;
}
.cwc-geek-btn:hover { background: var(--azure-wash); }
.cwc-done { display: flex; align-items: center; gap: 8px; min-width: 0; margin: 0; padding: 3px 0; font-size: 13px; color: var(--ink-2); }
.cwc-check {
  flex: none; width: 14px; height: 14px; background: var(--teal); -webkit-mask: url(/icons/wb/check.svg) center/contain no-repeat;
  mask: url(/icons/wb/check.svg) center/contain no-repeat;
}
.cwc-check-deny { background: var(--verm-ink); -webkit-mask-image: url(/icons/wb/close.svg); mask-image: url(/icons/wb/close.svg); }
.cwc-check-idle { width: 10px; height: 10px; margin: 0 2px; border: 1.5px solid var(--ink-faint); border-radius: 50%; box-sizing: border-box; background: none; -webkit-mask: none; mask: none; }
.cwc-check-void { background: var(--ink-faint); -webkit-mask-image: url(/icons/wb/close.svg); mask-image: url(/icons/wb/close.svg); }
.cwc-label { flex: none; }
.cwc-done-sent .cwc-label { flex: 1 1 auto; min-width: 0; overflow-wrap: anywhere; }
.cwc-q { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink-faint); }
.cwc-a { flex: none; padding: 1px 8px; border-radius: 999px; background: var(--paper-3); font-size: 12px; color: var(--ink); }
</style>
