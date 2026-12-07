<script setup lang="ts">
// 「MCP 服务变更」「Skill 变更」两种待决卡共用的外壳：谁在问、问了什么、变更详情（插槽）、结果说明、确认 / 不同意。
// 确认前什么都不会动，只有本人能确认；点了之后卡留在原位翻成结果，点「知道了」才收起。
// 结果说明用卡自己已有的说明位（不另插提示条）；点击失败的瞬时提示由 store 弹浮层。
import { computed } from 'vue'
import { useDecisionsStore } from '../../stores/decisions'
import { agoText } from '../../util/agoText'
import { vFullText } from '../../directives/fullText'
import { t, type MessageKey } from '../../i18n'
import type { DecisionView, MCPChangeResult } from '../../wire/events'

const props = defineProps<{ decision: DecisionView; kind: 'mcp' | 'skill'; title: string; question: string; result?: MCPChangeResult }>()
const decisions = useDecisionsStore()

const d = computed(() => props.decision)
const asked = computed(() => agoText(d.value.createdAt))
const asker = computed(() => d.value.asker?.name?.trim() || t('mcpc.someone'))
const live = computed(() => d.value.status === 'pending')
const busy = computed(() => decisions.isBusy(d.value.id))
const acting = computed(() => decisions.mcpActing[d.value.id] ?? '')

const note = computed<{ text: string; tone: 'info' | 'warn' | 'done' | 'bad' } | null>(() => {
  const st = d.value.status
  const say = (key: MessageKey, tone: 'info' | 'warn' | 'done' | 'bad') => ({ text: t(key), tone })
  if (st === 'expired') return say('mcpc.res.expired', 'warn')
  if (st === 'withdrawn') return say('mcpc.res.handled', 'info')
  if (st !== 'answered') return null
  const r = props.result
  if (!r) return d.value.answer === 'reject' ? say('mcpc.res.rejected', 'info') : say('mcpc.res.handled', 'info')
  if (r.status === 'applied') return say('mcpc.res.applied', 'done')
  if (r.status === 'rejected') return say('mcpc.res.rejected', 'info')
  return r.code === 'decision_stale' ? say('mcpc.res.stale', 'warn') : say('mcpc.res.failed', 'bad')
})

function act(action: 'confirm' | 'reject') {
  if (!live.value || busy.value) return
  void decisions.answerMcpChange(d.value.id, action)
}
</script>

<template>
  <article class="dc mcc" :class="{ 'dc-settled': !live }" data-testid="decision-card" :data-kind="kind === 'mcp' ? 'mcp_change' : 'skill_change'" :data-status="d.status" :aria-busy="busy || undefined">
    <div class="dc-meta">
      <span v-full-text="asker" class="dc-asker">{{ asker }}</span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p class="mcc-kind" data-testid="mcc-kind">{{ title }}</p>
    <p v-full-text="question" class="dc-question" data-testid="mcc-question">{{ question }}</p>

    <div class="mcc-body" tabindex="0" data-testid="mcc-body"><slot /></div>

    <p v-if="note" class="mcc-note" :data-tone="note.tone" role="status" data-testid="mcc-note">{{ note.text }}</p>

    <div class="mcc-foot">
      <div v-if="live" class="mcc-btns">
        <button type="button" class="dc-opt" :disabled="busy" data-testid="mcc-reject" @click="act('reject')">{{ acting === 'reject' ? t('mcpc.btn.working') : t('mcpc.btn.reject') }}</button>
        <button type="button" class="dc-opt dc-yes" :disabled="busy" data-testid="mcc-confirm" @click="act('confirm')">{{ acting === 'confirm' ? t('mcpc.btn.working') : t('mcpc.btn.confirm') }}</button>
      </div>
      <div v-else class="mcc-btns">
        <button type="button" class="dc-opt dc-yes" data-testid="mcc-got-it" @click="decisions.acknowledge(d.id)">{{ t('mcpc.btn.gotIt') }}</button>
      </div>
    </div>
  </article>
</template>

<style scoped>
.dc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; height: 100%; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); min-width: 0; }
.dc-meta { display: flex; align-items: baseline; gap: 6px; min-width: 0; font-size: 11px; color: var(--ink-faint); }
.dc-asker { flex: 1 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; color: var(--ask-accent); font-weight: 600; }
.dc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.dc-ago { flex: none; }
.mcc-kind { flex: none; margin: 0; font-size: 12px; font-weight: 600; color: var(--ink-2); }
.dc-question { flex: none; margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.mcc-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; padding: 8px 10px; border: 1px solid var(--line-2); border-radius: 9px; background: var(--paper); outline: none; font-size: 12.5px; line-height: 1.5; }
.mcc-body:focus-visible { box-shadow: 0 0 0 2px var(--azure-soft); }
.mcc-note { flex: none; margin: 0; padding: 7px 10px; border-radius: 8px; background: var(--paper-3); color: var(--ink-2); font-size: 12.5px; line-height: 1.55; text-wrap: pretty; line-break: strict; }
.mcc-note[data-tone='warn'] { background: var(--gold-wash); color: var(--gold-ink); }
.mcc-note[data-tone='done'] { background: var(--teal-wash); color: var(--teal-ink); }
.mcc-note[data-tone='bad'] { background: var(--verm-wash); color: var(--verm-ink); }
.mcc-foot { flex: none; display: flex; align-items: center; justify-content: flex-end; }
.mcc-btns { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; }
.dc-opt { font: inherit; font-size: 12.5px; line-height: 1.4; color: var(--azure-strong); background: var(--azure-wash); border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; padding: 7px 14px; cursor: pointer; white-space: nowrap; }
.dc-opt:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 16%, var(--azure-wash)); }
.dc-yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
.dc-yes:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 88%, black); }
.dc-opt:disabled { opacity: 0.5; cursor: not-allowed; }
.dc-settled .mcc-body { opacity: 0.75; }
</style>
