<script setup lang="ts">
// 主持请你决定是否加大会话档案的那张卡（kind=dossier_expand）。
// 卡上说清是哪个会话、现在用了多少、占用最多的几个文件；两个按钮：「先清理」（不加大，随后打开「腾出空间」）与「加大到 X」。
// 点了之后卡留在原位翻成结果句，点「知道了」才收起，卡片大小前后不变；只有你本人在网页上能答。
import { computed, ref } from 'vue'
import { actionFilesHook } from '@lumenlanai/kite-web/hooks'
import { useDecisionsStore } from '../../stores/decisions'
import { agoText } from '../../util/agoText'
import { storageSize } from '../../util/storageSize'
import { vFullText } from '../../directives/fullText'
import { t } from '../../i18n'
import type { DecisionView } from '../../wire/events'

const props = defineProps<{ decision: DecisionView }>()
const decisions = useDecisionsStore()

const d = computed(() => props.decision)
const ask = computed(() => d.value.dossierExpand!)
const live = computed(() => d.value.status === 'pending')
const busy = computed(() => decisions.isBusy(d.value.id))
const asker = computed(() => d.value.asker?.name?.trim() || ask.value.codename)
const asked = computed(() => agoText(d.value.createdAt))
const next = computed(() => storageSize(ask.value.nextLimitBytes))
const title = computed(() => t('dossierExpand.title', { codename: ask.value.codename, next: next.value }))
const body = computed(() => t('dossierExpand.body', { used: storageSize(ask.value.usedBytes), limit: storageSize(ask.value.limitBytes) }))

// 选项值取服务端下发的码：认得出就按码找，认不出按位置（「先清理」在前、「加大」在后）。
function choice(code: 'dossier_expand.cleanup' | 'dossier_expand.approve'): string {
  const codes = d.value.optionCodes ?? []
  const options = d.value.options ?? []
  const at = codes.indexOf(code)
  const index = at >= 0 ? at : code === 'dossier_expand.cleanup' ? 0 : 1
  return codes[index] ?? options[index] ?? code
}
const items = computed(() => [
  { code: 'dossier_expand.cleanup' as const, label: t('decision.choice.dossier_expand.cleanup') },
  { code: 'dossier_expand.approve' as const, label: t('dossierExpand.approveTo', { next: next.value }) },
])

const freeUp = actionFilesHook()?.FreeUp
const freeUpOpen = ref(false)
async function pick(code: 'dossier_expand.cleanup' | 'dossier_expand.approve') {
  if (!live.value || busy.value) return
  const ok = await decisions.answer(d.value.id, choice(code))
  if (ok && code === 'dossier_expand.cleanup' && freeUp) freeUpOpen.value = true
}

const note = computed<{ text: string; tone: 'done' | 'info' | 'warn' } | null>(() => {
  const st = d.value.status
  if (st === 'pending') return null
  if (st === 'answered') {
    const approved = d.value.answerCode === 'dossier_expand.approve' || d.value.answer === choice('dossier_expand.approve')
    return approved
      ? { text: t('dossierExpand.done.approved', { limit: next.value }), tone: 'done' }
      : { text: t('dossierExpand.done.cleanup'), tone: 'info' }
  }
  return { text: t('dossierExpand.done.expired'), tone: 'warn' }
})
</script>

<template>
  <article class="dc dxc" :class="{ 'dc-settled': !live }" data-testid="decision-card" data-kind="dossier_expand" :data-status="d.status" :aria-busy="busy || undefined">
    <div class="dc-meta">
      <span v-full-text="t('dossierExpand.askedBy', { name: asker })" class="dc-asker">{{ t('dossierExpand.askedBy', { name: asker }) }}</span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p v-full-text="title" class="dc-question" data-testid="dxc-title">{{ title }}</p>

    <div class="dxc-body" tabindex="0" data-testid="dxc-body">
      <p class="dxc-text">{{ body }}</p>
      <p v-if="ask.reason" class="dxc-text dxc-reason" data-testid="dxc-reason">{{ t('dossierExpand.reason', { reason: ask.reason }) }}</p>
      <template v-if="ask.largest?.length">
        <p class="dxc-sub">{{ t('dossierExpand.largest') }}</p>
        <ul class="dxc-files" data-testid="dxc-files">
          <li v-for="f in ask.largest" :key="f.path">
            <span class="dxc-path" :title="f.path">{{ f.path }}</span>
            <span class="dxc-size">{{ storageSize(f.bytes) }}<template v-if="f.versions > 1"> {{ t('dossierExpand.versions', { n: f.versions }) }}</template></span>
          </li>
        </ul>
        <p v-if="ask.moreFiles > 0" class="dxc-more">{{ t('dossierExpand.more', { n: ask.moreFiles }) }}</p>
      </template>
    </div>

    <p v-if="note" class="dxc-note" :data-tone="note.tone" role="status" data-testid="dxc-note">{{ note.text }}</p>

    <div class="dxc-foot">
      <template v-if="live">
        <button
          v-for="(it, i) in items"
          :key="it.code"
          type="button"
          class="dc-opt"
          :class="{ 'dc-yes': i === 1 }"
          :disabled="busy"
          data-testid="decision-option"
          @click="pick(it.code)"
        >{{ it.label }}</button>
      </template>
      <button v-else type="button" class="dc-opt dc-yes" data-testid="dxc-ack" @click="decisions.acknowledge(d.id)">{{ t('decision.criteria.ack') }}</button>
    </div>
    <component :is="freeUp" v-if="freeUp && freeUpOpen" :task-id="ask.actionId" :codename="ask.codename" :usage="{ usedBytes: ask.usedBytes, limitBytes: ask.limitBytes }" @close="freeUpOpen = false" @done="freeUpOpen = false" />
  </article>
</template>

<style scoped>
/* 与 DecisionCard / MachineIdentityDecisionCard 共用 .dc 的样子（各自 scoped，这里补齐用到的）。 */
.dc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; height: 100%; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); min-width: 0; }
.dc-meta { display: flex; align-items: baseline; gap: 6px; min-width: 0; font-size: 11px; color: var(--ink-faint); }
.dc-asker { flex: 1 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; color: var(--ask-accent); font-weight: 600; }
.dc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.dc-ago { flex: none; }
.dc-question { flex: none; margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; overflow: hidden; display: -webkit-box; -webkit-line-clamp: 3; -webkit-box-orient: vertical; }

.dxc-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; padding: 8px 10px; border: 1px solid var(--line-2); border-radius: 9px; background: var(--paper); outline: none; font-size: 12.5px; line-height: 1.55; }
.dxc-body:focus-visible { box-shadow: 0 0 0 2px var(--azure-soft); }
.dxc-text { margin: 0; color: var(--ink-2); text-wrap: pretty; line-break: strict; overflow-wrap: anywhere; }
.dxc-reason { margin-top: 6px; color: var(--ink); }
.dxc-sub { margin: 8px 0 4px; font-size: 11.5px; color: var(--ink-faint); }
.dxc-files { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 3px; }
.dxc-files li { display: flex; align-items: baseline; gap: 10px; min-width: 0; }
.dxc-path { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink); }
.dxc-size { flex: none; color: var(--ink-2); font-variant-numeric: tabular-nums; white-space: nowrap; }
.dxc-more { margin: 4px 0 0; font-size: 11.5px; color: var(--ink-faint); }
.dxc-note { flex: none; margin: 0; padding: 7px 10px; border-radius: 8px; background: var(--paper-3); color: var(--ink-2); font-size: 12.5px; line-height: 1.55; text-wrap: pretty; line-break: strict; }
.dxc-note[data-tone='warn'] { background: var(--gold-wash); color: var(--gold-ink); }
.dxc-note[data-tone='done'] { background: var(--teal-wash); color: var(--teal-ink); }
.dxc-foot { flex: none; display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; }
.dc-opt { font: inherit; font-size: 12.5px; line-height: 1.4; color: var(--azure-strong); background: var(--azure-wash); border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; padding: 7px 14px; cursor: pointer; white-space: nowrap; }
.dc-opt:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 16%, var(--azure-wash)); }
.dc-yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
.dc-yes:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 88%, black); }
.dc-opt:disabled { opacity: 0.5; cursor: not-allowed; }
.dc-settled .dxc-body { opacity: 0.75; }
</style>
