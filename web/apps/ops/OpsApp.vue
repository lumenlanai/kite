<script setup lang="ts">
// 运维：左栏是已连接的服务，右侧是选中那家的费用 / 资源 / 操作记录；「全部」看各家合计与全部操作记录。
// 区块按连接器目录声明的 provides 出现。整页高度固定，只有表格体滚动；提示一律浮层，不往页面里插条幅。
import { computed, onMounted, provide } from 'vue'
import {
  KButton, KEmpty, KFailed, KMain, KMainHead, KRail, KRailGroup, KRailHead, KRailItem, KSelect, KShell, KTabs, KTag, KToast,
  type KiteApp,
} from '../../packages/kite-app-ui/src'
import icon from './icons/ops.svg'
import { HEALTH_TONE, opsList, opsMoney } from './format'
import { t } from './i18n'
import { OPS_KEY, useOps, type Tab } from './ops'
import OpsBilling from './OpsBilling.vue'
import OpsCards from './OpsCards.vue'
import OpsTable from './OpsTable.vue'

const props = defineProps<{ app: KiteApp }>()
const ops = useOps(props.app)
provide(OPS_KEY, ops)
onMounted(() => void ops.start())

// 有费用可报的账号从读取开始就占着这一行，数到了原位换上。
const railSub = computed(() => {
  if (ops.totals.length) return t('ops.rail.monthly', { amount: ops.totals.join(' + ') })
  if (!ops.shown.some((c) => ops.provides(c, 'billing'))) return ''
  return ops.reading ? t('ops.loading') : '—'
})
const title = computed(() => (!ops.shown.length ? t('ops.name') : ops.sel === 'all' ? t('ops.rail.all') : ops.cur?.name ?? t('ops.name')))
const tabs = computed(() => {
  const c = ops.cur
  const activity = { key: 'activity', label: t('ops.tab.activity') }
  return c && ops.provides(c, 'resources') ? [{ key: 'resources', label: t('ops.tab.resources'), count: c.pending ? '—' : ops.resourceTotal(c.resources) }, activity] : [activity]
})
const memberOptions = computed(() => [{ value: '', label: t('ops.filter.all') }, ...ops.members.map((m) => ({ value: m, label: m }))])
const kindOptions = computed(() => [{ value: '', label: t('ops.filter.all') }, ...ops.kindsSeen.map((k) => ({ value: k, label: ops.kindLabel(k) }))])
const unbilledText = computed(() => (ops.unbilled.length ? t('ops.sum.unbilled', { names: opsList(ops.unbilled) }) : ''))
const entry = computed(() => (ops.cur ? ops.entryOf(ops.cur) : undefined))
</script>

<template>
  <div class="ops-root" data-testid="ops-page">
    <KShell>
      <KRail :model-value="ops.sel" :label="t('ops.rail.label')" @update:model-value="ops.choose($event)">
        <KRailHead :title="t('ops.name')" :sub="railSub" :icon="icon" />
        <template v-if="ops.shown.length">
          <KRailGroup :label="t('ops.rail.group.overview')" />
          <KRailItem value="all" :count="ops.shown.length" :meta="ops.attention.length ? t('ops.rail.attention', { n: ops.attention.length }) : ops.reading ? t('ops.loading') : t('ops.rail.allOk')">{{ t('ops.rail.all') }}</KRailItem>
          <KRailGroup :label="t('ops.rail.group.connected')" :count="ops.shown.length" />
          <KRailItem
            v-for="c in ops.shown" :key="c.serviceId" :value="c.serviceId" :tag="c.pending ? undefined : ops.healthName(c)" :tone="c.pending ? undefined : HEALTH_TONE[c.health]"
            :meta="c.pending ? t('ops.loading') : c.billing?.monthToDate ? t('ops.rail.monthly', { amount: opsMoney(c.billing.monthToDate) }) : c.account || '—'"
          >{{ c.name }}</KRailItem>
        </template>
      </KRail>

      <KMain>
        <KMainHead :title="title">
          <!-- 总览：本月合计与要处理的；单家：账号信息，有问题时换成问题与处理入口（同一行原位）。 -->
          <span v-if="ops.shown.length && ops.sel === 'all'" class="ops-line" data-testid="ops-summary">
            {{ t('ops.sum.spent') }} <b>{{ ops.totals.join(' + ') || '—' }}</b>{{ unbilledText }}
            <template v-if="ops.attention.length"> · {{ t('ops.sum.attention', { n: ops.attention.length }) }}{{ ops.attentionText }}</template>
            <template v-else> · {{ ops.reading ? t('ops.loading') : t('ops.sum.allOk') }}</template>
          </span>
          <span v-else-if="ops.cur && !ops.healthLine" class="ops-line" data-testid="ops-account-line">{{ ops.accountLine(ops.cur) }}</span>
          <span v-else-if="ops.cur && ops.healthLine" class="ops-line" :data-h="ops.cur.health" data-testid="ops-health-line">
            {{ ops.healthLine.msg }}
            <button v-if="ops.healthLine.action" type="button" class="k-link" :disabled="!!ops.busy" @click="ops.healthLine.run()">{{ ops.healthLine.action }}</button>
          </span>
          <template #actions>
            <template v-if="ops.cur">
              <KTag v-if="!ops.cur.pending" :tone="HEALTH_TONE[ops.cur.health]" data-testid="ops-health-cap">{{ ops.healthName(ops.cur) }}</KTag>
              <KButton v-if="entry" size="sm" data-testid="ops-policy-open" @click="ops.policy(ops.cur)">{{ t('ops.policy.open') }}</KButton>
              <KButton size="sm" data-testid="ops-settings" @click="ops.settings(ops.cur)">{{ t('ops.settings') }}</KButton>
            </template>
            <KButton variant="primary" size="sm" data-testid="ops-add" @click="ops.connect()">{{ t('ops.add') }}</KButton>
          </template>
        </KMainHead>

        <KFailed v-if="ops.phase === 'failed'" :message="t('ops.loadFailed')" :retry-label="t('ops.retry')" @retry="ops.load()" />
        <div v-else-if="ops.phase === 'loading'" class="ops-loading" role="status">{{ t('ops.loading') }}</div>
        <KEmpty v-else-if="ops.phase === 'denied'" :title="t('ops.denied.title')" data-testid="ops-denied">
          <KButton variant="primary" size="sm" data-testid="ops-allow" @click="ops.allow()">{{ t('ops.denied.allow') }}</KButton>
        </KEmpty>
        <!-- 空态：一个都没连 -->
        <KEmpty v-else-if="!ops.shown.length" :title="t('ops.empty.title')" data-testid="ops-empty">
          <KButton variant="primary" size="sm" data-testid="ops-empty-add" @click="ops.connect()">{{ t('ops.add') }}</KButton>
        </KEmpty>
        <template v-else>
          <div class="ops-top">
            <!-- 全部：各家一格 -->
            <div v-if="ops.sel === 'all'" class="ops-tiles" data-testid="ops-all-tiles">
              <div v-for="c in ops.shown" :key="c.serviceId" class="ops-tile" role="button" tabindex="0" data-testid="ops-tile" @click="ops.choose(c.serviceId)" @keydown.enter="ops.choose(c.serviceId)">
                <div class="ops-tile-h"><b>{{ c.name }}</b><KTag v-if="!c.pending" small :tone="HEALTH_TONE[c.health]">{{ ops.healthName(c) }}</KTag></div>
                <div v-if="c.pending" class="ops-tile-v k-dim">{{ t('ops.loading') }}</div>
                <div v-else-if="c.billing?.status === 'ok'" class="ops-tile-v">{{ t('ops.rail.monthly', { amount: opsMoney(c.billing.monthToDate) }) }}<small>{{ t('ops.tile.balance', { amount: opsMoney(c.billing.balance) }) }}</small></div>
                <div v-else-if="ops.provides(c, 'billing')" class="ops-tile-v k-dim">{{ c.billing?.status === 'permission_denied' ? t('ops.tile.costDenied') : t('ops.tile.costDown') }}<small v-if="ops.provides(c, 'resources')">{{ t('ops.tile.resources', { n: ops.resourceTotal(c.resources) }) }}</small></div>
                <div v-else-if="ops.provides(c, 'resources')" class="ops-tile-v k-dim">{{ t('ops.tile.resources', { n: ops.resourceTotal(c.resources) }) }}</div>
                <div v-else class="ops-tile-v k-dim">{{ c.account }}</div>
                <p class="ops-tile-note">{{ c.health === 'partial' ? t('ops.tile.partialNote') : '' }}</p>
              </div>
            </div>
            <template v-else-if="ops.cur">
              <OpsBilling v-if="ops.provides(ops.cur, 'billing')" />
              <OpsCards v-if="ops.curPlugin" :key="ops.curPlugin.installId" :app="app" :plugin="ops.curPlugin" />
            </template>
            <KTabs :tabs="tabs" :model-value="ops.showResources ? 'resources' : 'activity'" @update:model-value="ops.pickTab($event as Tab)">
              <template #extra>
                <KSelect v-if="ops.showResources && ops.kindsSeen.length > 1" :model-value="ops.kindFilter" :options="kindOptions" :label="t('ops.col.type')" @update:model-value="ops.pickKind($event)" />
                <label v-if="ops.isTeam && !ops.showResources" class="ops-filter">{{ t('ops.filter.member') }}
                  <KSelect v-model="ops.memberFilter" :options="memberOptions" :label="t('ops.filter.member')" data-testid="ops-member-filter" />
                </label>
              </template>
            </KTabs>
          </div>
          <OpsTable />
        </template>
      </KMain>
    </KShell>
    <p v-if="ops.tip" class="ops-tip" role="tooltip" data-testid="ops-terminal-tip">{{ ops.tip }}</p>
    <KToast />
  </div>
</template>

<style scoped>
.ops-tip { position: fixed; right: 24px; top: 72px; z-index: 30; box-sizing: border-box; width: 270px; margin: 0; padding: 10px 12px; border: 1px solid var(--k-line); border-radius: 10px; background: var(--k-paper-2, var(--k-bg)); color: var(--k-text-2); font-size: 12.5px; line-height: 1.6; box-shadow: 0 10px 30px -12px rgba(0, 0, 0, .35); }
.ops-line { flex: 1 1 auto; min-width: 0; overflow: hidden; color: var(--k-text-2); font-size: 13px; line-height: 20px; text-overflow: ellipsis; white-space: nowrap; }
.ops-line b { color: var(--k-text); font-variant-numeric: tabular-nums; }
.ops-line[data-h] { color: var(--k-warn); }
.ops-line[data-h='auth_failed'], .ops-line[data-h='unreachable'] { color: var(--k-bad); }
.ops-loading { flex: 1 1 auto; display: grid; place-items: center; color: var(--k-text-3); font-size: 13px; }
.ops-top { flex: none; display: flex; flex-direction: column; gap: 12px; padding: 12px 16px 0; }
.ops-tiles { display: grid; grid-template-columns: repeat(auto-fill, minmax(200px, 1fr)); gap: 10px; max-height: 240px; overflow-y: auto; }
.ops-tile { padding: 12px 14px; border: var(--k-bw) solid var(--k-line); border-radius: 12px; background: var(--k-surface); cursor: pointer; }
.ops-tile:hover { border-color: var(--k-accent-soft); }
.ops-tile-h { display: flex; min-height: 20px; align-items: center; justify-content: space-between; gap: 8px; }
.ops-tile-v { display: flex; flex-direction: column; min-height: 44px; margin-top: 8px; font-size: 15px; font-weight: 600; }
.ops-tile-v small { font-size: 12px; font-weight: 400; color: var(--k-text-3); }
.ops-tile-note { min-height: 20px; margin: 4px 0 0; color: var(--k-warn); font-size: 12px; }
.ops-filter { display: inline-flex; align-items: center; gap: 6px; color: var(--k-text-3); font-size: 12px; }
@media (max-width: 680px) {
  /* 窄屏：左栏收成一条可横向滑的服务条，把高度还给主区；标题不折成竖排，卡片内容不被截断。 */
  .ops-root :deep(.k-shell) { gap: 8px; padding: 8px 8px 10px; }
  .ops-root :deep(.k-main-head) { flex-wrap: wrap; gap: 8px; padding: 10px 12px; }
  .ops-root :deep(.k-main-head h2) { flex: none; white-space: nowrap; }
  .ops-root :deep(.k-main-actions) { flex: 1 1 100%; flex-wrap: wrap; justify-content: flex-end; margin-left: 0; }
  .ops-root :deep(.k-rail) { padding: 4px 6px; border-radius: 10px; }
  .ops-root :deep(.k-rail-scroll) { display: flex; flex-direction: row; align-items: center; gap: 6px; overflow-x: auto; overflow-y: hidden; padding: 2px; scrollbar-gutter: auto; }
  .ops-root :deep(.k-rail-head) { flex: none; margin: 0 4px 0 0; }
  .ops-root :deep(.k-rail-head span) { display: none; }
  .ops-root :deep(.k-rail-group) { display: none; }
  .ops-root :deep(.k-rail-ind), .ops-root :deep(.k-rail-bead) { display: none; }
  .ops-root :deep(.k-rail-item) { box-sizing: border-box; flex: 0 0 132px; width: 132px; min-height: 36px; margin: 0; padding: 6px 10px; border-color: var(--k-line); border-radius: 8px; }
  .ops-root :deep(.k-rail-item::before), .ops-root :deep(.k-rail-item::after) { display: none; }
  .ops-root :deep(.k-rail-item.is-on) { border-color: var(--k-accent-soft); background: var(--k-accent-bg); }
  .ops-root :deep(.k-rail-meta) { display: none; }
  .ops-root .ops-top { padding: 10px 12px 0; }
  .ops-root .ops-line { font-size: 12.5px; }
  .ops-root .ops-tiles { max-height: 216px; }
}
</style>
