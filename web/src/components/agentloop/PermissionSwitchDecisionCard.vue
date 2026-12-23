<script setup lang="ts">
// 智能体申请给一个对话换权限的卡（kind=permission_switch）：只有用户本人在网页上能答，同意才换。
// 卡上写现在的档、要换成的档能做什么、理由、什么时候换和要停掉什么；答复带回这一份的 snapshot。
// 内容变过时服务端更新这张卡并拒掉旧的答复：卡留在原位，用浮层请用户再看一眼。
import { computed, watch } from 'vue'
import { toastError } from '../../composables/useToast'
import { vFullText } from '../../directives/fullText'
import { interpolate, locale, t } from '../../i18n'
import { chatPermissionMessages } from '../../i18n/chatPermission'
import { useAgentFactsStore } from '../../stores/agentFacts'
import { useDecisionsStore } from '../../stores/decisions'
import { useFleetStore } from '../../stores/fleet'
import { agoText } from '../../util/agoText'
import { permissionAskLines, permissionAskOf, permissionLabel } from '../../util/chatPermission'
import { sessionTreeLabel } from '../../util/format'
import type { DecisionView } from '../../wire/events'

const props = defineProps<{ decision: DecisionView }>()
const decisions = useDecisionsStore()
const fleet = useFleetStore()
const facts = useAgentFactsStore()

const d = computed(() => props.decision)
const w = computed(() => chatPermissionMessages[locale.value].card)
const ask = computed(() => permissionAskOf(d.value)!)
const busy = computed(() => decisions.isBusy(d.value.id))
const session = computed(() => fleet.sessions.find((x) => x.id === d.value.sessionId))
const target = computed(() => session.value ?? { agent: '' })
const machine = computed(() => fleet.machines.find((m) => m.id === (session.value?.machineId ?? d.value.machineId)))
const machineName = computed(() => machine.value?.displayName || machine.value?.hostname || machine.value?.id || '')
const treeName = (title: string | undefined) => (title?.trim() ? sessionTreeLabel({ id: '', title: title.trim() }) : '')
const title = computed(() => interpolate(w.value.title, {
  asker: treeName(d.value.asker?.name) || t('decision.fallbackAsker'),
  session: treeName(session.value?.title) || treeName(d.value.sessionTitle) || t('sm.session.fallback'),
  mode: permissionLabel(target.value, machine.value, ask.value.mode),
}))
const lines = computed(() => permissionAskLines(ask.value, target.value, machine.value, session.value ? facts.bySession(session.value).display : t('sm.agent.fallback')))
// 正看着这张卡时内容被更新。
watch(() => [d.value.id, ask.value.snapshot] as const, ([id, snapshot], [oldId, old]) => {
  if (id === oldId && snapshot !== old) toastError(w.value.stale)
})
// 选项与「同意才执行」的卡同一约定：第一个是同意，第二个是不同意。
function answer(i: 0 | 1) {
  const value = d.value.options?.[i]
  if (value && !busy.value) void decisions.answer(d.value.id, value)
}
</script>

<template>
  <article class="psc" data-testid="decision-card" data-kind="permission_switch" :aria-busy="busy || undefined">
    <div class="psc-meta"><span v-full-text="machineName" class="psc-asker">{{ machineName }}</span><span>{{ agoText(d.createdAt) }}</span></div>
    <p v-full-text="title" class="psc-q" data-testid="psc-title">{{ title }}</p>
    <div class="psc-lines" tabindex="0"><p v-for="l in lines" :key="l" class="psc-line" data-testid="psc-line">{{ l }}</p></div>
    <div class="psc-acts">
      <button type="button" class="psc-opt" :disabled="busy || !d.options?.[1]" data-testid="psc-no" @click="answer(1)">{{ w.no }}</button>
      <button type="button" class="psc-opt yes" :disabled="busy || !d.options?.[0]" data-testid="psc-yes" @click="answer(0)">{{ w.yes }}</button>
    </div>
  </article>
</template>

<style scoped>
.psc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; height: 100%; min-width: 0; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); }
.psc-meta { flex: none; display: flex; gap: 6px; font-size: 11px; color: var(--ink-faint); }
.psc-asker { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ask-accent); font-weight: 600; }
.psc-q { flex: none; margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); text-wrap: pretty; line-break: strict; overflow-wrap: anywhere; overflow: hidden; display: -webkit-box; -webkit-line-clamp: 3; -webkit-box-orient: vertical; }
/* 理由可能很长：只在这一段里滚动，按钮始终看得见。 */
.psc-lines { flex: 0 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; display: flex; flex-direction: column; gap: 8px; }
.psc-line { flex: none; margin: 0; font-size: 12.5px; line-height: 1.55; color: var(--ink-2); text-wrap: pretty; line-break: strict; overflow-wrap: anywhere; }
.psc-acts { flex: none; display: flex; justify-content: flex-end; gap: 8px; margin-top: auto; padding-top: 6px; }
.psc-opt { font: inherit; font-size: 12.5px; color: var(--azure-strong); background: var(--azure-wash); border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; padding: 7px 14px; cursor: pointer; }
.psc-opt.yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
.psc-opt:disabled { opacity: .5; cursor: not-allowed; }
</style>
