<script setup lang="ts">
// 「等你决定」里 DeepSeek 密钥的两种卡：填写卡（智能体请你填写 / 更换）与停止卡（智能体请你停止使用）。
// 填写卡打开就是填写表单（frame 插槽），不再有「先打开卡、再点填写」那一下；
// 停止卡只说影响几台电脑，点「停止使用」就执行，没有第二次确认。
// 终态（已完成 / 已拒绝 / 已过期 / 已被取代）只在原位说一句结果，不会自动再出一张新卡。
import { computed } from 'vue'
import { interpolate } from '../../i18n'
import { useAgentKeyWords } from '../../composables/useAgentKeyWords'

export type AgentKeyCardState = 'pending' | 'completed' | 'declined' | 'expired' | 'superseded'

const props = withDefaults(
  defineProps<{
    /** 这张卡对着哪一家智能体（卡上的名字取它的显示名）。 */
    agent: string
    kind: 'fill' | 'stop'
    /** 填写卡的意图：第一次填写，还是更换。 */
    intent?: 'setup' | 'replace'
    state: AgentKeyCardState
    asker?: string
    /** 「3 分钟前」之类，调用方算好。 */
    ago?: string
    /** 停止卡：受影响的电脑数。 */
    computers?: number
    /** 停止卡：点了「停止使用」、请求还在路上。 */
    busy?: boolean
  }>(),
  { intent: 'setup', asker: '', ago: '', computers: 0, busy: false },
)
const emit = defineEmits<{ stop: []; keep: []; decline: []; ack: [] }>()

const words = useAgentKeyWords(() => props.agent)
const who = computed(() => props.asker || words.value.card.someone)
const question = computed(() => {
  const c = words.value.card
  if (props.kind === 'stop') return interpolate(c.askStop, { asker: who.value })
  return interpolate(props.intent === 'replace' ? c.askReplace : c.askSetup, { asker: who.value })
})
const stopBody = computed(() => {
  const c = words.value.card
  return props.computers === 1 ? c.stopBodyOne : interpolate(c.stopBody, { n: props.computers })
})
const result = computed(() => {
  const c = words.value.card
  const f = props.kind === 'fill'
  switch (props.state) {
    case 'completed': return f ? c.fillDone : c.stopDone
    case 'declined': return f ? c.fillDeclined : c.stopDeclined
    case 'expired': return f ? c.fillExpired : c.stopExpired
    case 'superseded': return f ? c.fillSuperseded : c.stopSuperseded
    default: return ''
  }
})
const live = computed(() => props.state === 'pending')
</script>

<template>
  <article class="dc" data-testid="agent-key-card" :data-kind="kind" :data-state="state">
    <header class="dc-meta">
      <span class="dc-asker">{{ who }}</span>
      <span v-if="ago" class="dc-ago">{{ ago }}</span>
    </header>
    <p class="dc-question">{{ question }}</p>

    <template v-if="live">
      <!-- 填写卡：打开就是填写表单（版本给的，例如公网的密钥保管应用填写框；没有就是云鸢自带的输入框）。 -->
      <div v-if="kind === 'fill'" class="dc-frame" data-testid="agent-key-card-frame">
        <slot name="frame" />
      </div>
      <p v-else class="dc-body" data-testid="agent-key-card-body">{{ stopBody }}</p>
      <slot name="notice" />

      <div class="dc-foot">
        <p v-if="kind === 'fill'" class="dc-fine">{{ words.frameNote }}</p>
        <div class="dc-btns">
          <button v-if="kind === 'fill'" type="button" class="dc-opt" data-testid="agent-key-card-decline" @click="emit('decline')">{{ words.card.decline }}</button>
          <template v-else>
            <button type="button" class="dc-opt" :disabled="busy" data-testid="agent-key-card-keep" @click="emit('keep')">{{ words.card.keep }}</button>
            <button type="button" class="dc-opt dc-yes" :disabled="busy" data-testid="agent-key-card-stop" @click="emit('stop')">{{ words.act.stop }}</button>
          </template>
        </div>
      </div>
    </template>
    <template v-else>
      <p class="dc-note" :data-tone="state === 'completed' ? 'done' : state === 'superseded' ? 'info' : 'warn'" role="status" data-testid="agent-key-card-result">{{ result }}</p>
      <div class="dc-foot">
        <div class="dc-btns">
          <button type="button" class="dc-opt dc-yes" data-testid="agent-key-card-ack" @click="emit('ack')">{{ words.card.gotIt }}</button>
        </div>
      </div>
    </template>
  </article>
</template>

<style scoped>
/* 与「等你决定」里别的卡同一个样子（DecisionCard / StorageCleanupDecisionCard 的 .dc），这里补齐用到的。 */
.dc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; width: 100%; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); min-width: 0; }
.dc-meta { display: flex; align-items: baseline; gap: 6px; min-width: 0; font-size: 11px; color: var(--ink-faint); }
.dc-asker { flex: 1 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; color: var(--ask-accent); font-weight: 600; }
.dc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.dc-ago { flex: none; }
.dc-question { flex: none; margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.dc-body { margin: 0; padding: 8px 10px; border: 1px solid var(--line-2); border-radius: 9px; background: var(--paper); font-size: 12.5px; line-height: 1.6; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.dc-frame { min-width: 0; border: 1px solid var(--line-2); border-radius: 9px; background: var(--paper); overflow: hidden; }
.dc-foot { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 10px; }
.dc-fine { flex: 1 1 220px; min-width: 0; margin: 0; font-size: 12px; line-height: 1.55; color: var(--ink-faint); text-wrap: pretty; line-break: strict; }
.dc-btns { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; margin-left: auto; }
.dc-opt { font: inherit; font-size: 12.5px; line-height: 1.4; color: var(--azure-strong); background: var(--azure-wash); border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; padding: 7px 14px; cursor: pointer; white-space: nowrap; }
.dc-opt:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 16%, var(--azure-wash)); }
.dc-yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
.dc-yes:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 88%, black); }
.dc-opt:disabled { opacity: 0.5; cursor: not-allowed; }
.dc-note { margin: 0; padding: 7px 10px; border-radius: 8px; background: var(--paper-3); color: var(--ink-2); font-size: 12.5px; line-height: 1.55; text-wrap: pretty; line-break: strict; }
.dc-note[data-tone='warn'] { background: var(--gold-wash); color: var(--gold-ink); }
.dc-note[data-tone='done'] { background: var(--teal-wash); color: var(--teal-ink); }
</style>
