<script setup lang="ts">
// 行动页「运行记录」（牵线 J4）：最新的在上，裁定、派出、审查、合入、换主持、状态变化各有各的标记。
import { computed } from 'vue'
import type { ActionLogEntry } from '../../api/actionDossier'
import { t, locale, type MessageKey } from '../../i18n'
import { actionCodenameZh } from '../../i18n/actionCodename'

const props = defineProps<{ entries: ActionLogEntry[] }>()

const KINDS = ['decision', 'dispatch', 'review', 'merge', 'handoff', 'state', 'note'] as const
const rows = computed(() => [...props.entries].sort((a, b) => (a.at < b.at ? 1 : a.at > b.at ? -1 : b.id - a.id)))
const kindOf = (k: string) => ((KINDS as readonly string[]).includes(k) ? k : 'note')
function kindText(k: string): string {
  return t(`actionCodename.log.${kindOf(k)}` as MessageKey)
}
// 送不到的答复：relay 在 refs 里标出码（code:decision_undeliverable.<原因>）与电脑名（machine:<名>），这里按语言出文案；
// 认不得的码、或旧记录没有码，就显示 relay 写的那句话。
function bodyText(e: ActionLogEntry): string {
  const code = e.refs?.find((r) => r.startsWith('code:decision_undeliverable.'))
  if (!code) return e.body
  const key = `actionCodename.log.undeliverable.${code.slice('code:decision_undeliverable.'.length)}`
  if (!(key in actionCodenameZh)) return e.body
  const machine = e.refs?.find((r) => r.startsWith('machine:'))?.slice('machine:'.length)
  return t(key as MessageKey, { machine: machine || t('actionCodename.log.thisMachine') })
}
function timeText(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  return d.toLocaleString(locale.value === 'en' ? 'en-US' : 'zh-CN', { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit', hour12: false })
}
</script>

<template>
  <p v-if="!rows.length" class="alg-empty" data-testid="action-log-empty">{{ t('actionCodename.log.empty') }}</p>
  <ol v-else class="alg" data-testid="action-log">
    <li v-for="e in rows" :key="e.id" :data-kind="kindOf(e.kind)">
      <span class="alg-node" aria-hidden="true"></span>
      <div class="alg-main">
        <div class="alg-meta">
          <span class="alg-kind">{{ kindText(e.kind) }}</span>
          <time class="wb-faint" :datetime="e.at">{{ timeText(e.at) }}</time>
        </div>
        <p class="alg-body">{{ bodyText(e) }}</p>
      </div>
    </li>
  </ol>
</template>

<style scoped>
.alg { position: relative; margin: 0; padding: 0 0 0 18px; list-style: none; }
.alg::before { content: ''; position: absolute; left: 4px; top: 8px; bottom: 8px; border-left: 1px solid var(--line); }
.alg li { position: relative; padding: 8px 0 12px; }
.alg-node { position: absolute; left: -18px; top: 13px; width: 9px; height: 9px; box-sizing: border-box; border-radius: 50%; border: 1.5px solid var(--ink-faint); background: var(--paper); }
.alg li[data-kind='decision'] .alg-node { border-color: var(--azure); background: var(--azure-wash); }
.alg li[data-kind='dispatch'] .alg-node { border-color: var(--teal); }
.alg li[data-kind='review'] .alg-node { border-color: var(--gold); }
.alg li[data-kind='merge'] .alg-node { border-color: var(--teal); background: var(--teal); }
.alg li[data-kind='handoff'] .alg-node { border-color: var(--azure); background: var(--azure); }
.alg-meta { display: flex; align-items: baseline; gap: 10px; font-size: 12px; }
.alg-kind { padding: 0 8px; border-radius: 999px; background: var(--paper-3); color: var(--ink-2); font-size: 11.5px; }
.alg li[data-kind='decision'] .alg-kind, .alg li[data-kind='handoff'] .alg-kind { background: var(--azure-wash); color: var(--azure-ink); }
.alg li[data-kind='review'] .alg-kind { background: var(--gold-wash); color: var(--gold-ink); }
.alg li[data-kind='dispatch'] .alg-kind, .alg li[data-kind='merge'] .alg-kind { background: var(--teal-wash); color: var(--teal-ink); }
.alg-body { margin: 4px 0 0; font-size: 13px; line-height: 1.7; color: var(--ink); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.alg-empty { margin: 0; padding: 28px; border: 1px dashed var(--line); border-radius: 11px; text-align: center; color: var(--ink-faint); font-size: 13px; }
</style>
