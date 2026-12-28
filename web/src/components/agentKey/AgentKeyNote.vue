<script setup lang="ts">
// DeepSeek 密钥状态的一句话 + 按钮。机器设置里 DeepSeek 那一行、换模型小卡、新建会话的提示行共用这一个，
// 三处说法与按钮完全一致，只有外观随位置略有不同（variant）。
// 本组件不发请求：按钮只把用户点了什么交给外面。「停止使用」点一下就交出去，没有确认框，也没有撤销。
// 可选模型（models）是单独的一行，只在这台电脑能开 DeepSeek 时才说；它不改变上面那句密钥状态。
import { computed } from 'vue'
import { interpolate, locale } from '../../i18n'
import { dsrRDErrors } from '../../i18n/dsrRDErrors'
import { useAgentKeyWords } from '../../composables/useAgentKeyWords'
import type { MachineKeyActionName } from '../../wire/events'
import type { KeyView, ModelsView } from './agentKeyRows'

const props = withDefaults(
  defineProps<{
    /** 这一行服务的智能体编号（密钥文案里的名字取它的显示名）。 */
    agent: string
    /** projectKey 的结果：这一行说什么、给哪些按钮。 */
    view: KeyView
    /** 可选模型状态；不传就不说这一行（换模型小卡、新建会话自己有模型选择）。 */
    models?: ModelsView | null
    variant?: 'row' | 'pop' | 'line'
  }>(),
  { models: null, variant: 'row' },
)
const emit = defineEmits<{ action: [kind: MachineKeyActionName] }>()

const words = useAgentKeyWords(() => props.agent)
const modelsText = computed(() => {
  const m = props.models
  if (!m || !props.view.canStart) return ''
  const w = words.value.models
  if (m.state === 'ok') return interpolate(w.ok, { n: m.count })
  if (m.state === 'loading') return w.loading
  const runtime = m.reason === 'runtime_unsupported' || m.reason === 'runtime_installing' ? dsrRDErrors[m.reason]?.[locale.value] : ''
  return runtime || w.failed
})
</script>

<template>
  <div class="akn" :class="[`v-${variant}`, `tone-${view.tone}`]" role="status" data-testid="agent-key-note" :data-cell="view.cell" :data-account="view.account" :data-machine="view.machine">
    <span class="akn-text">
      <i v-if="view.tone === 'busy'" class="akn-spin" aria-hidden="true"></i>{{ words.rows[view.text] }}
    </span>
    <span v-if="view.hint" class="akn-hint" data-testid="agent-key-hint">{{ words.hints[view.hint] }}</span>
    <span v-if="modelsText" class="akn-hint akn-models" data-testid="agent-key-models" :data-state="models!.state">
      <i v-if="models!.state === 'loading'" class="akn-spin" aria-hidden="true"></i>{{ modelsText }}
      <button v-if="models!.state === 'failed'" type="button" class="akn-act" data-action="refresh_models" data-testid="agent-key-refresh_models" @click="emit('action', 'refresh_models')">{{ words.act.refresh_models }}</button>
    </span>
    <span v-if="view.actions.length" class="akn-acts">
      <button v-for="a in view.actions" :key="a" type="button" class="akn-act" :class="{ quiet: a === 'stop' }" :data-action="a" :data-testid="`agent-key-${a}`" @click="emit('action', a)">{{ words.act[a] }}</button>
    </span>
  </div>
</template>

<style scoped>
.akn { display: flex; flex-wrap: wrap; align-items: baseline; gap: 2px 12px; min-width: 0; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.akn.v-row { font-size: 12px; }
.akn.tone-warn .akn-text { color: var(--gold-ink); }
.akn.tone-ok .akn-text { color: var(--teal-ink); }
.akn.tone-busy .akn-text { display: inline-flex; align-items: center; gap: 6px; color: var(--ink-2); }
.akn-text { min-width: 0; overflow-wrap: anywhere; }
.akn-hint { flex-basis: 100%; color: var(--ink-faint); font-size: 12px; }
.akn-models { display: inline-flex; flex-wrap: wrap; align-items: baseline; gap: 2px 8px; }
.akn-models .akn-spin { align-self: center; }
.akn-acts { display: inline-flex; flex-wrap: wrap; align-items: baseline; gap: 0 14px; }
.akn-act { position: relative; padding: 0; font: inherit; color: var(--azure-strong, var(--azure)); background: none; border: 0; cursor: pointer; text-decoration: underline; text-underline-offset: 2px; }
.akn-act.quiet { color: var(--ink-2); }
/* 指尖可点：不改版面，点按范围向外放大到 ≥28px 高。 */
.akn-act::after { content: ''; position: absolute; inset: -7px -2px; }
.akn-act:hover { text-decoration-thickness: 2px; }
.akn-act:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; border-radius: 3px; }
.akn-spin { flex: none; width: 10px; height: 10px; border-radius: 50%; border: 1.5px solid var(--azure-soft); border-top-color: var(--azure); animation: akn-spin 0.9s linear infinite; }
@keyframes akn-spin { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .akn-spin { animation: none; } }
</style>
