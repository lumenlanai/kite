<script setup lang="ts">
// 智能体预览出来、等你本人确认的「移除离线电脑」「合并到新电脑」那张卡（kind=machine_removal / machine_merge）。
// 卡上先说清要动哪台电脑，再列受影响的条数；确认前什么都不会动，操作密码在点确认后由全站的操作密码层来问。
// 点了之后卡留在原位翻成结果，点「知道了」才收起；预览在你看之前变了，就在原位说一句并请智能体重新发起。
import { computed } from 'vue'
import { useDecisionsStore } from '../../stores/decisions'
import { agoText } from '../../util/agoText'
import { vFullText } from '../../directives/fullText'
import { t, tn } from '../../i18n'
import type { DecisionView } from '../../wire/events'

const props = defineProps<{ decision: DecisionView }>()
const decisions = useDecisionsStore()

const d = computed(() => props.decision)
const removal = computed(() => d.value.machineRemoval ?? null)
const merge = computed(() => d.value.machineMerge ?? null)
const asker = computed(() => d.value.asker?.name?.trim() || t('mi.card.someone'))
const asked = computed(() => agoText(d.value.createdAt))
const live = computed(() => d.value.status === 'pending')
const busy = computed(() => decisions.isBusy(d.value.id))
const acting = computed(() => decisions.identityActing[d.value.id] ?? '')

const title = computed(() =>
  removal.value
    ? t('mi.card.removeTitle', { asker: asker.value, name: removal.value.machine.name })
    : t('mi.card.mergeTitle', { asker: asker.value, from: merge.value?.from.name ?? '', into: merge.value?.into.name ?? '' }),
)

const lines = computed<string[]>(() => {
  const out: string[] = []
  const r = removal.value
  if (r) {
    if (r.sessions > 0) out.push(tn('mi.rm.sessions', r.sessions))
    if (r.grants > 0) out.push(tn('mi.rm.grants', r.grants))
    if (r.credentials.affected > 0) out.push(tn('mi.rm.credentials', r.credentials.affected))
    if (r.delegations > 0) out.push(tn('mi.rm.delegations', r.delegations))
    if (!out.length) out.push(t('mi.rm.none'))
    if ((r.attachGrants ?? 0) > 0) out.push(tn('mi.rm.attach', r.attachGrants!))
    if (r.credentials.willExhaust > 0) out.push(tn('mi.rm.exhaust', r.credentials.willExhaust))
    out.push(t('mi.rm.archives'))
    return out
  }
  const m = merge.value
  if (!m) return out
  if (m.carry.sessions > 0) out.push(tn('mi.mg.sessions', m.carry.sessions))
  if (m.carry.grants > 0) out.push(tn('mi.mg.grants', m.carry.grants))
  if (m.carry.delegations > 0) out.push(tn('mi.mg.delegations', m.carry.delegations))
  if (m.carry.commandRules > 0) out.push(tn('mi.mg.rules', m.carry.commandRules))
  if (!out.length) out.push(t('mi.mg.none'))
  if (m.conflicts.length) out.push(tn('mi.mg.conflicts', m.conflicts.length))
  out.push(t('mi.mg.attach'), t('mi.mg.archives'))
  return out
})

const note = computed<{ text: string; tone: 'info' | 'warn' | 'done' } | null>(() => {
  const st = d.value.status
  if (st === 'answered') {
    if (d.value.answer === 'reject') return { text: t('mi.card.rejected'), tone: 'info' }
    if (d.value.answer === 'handled') return { text: t('mi.card.handled'), tone: 'info' }
    return { text: removal.value ? t('mi.card.doneRemove', { name: removal.value.machine.name }) : t('mi.card.doneMerge', { into: merge.value?.into.name ?? '' }), tone: 'done' }
  }
  if (st === 'expired') return { text: t('mi.card.expired'), tone: 'warn' }
  if (st === 'withdrawn') return { text: t('mi.card.handled'), tone: 'info' }
  return null
})

function act(action: 'confirm' | 'reject') {
  if (!live.value || busy.value) return
  void decisions.answerMachineIdentity(d.value.id, action)
}
function acknowledge() {
  decisions.acknowledge(d.value.id)
}
</script>

<template>
  <article class="dc mic" :class="{ 'dc-settled': !live }" data-testid="decision-card" data-kind="machine_identity" :data-sub="removal ? 'removal' : 'merge'" :data-status="d.status" :aria-busy="busy || undefined">
    <div class="dc-meta">
      <span v-full-text="asker" class="dc-asker">{{ asker }}</span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p v-full-text="title" class="dc-question" data-testid="mic-title">{{ title }}</p>

    <div class="mic-body" tabindex="0" data-testid="mic-body">
      <ul class="mic-lines" data-testid="mic-lines"><li v-for="(line, i) in lines" :key="i">{{ line }}</li></ul>
    </div>

    <p v-if="note" class="mic-note" :data-tone="note.tone" role="status" data-testid="mic-note">{{ note.text }}</p>

    <div class="mic-foot">
      <template v-if="live">
        <p class="mic-faint mic-pw">{{ t('mi.pw') }}</p>
        <div class="mic-btns">
          <button type="button" class="dc-opt" :disabled="busy" data-testid="mic-reject" @click="act('reject')">{{ acting === 'reject' ? t('mi.card.rejecting') : t('mi.card.reject') }}</button>
          <button type="button" class="dc-opt dc-yes" :disabled="busy" data-testid="mic-confirm" @click="act('confirm')">
            {{ acting === 'confirm' ? t('mi.card.confirming') : removal ? t('mi.card.confirmRemove') : t('mi.card.confirmMerge') }}
          </button>
        </div>
      </template>
      <div v-else class="mic-btns">
        <button type="button" class="dc-opt dc-yes" data-testid="mic-got-it" @click="acknowledge">{{ t('mi.card.gotIt') }}</button>
      </div>
    </div>
  </article>
</template>

<style scoped>
/* 与 DecisionCard / StorageCleanupDecisionCard 共用 .dc 的样子（那几条是各自 scoped，这里补齐用到的）。 */
.dc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; height: 100%; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); min-width: 0; }
.dc-meta { display: flex; align-items: baseline; gap: 6px; min-width: 0; font-size: 11px; color: var(--ink-faint); }
.dc-asker { flex: 1 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; color: var(--ask-accent); font-weight: 600; }
.dc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.dc-ago { flex: none; }
.dc-question { flex: none; margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }

.mic-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; padding: 8px 10px; border: 1px solid var(--line-2); border-radius: 9px; background: var(--paper); outline: none; font-size: 12.5px; line-height: 1.5; }
.mic-body:focus-visible { box-shadow: 0 0 0 2px var(--azure-soft); }
.mic-lines { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 5px; }
.mic-lines li { position: relative; padding-left: 14px; color: var(--ink-2); overflow-wrap: anywhere; }
.mic-lines li::before { content: ''; position: absolute; left: 2px; top: 7px; width: 5px; height: 5px; border-radius: 50%; background: var(--ink-faint); }
.mic-faint { color: var(--ink-faint); font-size: 12px; }
.mic-note { flex: none; margin: 0; padding: 7px 10px; border-radius: 8px; background: var(--paper-3); color: var(--ink-2); font-size: 12.5px; line-height: 1.55; text-wrap: pretty; line-break: strict; }
.mic-note[data-tone='warn'] { background: var(--gold-wash); color: var(--gold-ink); }
.mic-note[data-tone='done'] { background: var(--teal-wash); color: var(--teal-ink); }
.mic-note[data-tone='bad'] { background: var(--verm-wash); color: var(--verm-ink); }
.mic-foot { flex: none; display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.mic-pw { margin: 0; min-width: 0; }
.mic-btns { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; margin-left: auto; }
.dc-opt { font: inherit; font-size: 12.5px; line-height: 1.4; color: var(--azure-strong); background: var(--azure-wash); border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; padding: 7px 14px; cursor: pointer; white-space: nowrap; }
.dc-opt:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 16%, var(--azure-wash)); }
.dc-yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
.dc-yes:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 88%, black); }
.dc-opt:disabled { opacity: 0.5; cursor: not-allowed; }
.dc-settled .mic-body { opacity: 0.75; }
</style>
