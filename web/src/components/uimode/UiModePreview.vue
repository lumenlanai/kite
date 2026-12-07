<script setup lang="ts">
// 两种使用方式的示例画面（选择框两张卡、设置里两张缩略图共用）。写死的演示内容，不连任何真实对话。
//   · 极客：光标闪烁 → 逐字打出一行指令（40ms/字）→ 转圈行 → 输出三行逐行出现 → 停一会 → 淡出重来。
//   · 对话：用户气泡从右侧滑入 → 「正在看…」三点呼吸 → 助手回复逐字流出 → 一张折叠的工具卡 → 审批卡从下方弹起，
//     「允许」轻微脉冲两次 → 停一会 → 淡出重来。一轮 6 秒。
//   · still：不播动画，直接显示定格的最后一帧（系统要求减少动效时，以及设置里的缩略图）。
import { computed } from 'vue'
import { locale } from '../../i18n'
import { uiModeMessages } from '../../i18n/uiMode'
import { useDemoLoop } from '../../composables/useDemoLoop'
import { useReducedMotion } from '../../composables/useReducedMotion'

const props = defineProps<{ kind: 'geek' | 'easy'; still?: boolean }>()

const CYCLE_MS = 6000
const TYPE_MS_PER_CHAR = 40
const CHAT_STREAM_MS_PER_CHAR = 30

const words = computed(() => uiModeMessages[locale.value])
const reducedMotion = useReducedMotion()
const isStill = computed(() => !!props.still || reducedMotion.value)

// 全角字符占两格，打字机用 ch 量宽度时要按两格算。
function cells(text: string): number {
  let n = 0
  for (const ch of text) n += (ch.codePointAt(0) ?? 0) > 0xff ? 2 : 1
  return n
}
function chars(text: string): number {
  return Array.from(text).length
}

const termText = computed(() => words.value.demoTermPrompt)
const termTypeMs = computed(() => Math.min(chars(termText.value) * TYPE_MS_PER_CHAR, 1500))
const replyText = computed(() => words.value.demoChatReply)
const replyStreamMs = computed(() => Math.min(chars(replyText.value) * CHAT_STREAM_MS_PER_CHAR, 1200))

// 每一步到点的时刻（毫秒）；phase = 已经演到的步数。
const steps = computed<number[]>(() => {
  if (props.kind === 'geek') {
    const typed = 300 + termTypeMs.value
    return [300, typed + 200, typed + 1400, typed + 1700, typed + 2000]
  }
  const streamEnd = 1700 + replyStreamMs.value
  return [100, 700, 1700, streamEnd + 250, streamEnd + 800]
})
const { phase, fading } = useDemoLoop(steps, CYCLE_MS, isStill)
</script>

<template>
  <div
    class="uip"
    :class="[`uip-${kind}`, { still: isStill, fading }]"
    role="img"
    :aria-label="words.demoCardAria"
    :data-still="isStill ? 'true' : 'false'"
    :data-testid="`uim-preview-${kind}`"
  >
    <!-- 极客：命令行画面 -->
    <div v-if="kind === 'geek'" class="uip-term">
      <div class="uip-line"><span class="uip-dim">$</span> claude</div>
      <div class="uip-line">
        <span class="uip-prompt">❯</span>
        <span
          class="uip-typed"
          :class="{ go: phase >= 1 || isStill }"
          :style="{ '--w': cells(termText), '--n': chars(termText), '--dur': `${termTypeMs}ms` }"
          >{{ termText }}</span
        ><span v-if="phase < 2 && !isStill" class="uip-cursor" />
      </div>
      <div class="uip-line uip-step" :class="{ on: phase >= 2 }">
        <span class="uip-spin" /> {{ words.demoTermRunning }}
      </div>
      <div class="uip-line uip-step uip-out" :class="{ on: phase >= 3 }">⎿ ✓ test_add</div>
      <div class="uip-line uip-step uip-out" :class="{ on: phase >= 4 }">&nbsp;&nbsp;&nbsp;✓ test_sub</div>
      <div class="uip-line uip-step uip-out uip-ok" :class="{ on: phase >= 5 }">&nbsp;&nbsp;&nbsp;{{ words.demoTermResult }}</div>
    </div>

    <!-- 对话模式：对话画面 -->
    <div v-else class="uip-chat">
      <div class="uip-user" :class="{ on: phase >= 1 }">
        <span class="uip-bubble">{{ words.demoChatUser }}</span>
      </div>
      <div class="uip-think uip-step" :class="{ on: phase === 2 }">
        <span class="uip-dots"><i /><i /><i /></span> {{ words.demoChatThinking }}
      </div>
      <div class="uip-reply uip-step" :class="{ on: phase >= 3 }">
        <span class="uip-spark">✦</span>
        <span
          class="uip-streamed"
          :class="{ go: phase >= 3 || isStill }"
          :style="{ '--w': cells(replyText), '--n': chars(replyText), '--dur': `${replyStreamMs}ms` }"
          >{{ replyText }}</span
        >
      </div>
      <div class="uip-tool uip-step" :class="{ on: phase >= 4 }">▸ {{ words.demoChatTool }} · {{ words.demoChatToolOpen }}</div>
      <div class="uip-ask uip-step" :class="{ on: phase >= 5 }">
        <div class="uip-ask-q">{{ words.demoChatAsk }}</div>
        <div class="uip-ask-btns">
          <span class="uip-btn uip-btn-main" :class="{ pulse: phase >= 5 && !isStill }">{{ words.demoChatAllow }}</span>
          <span class="uip-btn">{{ words.demoChatDeny }}</span>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.uip {
  position: relative;
  box-sizing: border-box;
  width: 100%;
  min-height: 214px;
  padding: 12px 14px;
  overflow: hidden;
  border: 1px solid var(--line);
  border-radius: 10px;
  background: var(--paper);
  color: var(--ink);
  font-size: 12.5px;
  line-height: 1.55;
  transition: opacity 0.4s ease;
}
.uip.fading {
  opacity: 0;
}
.uip-term {
  font-family: var(--mono);
  font-size: 12px;
}
.uip-line {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.uip-dim {
  color: var(--ink-faint);
}
.uip-prompt {
  color: var(--azure);
  margin-right: 0.6ch;
}
.uip-typed,
.uip-streamed {
  display: inline-block;
  overflow: hidden;
  white-space: nowrap;
  vertical-align: bottom;
  width: 0;
}
.uip-typed.go,
.uip-streamed.go {
  width: calc(var(--w) * 1ch + 0.2ch);
  transition: width var(--dur) steps(var(--n), end);
}
.uip.still .uip-typed,
.uip.still .uip-streamed {
  transition: none;
}
.uip-cursor {
  display: inline-block;
  width: 0.6ch;
  height: 1.1em;
  margin-left: 1px;
  vertical-align: text-bottom;
  background: var(--ink);
  animation: uip-blink 1s steps(1) infinite;
}
@keyframes uip-blink {
  50% {
    opacity: 0;
  }
}
.uip-step {
  opacity: 0;
  transform: translateY(6px);
  transition:
    opacity 0.25s ease-out,
    transform 0.25s ease-out;
}
.uip-step.on {
  opacity: 1;
  transform: none;
}
.uip.still .uip-step {
  transition: none;
}
.uip-out {
  color: var(--ink-2);
}
.uip-ok {
  color: var(--teal);
}
.uip-spin {
  display: inline-block;
  width: 0.8em;
  height: 0.8em;
  margin-right: 0.4em;
  vertical-align: -0.1em;
  border: 2px solid var(--azure-soft);
  border-top-color: var(--azure);
  border-radius: 50%;
  animation: uip-rot 0.9s linear infinite;
}
.uip.still .uip-spin {
  animation: none;
  border-color: var(--teal);
}
@keyframes uip-rot {
  to {
    transform: rotate(360deg);
  }
}

.uip-chat {
  display: flex;
  flex-direction: column;
  gap: 7px;
}
.uip-user {
  align-self: flex-end;
  max-width: 85%;
  opacity: 0;
  transform: translateX(24px);
  transition:
    opacity 0.2s ease-out,
    transform 0.2s ease-out;
}
.uip-user.on {
  opacity: 1;
  transform: none;
}
.uip.still .uip-user {
  transition: none;
}
.uip-bubble {
  display: inline-block;
  padding: 5px 11px;
  border-radius: 12px 12px 3px 12px;
  background: var(--azure);
  color: var(--on-accent);
}
.uip-think {
  color: var(--ink-2);
  /* 思考行与回复行占同一个位置，不撑高。 */
  height: 0;
  overflow: visible;
}
.uip-dots {
  display: inline-flex;
  gap: 3px;
  margin-right: 4px;
  vertical-align: middle;
}
.uip-dots i {
  width: 5px;
  height: 5px;
  border-radius: 50%;
  background: var(--ink-faint);
  animation: uip-breathe 1.2s ease-in-out infinite;
}
.uip-dots i:nth-child(2) {
  animation-delay: 0.2s;
}
.uip-dots i:nth-child(3) {
  animation-delay: 0.4s;
}
@keyframes uip-breathe {
  0%,
  100% {
    opacity: 0.25;
  }
  50% {
    opacity: 1;
  }
}
.uip-reply {
  display: flex;
  align-items: baseline;
  gap: 6px;
}
.uip-spark {
  color: var(--azure);
}
.uip-tool {
  align-self: flex-start;
  padding: 3px 9px;
  border: 1px solid var(--line);
  border-radius: 7px;
  color: var(--ink-2);
  background: var(--paper-2);
}
/* 等你点的卡片不用金色（太扎眼），和普通卡片同一套颜色。 */
.uip-ask {
  padding: 8px 10px;
  border: 1px solid var(--line);
  border-radius: 9px;
  background: var(--paper-2);
  color: var(--ink);
  transform: translateY(14px);
}
.uip-ask.on {
  transform: none;
}
.uip-ask-q {
  font-weight: 600;
}
.uip-ask-btns {
  display: flex;
  gap: 8px;
  margin-top: 6px;
}
.uip-btn {
  padding: 2px 12px;
  border: 1px solid var(--line);
  border-radius: 7px;
  background: var(--paper-2);
  color: var(--ink);
}
.uip-btn-main {
  border-color: var(--azure);
  background: var(--azure);
  color: var(--on-accent);
}
.uip-btn-main.pulse {
  animation: uip-pulse 0.7s ease-in-out 2;
}
@keyframes uip-pulse {
  50% {
    transform: scale(1.1);
  }
}

@media (prefers-reduced-motion: reduce) {
  .uip *,
  .uip {
    animation: none !important;
    transition: none !important;
  }
}
</style>
