<script setup lang="ts">
// 资源 / 操作记录表：只在表体内滚动，滚到底再取下一页；行上的动作是资源自带的 actionCalls，每个按钮只发一次。
import { computed } from 'vue'
import { KButton, KFailed, KTable, KTag, type KTableColumn, type KTableRow } from '../../packages/kite-app-ui/src'
import { RISK_KEY, opsTime } from './format'
import { t, type MessageKey } from './i18n'
import terminalIcon from './icons/terminal.svg'
import { useOpsState } from './ops'
import type { OpsCallView } from '../../src/wire/events'

const ops = useOpsState()

const resourceColumns = computed<KTableColumn[]>(() => [
  { key: 'name', label: t('ops.col.name') }, { key: 'kind', label: t('ops.col.type'), nowrap: true }, { key: 'state', label: t('ops.col.status'), nowrap: true },
  { key: 'region', label: t('ops.col.region'), nowrap: true }, { key: 'detail', label: t('ops.col.detail') }, { key: 'actions', label: t('ops.col.actions'), align: 'right' },
])
const activityColumns = computed<KTableColumn[]>(() => [
  { key: 'time', label: t('ops.col.time'), nowrap: true }, { key: 'who', label: t('ops.col.who'), nowrap: true }, { key: 'where', label: t('ops.col.where') },
  { key: 'what', label: t('ops.col.what') }, { key: 'level', label: t('ops.col.level'), nowrap: true }, { key: 'result', label: t('ops.col.result'), nowrap: true },
])

const resourceKey = (r: KTableRow) => `${r.kind}/${r.region ?? ''}/${r.id}`
const stateLabel = (s: string) => (['running', 'stopped', 'pending', 'active', 'warning', 'unknown'].includes(s) ? t(`ops.state.${s}` as MessageKey) : s)
const stateTone = (s: string) => (['running', 'active', 'verified'].includes(s) ? '' : ['pending', 'warning'].includes(s) ? 'is-warn' : 'is-neutral')
const resultKey = (s: string): MessageKey => {
  if (s === 'succeeded') return 'ops.result.done'
  if (s === 'rejected') return 'ops.result.rejected'
  if (s === 'expired') return 'ops.result.expired'
  if (s === 'awaiting_confirmation') return 'ops.result.pending'
  if (s === 'unknown') return 'ops.result.unknown'
  if (s === 'stale') return 'ops.result.stale'
  if (s === 'confirmed' || s === 'running') return 'ops.result.running'
  return 'ops.result.failed'
}
const actorName = (a: OpsCallView) => (a.who.kind === 'me' ? t('ops.who.me') : a.who.kind === 'app' ? a.who.appName || a.who.name : a.who.name)
const riskTone = (r: OpsCallView['risk']): 'warn' | 'bad' | 'info' | 'neutral' => (r === 'cost' ? 'warn' : r === 'delete' ? 'bad' : r === 'write' ? 'info' : 'neutral')
const unavailable = computed(() => !ops.resKinds.length && ops.resStatus && ops.resStatus !== 'ok' && ops.resStatus !== 'empty')
</script>

<template>
  <div class="ops-tablebox" data-testid="ops-table">
    <KFailed v-if="ops.tableFailed" :message="t('ops.table.failed')" :retry-label="t('ops.retry')" @retry="ops.refreshTable()" />
    <KTable
      v-else-if="ops.showResources" :columns="resourceColumns" :rows="ops.resRows" :row-key="resourceKey" :has-more="ops.hasMore" :loading="ops.loadingMore" @more="ops.more()"
    >
      <template #cell-name="{ row }"><b class="ops-nm">{{ row.name }}</b></template>
      <template #cell-kind="{ row }">{{ ops.kindLabel(row.kind) }}</template>
      <template #cell-state="{ row }"><span class="k-dot" :class="stateTone(row.state)"></span>{{ stateLabel(row.state) }}</template>
      <template #cell-region="{ row }">{{ ops.region.regionLabel(row) }}</template>
      <template #cell-detail="{ row }"><span class="k-dim">{{ row.detail }}</span></template>
      <template #cell-actions="{ row }">
        <span class="ops-acts">
          <KButton v-if="ops.canTerminal(row)" size="sm" class="ops-terminal" data-testid="ops-terminal" @click="ops.openTerminal(row)">
            <i v-if="ops.terminalCount(row)" class="ops-dot" aria-hidden="true"></i>
            <i v-else-if="row.terminal.state === 'ready'" class="ops-ticon" :style="{ '--src': `url(&quot;${terminalIcon}&quot;)` }" aria-hidden="true"></i>
            {{ ops.terminalLabel(row) }}
          </KButton>
          <KButton
            v-for="a in row.actionCalls ?? []" :key="a.action + a.tool" size="sm" :class="{ 'ops-danger': a.risk === 'delete' }" :data-act="a.action" :disabled="!!ops.busy"
            @click="ops.runAction(row, a)"
          >{{ a.label }}</KButton>
          <KButton v-if="ops.canOpenDevice(row)" size="sm" data-act="open_device" @click="ops.openDevice(row)">{{ t('ops.act.open_device') }}</KButton>
          <KButton v-if="ops.canRelease(row)" size="sm" class="ops-danger" data-act="release" @click="ops.release(row)">{{ t('ops.act.release') }}</KButton>
          <span v-if="ops.thirdParty(ops.cur, row)" class="ops-third" data-testid="ops-third-party">{{ t('ops.thirdParty') }}</span>
        </span>
      </template>
      <template #empty>
        <div v-if="ops.region.regional && !ops.cur?.pending" data-testid="ops-region-empty">{{ ops.region.emptyText }}
          <button v-if="ops.region.bad.length && (ops.kindFilter || !ops.region.nextLabel)" type="button" class="k-link" :disabled="!!ops.region.working" data-testid="ops-region-retry" @click="ops.region.retry()">{{ t('ops.retry') }}</button>
          <button v-if="ops.region.nextLabel" type="button" class="k-link" :disabled="ops.region.reading" data-testid="ops-region-next" @click="ops.region.expand()">{{ ops.region.nextLabel }}</button>
        </div>
        <div v-else-if="unavailable" data-testid="ops-res-unavailable">{{ t('ops.res.unavailable') }} <button type="button" class="k-link" @click="ops.load(true)">{{ t('ops.res.reload') }}</button></div>
        <template v-else>
          <div v-if="ops.cur?.pending" data-testid="ops-res-reading">{{ t('ops.loading') }}</div>
          <div v-else data-testid="ops-res-empty">{{ t(ops.resUnread ? 'ops.res.unread' : ops.resStatus === 'unreachable' ? 'ops.res.unavailable' : 'ops.res.empty') }} <button v-if="ops.resStatus === 'unreachable'" type="button" class="k-link" @click="ops.refreshTable()">{{ t('ops.res.reload') }}</button></div>
          <div v-if="ops.resourceCounts">{{ ops.resourceCounts }}</div>
        </template>
      </template>
      <template #foot>
        <template v-if="ops.region.regional">
          <span class="ops-foot-text" data-testid="ops-region-foot">{{ ops.region.foot }}</span>
          <template v-if="ops.resRows.length">
            <button v-if="ops.region.bad.length" type="button" class="k-link" :disabled="!!ops.region.working" data-testid="ops-region-retry" @click="ops.region.retry()">{{ t('ops.retry') }}</button>
            <button v-if="ops.region.nextLabel" type="button" class="k-link" :disabled="ops.region.reading" data-testid="ops-region-next" @click="ops.region.expand()">{{ ops.region.nextLabel }}</button>
          </template>
        </template>
        <template v-else-if="!ops.cur?.pending && !ops.resUnread">{{ t('ops.table.count', { n: ops.rowCount }) }}</template>
      </template>
    </KTable>
    <KTable v-else :columns="activityColumns" :rows="ops.calls" row-key="callId" :has-more="ops.hasMore" :loading="ops.loadingMore" @more="ops.more()">
      <template #cell-time="{ row }"><span class="k-dim k-nowrap">{{ opsTime(row.createdAt) }}</span></template>
      <template #cell-who="{ row }">{{ actorName(row) }}</template>
      <template #cell-where="{ row }"><span class="k-dim">{{ ops.callWhere(row) }}</span></template>
      <template #cell-what="{ row }">{{ ops.callWhat(row) }}</template>
      <template #cell-level="{ row }"><KTag small :tone="riskTone(row.risk)">{{ t(RISK_KEY[row.risk as OpsCallView['risk']]) }}</KTag></template>
      <template #cell-result="{ row }"><span :class="{ 'k-dim': row.status === 'succeeded' }">{{ t(resultKey(row.status)) }}</span></template>
      <template #empty><div data-testid="ops-act-empty">{{ t('ops.act.empty') }}</div></template>
      <template #foot>{{ t('ops.table.count', { n: ops.rowCount }) }}</template>
    </KTable>
  </div>
</template>

<style scoped>
.ops-tablebox { flex: 1 1 auto; display: flex; flex-direction: column; min-height: 0; padding: 12px 16px 16px; }
/* 页脚定高：提示与按钮出现、消失都不改变表格和各行的位置。 */
.ops-tablebox :deep(.k-table-foot) { flex: none; box-sizing: border-box; height: 41px; padding: 0 12px; }
/* 空态占满表体，页脚与有行时在同一处。 */
.ops-tablebox :deep(.k-table-empty) { flex: 1 1 auto; }
.ops-tablebox :deep(.k-table-empty .k-link + .k-link) { margin-left: 8px; }
.ops-foot-text { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ops-tablebox :deep(.k-table-foot .k-link) { flex: none; font-size: 12px; white-space: nowrap; }
.ops-tablebox .k-link:disabled { color: var(--k-text-3); cursor: default; }
.ops-terminal { display: inline-flex; align-items: center; justify-content: center; gap: 5px; box-sizing: border-box; width: 96px; white-space: nowrap; }
.ops-ticon { flex: none; width: 12px; height: 12px; background: currentColor; -webkit-mask: var(--src) center / contain no-repeat; mask: var(--src) center / contain no-repeat; }
.ops-dot { flex: none; width: 6px; height: 6px; border-radius: 50%; background: var(--k-ok); }
.ops-nm { font-weight: 600; }
.ops-acts { display: inline-flex; align-items: center; justify-content: flex-end; gap: 6px; }
.ops-danger { color: var(--k-bad); }
.ops-third { color: var(--k-text-3); font-size: 12px; white-space: nowrap; }
</style>
