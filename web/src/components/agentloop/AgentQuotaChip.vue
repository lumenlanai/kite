<script setup lang="ts">
// 行动页主对话标题行里的智能体额度：紧挨「上下文」左侧，横向、窄。
// 默认只显示最该看的那一项（最快用完的窗口，规则见 @/util/agentQuotaWindows），点开看全部窗口与重置时间；
// 账户余额（DeepSeek）走同一个芯片：圆环置空、文字是金额，用完了圆环红色满格；
// 额度只在用户点刷新时才读的智能体，没有读数时芯片只说「点刷新查看额度」。
// 刷新按钮常驻。数据、缓存与 5 分钟轮询与侧栏额度挂件同一条通路（@/composables/useAgentQuota）。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import AnchoredPopover from '../AnchoredPopover.vue'
import MeterRing from '../MeterRing.vue'
import { useFleetStore } from '../../stores/fleet'
import { useAgentQuota, useAgentQuotaContext } from '../../composables/useAgentQuota'
import { formatBalance, primaryQuotaWindow, quotaWindowViews, sortQuotaByUrgency, type QuotaWindowView } from '../../util/agentQuotaWindows'
import { sessionIdentityLabel } from '../../util/format'
import { t, locale } from '../../i18n'
import type { Session } from '../../wire/view'

const props = defineProps<{ session: Session }>()

const fleet = useFleetStore()
const context = useAgentQuotaContext(() => props.session)
const { entry, eligible, request } = useAgentQuota(context)

const uid = `aqc-${Math.random().toString(36).slice(2, 9)}`
const open = ref(false)
const chipBtn = ref<HTMLButtonElement | null>(null)

// 重算「预计用完」要用当前时刻；额度每 5 分钟才变一次，按分钟走一格就够。
const nowMs = ref(Date.now())
const clock = setInterval(() => (nowMs.value = Date.now()), 60_000)
onBeforeUnmount(() => clearInterval(clock))

const views = computed(() => quotaWindowViews(entry.value?.data?.buckets, nowMs.value))
const sorted = computed(() => sortQuotaByUrgency(views.value))
const primary = computed(() => primaryQuotaWindow(views.value))
const stale = computed(() => !!entry.value?.data && !!entry.value.stale)
const balances = computed(() => entry.value?.data?.balances ?? [])
const balance = computed(() => balances.value[0] ?? null)
// 密钥没配好 / 用不了：旧值下面写原因，不再说「可能不是最新」。
const keyProblem = computed(() => entry.value?.errorCode === 'key_missing' || entry.value?.errorCode === 'key_invalid')

type ChipState = 'value' | 'balance' | 'unobtainable' | 'manual' | 'loading' | 'unsupported' | 'unavailable' | 'empty'
const state = computed<ChipState>(() => {
  const e = entry.value
  if (primary.value) return 'value'
  if (balance.value) return 'balance'
  // Grok 没用 grok.com 账号登录：额度读不到，芯片写字说清楚，不留空白。
  if (e?.errorCode === 'grok_login_required') return 'unobtainable'
  if (e?.errorCode === 'refresh_on_request') return 'manual'
  if (e?.status === 'unsupported') return 'unsupported'
  if (e?.data?.status === 'ok') return 'empty'
  if (!e?.status && (e?.loading || eligible.value)) return 'loading'
  return 'unavailable'
})

function pctText(n: number): string {
  return String(Math.max(0, Math.min(100, Math.round(n))))
}

function chipText(w: QuotaWindowView | null): string {
  switch (state.value) {
    case 'value':
      if (!w) return ''
      if (w.unlimited) return t('agentQuota.chip.unlimited', { window: w.shortLabel })
      if (w.remainingPercent <= 0) return t('agentQuota.chip.out', { window: w.shortLabel })
      return t('agentQuota.chip.left', { window: w.shortLabel, pct: pctText(w.remainingPercent) })
    case 'balance':
      return balance.value?.exhausted ? t('agentQuota.chip.balanceOut') : t('agentQuota.chip.balance', { amount: formatBalance(balance.value!, locale.value) })
    case 'unobtainable':
      return t('agentQuota.chip.unobtainable')
    case 'manual':
      return t('agentQuota.chip.manual')
    case 'loading':
      return t('agentQuota.chip.loading')
    case 'unsupported':
      return t('agentQuota.chip.unsupported')
    case 'empty':
      return t('agentQuota.chip.empty')
    default:
      return t('agentQuota.chip.unavailable')
  }
}
// 窄位只留数字：「剩 18%」；没有数字可看时只留「额度 —」。
function chipShort(w: QuotaWindowView | null): string {
  if (state.value === 'loading') return t('agentQuota.chip.loadingShort')
  if (state.value === 'balance' && balance.value) return balance.value.exhausted ? t('agentQuota.chip.outShort') : formatBalance(balance.value, locale.value)
  if (state.value !== 'value' || !w) return t('agentQuota.chip.noneShort')
  if (w.unlimited) return t('agentQuota.unlimited')
  if (w.remainingPercent <= 0) return t('agentQuota.chip.outShort')
  return t('agentQuota.chip.leftShort', { pct: pctText(w.remainingPercent) })
}

// 用户看得懂的状态说明：不转述机器端原文（那是给排查用的），按状态与原因码查自己的文案。
const reason = computed(() => {
  if (context.value && !context.value.online) return t('agentQuota.chip.reason.offline')
  const e = entry.value
  if (e?.errorCode === 'grok_login_required') return t('agentQuota.chip.reason.accountLogin')
  if (e?.status === 'unsupported') {
    return e.errorCode === 'daemon_upgrade_required'
      ? t('agentQuota.chip.reason.upgrade')
      : t('agentQuota.chip.reason.unsupported')
  }
  if (e?.errorCode === 'refresh_on_request') return t('agentQuota.chip.reason.manual')
  if (e?.errorCode === 'key_missing') return t('agentQuota.chip.reason.keyMissing')
  if (e?.errorCode === 'key_invalid') return t('agentQuota.chip.reason.keyInvalid')
  if (e?.errorCode === 'usage_parse_failed') return t('agentQuota.chip.reason.unreadable')
  if (e?.status === 'not_logged_in') return t('agentQuota.chip.reason.notLoggedIn')
  if (e?.status === 'timeout') return t('agentQuota.chip.reason.timeout')
  if (e?.errorCode === 'daemon_offline') return t('agentQuota.chip.reason.offline')
  if (e?.status && e.status !== 'ok') return t('agentQuota.chip.reason.unavailable')
  if (!eligible.value && !e?.data) return t('agentQuota.waitingConnection')
  return ''
})

function timeLabel(ms: number): string {
  if (!ms) return ''
  const d = new Date(ms)
  if (Number.isNaN(d.getTime())) return ''
  const sameDay = new Date(nowMs.value).toDateString() === d.toDateString()
  // 跟着界面语言走，不跟浏览器语言：中文界面里不该冒出「AM / PM」。
  return d.toLocaleString(
    locale.value === 'zh' ? 'zh-CN' : 'en-US',
    sameDay ? { hour: '2-digit', minute: '2-digit' } : { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit' },
  )
}
const updatedText = computed(() => {
  const ms = entry.value?.fetchedAtMs ?? entry.value?.data?.fetchedAtMs
  const label = ms ? timeLabel(ms) : ''
  return label ? t('agentQuota.updated', { time: label }) : ''
})
const accountText = computed(() => {
  const c = context.value
  return c ? `${fleet.machineLabel(c.machineId)} · ${sessionIdentityLabel(c.agent, c.vendor)}` : ''
})

const chipLabel = computed(() => {
  const parts = [t('agentQuota.title'), chipText(primary.value)]
  if (stale.value) parts.push(t('agentQuota.chip.staleShort'))
  if ((state.value === 'unavailable' || state.value === 'unobtainable') && reason.value) parts.push(reason.value)
  return parts.join(locale.value === 'zh' ? '，' : ', ')
})

// 刷新：在展开层右下角；进行中显示「刷新中…」；手动刷新没成功时，左边那句换成看得懂的提示，几秒后复原。
const refreshFailed = ref(false)
let manual = false
let failTimer: ReturnType<typeof setTimeout> | null = null
function refresh() {
  refreshFailed.value = false
  manual = request(true, 'user')
}
watch(
  () => !!entry.value?.loading,
  (loading, was) => {
    if (!was || loading || !manual) return
    manual = false
    const status = entry.value?.status
    if (status && status !== 'ok' && status !== 'unsupported') {
      refreshFailed.value = true
      if (failTimer) clearTimeout(failTimer)
      failTimer = setTimeout(() => (refreshFailed.value = false), 6000)
    }
  },
)
onBeforeUnmount(() => {
  if (failTimer) clearTimeout(failTimer)
})
const refreshDisabled = computed(() => !eligible.value || !!entry.value?.loading)
const refreshLabel = computed(() => {
  if (entry.value?.loading) return t('agentQuota.refreshing')
  if (!eligible.value) return t('agentQuota.chip.refreshOffline')
  return t('agentQuota.chip.refresh')
})

// 展开 / 收起：再点一次、点外面、按 Esc 都收起（Esc 把焦点还给额度按钮）——浮层由 AnchoredPopover 承载。
// 默认与额度右对齐；额度靠左（窄窗口下页面上下堆叠时）放不下它自己改成左对齐，始终留在视口里。
const POP_WIDTH = 264
function toggle() {
  open.value = !open.value
}
watch(
  () => props.session.id,
  () => {
    open.value = false
    refreshFailed.value = false
  },
)

</script>

<template>
  <div
    v-if="context"
    class="aqc"
    :class="[`st-${state}`, primary ? `lv-${primary.level}` : balance?.exhausted ? 'lv-critical' : '', { stale, open }]"
    data-testid="companion-quota"
  >
    <button
      ref="chipBtn"
      type="button"
      class="aqc-chip"
      :aria-expanded="open"
      :aria-controls="`${uid}-pop`"
      :aria-label="chipLabel"
      :title="chipLabel"
      data-testid="companion-quota-toggle"
      @click="toggle"
    >
      <MeterRing
        :used="primary && !primary.unlimited ? primary.usedPercent : balance?.exhausted ? 100 : 0"
        :level="primary?.level ?? (balance?.exhausted ? 'critical' : 'ok')"
        :empty="state !== 'value' && !(state === 'balance' && balance?.exhausted)"
        :dim="stale"
      />
      <span class="aqc-text aqc-full" data-testid="companion-quota-text">{{ chipText(primary) }}</span>
      <span class="aqc-text aqc-short" aria-hidden="true">{{ chipShort(primary) }}</span>
      <i v-if="stale" class="aqc-stale-dot" aria-hidden="true"></i>
    </button>
    <AnchoredPopover :open="open" :anchor="chipBtn" placement="bottom-end" :width="POP_WIDTH" role="region" :label="t('agentQuota.title')" testid="companion-quota-pop" @close="open = false">
      <div :id="`${uid}-pop`" class="aqc-pop">
        <div class="aqc-pop-head">
          <span class="aqc-pop-title">{{ t('agentQuota.title') }}</span>
          <span class="aqc-pop-account" :title="accountText">{{ accountText }}</span>
        </div>
        <ul v-if="sorted.length" class="aqc-list">
          <li v-for="w in sorted" :key="w.key" class="aqc-item" data-testid="companion-quota-window">
            <div class="aqc-row">
              <span class="aqc-label" :title="w.label">{{ w.label }}</span>
              <span class="aqc-pct" :class="`lv-${w.level}`">
                {{
                  w.unlimited
                    ? t('agentQuota.unlimited')
                    : w.remainingPercent <= 0
                      ? t('agentQuota.chip.outShort')
                      : t('agentQuota.chip.leftShort', { pct: pctText(w.remainingPercent) })
                }}
              </span>
            </div>
            <div v-if="!w.unlimited" class="aqc-bar"><i :class="`lv-${w.level}`" :style="{ width: `${w.usedPercent}%` }"></i></div>
            <div v-if="w.resetsAtMs || w.projectedOutAtMs" class="aqc-meta">
              <span v-if="w.resetsAtMs">{{ t('agentQuota.reset', { time: timeLabel(w.resetsAtMs) }) }}</span>
              <span v-if="w.projectedOutAtMs" class="aqc-proj">{{ t('agentQuota.chip.projected', { time: timeLabel(w.projectedOutAtMs) }) }}</span>
            </div>
          </li>
        </ul>
        <template v-else-if="balances.length">
          <ul class="aqc-list">
            <li v-for="b in balances" :key="b.currency" class="aqc-item" data-testid="companion-quota-balance">
              <div class="aqc-row">
                <span class="aqc-label">{{ t('agentQuota.balance.row') }}</span>
                <span class="aqc-pct" :class="{ 'lv-critical': b.exhausted }">{{ formatBalance(b, locale) }}{{ b.exhausted ? ` · ${t('agentQuota.balance.outTag')}` : '' }}</span>
              </div>
            </li>
          </ul>
          <p class="aqc-note">{{ t('agentQuota.balance.note') }}</p>
        </template>
        <p v-else class="aqc-note">{{ state === 'loading' ? t('agentQuota.loading') : reason || t('agentQuota.chip.reason.empty') }}</p>
        <p v-if="(sorted.length || balances.length) && stale && !keyProblem" class="aqc-note warn">{{ t('agentQuota.chip.staleLong') }}</p>
        <p v-if="(sorted.length || balances.length) && reason" class="aqc-note warn">{{ reason }}</p>
        <!-- 弹层底部一行：左边是读取时间（刷新没成功时换成提示），右边是「刷新」（用户 2026-10-06 定）。 -->
        <div class="aqc-foot">
          <span class="aqc-foot-status" :class="{ fail: refreshFailed }" role="status" aria-live="polite" data-testid="companion-quota-live">
            {{ refreshFailed ? t('agentQuota.chip.refreshFailed') : updatedText }}
          </span>
          <button
            type="button"
            class="aqc-refresh"
            :disabled="refreshDisabled"
            :title="refreshDisabled && !entry?.loading ? refreshLabel : undefined"
            :aria-label="refreshLabel"
            data-testid="companion-quota-refresh"
            @click="refresh"
          >
            {{ entry?.loading ? t('agentQuota.refreshing') : t('agentQuota.refresh') }}
          </button>
        </div>
      </div>
    </AnchoredPopover>
  </div>
</template>

<style scoped>
/* 外层撑出一个容器尺寸，好让文字在窄处自己收短（见末尾 @container）。 */
.aqc {
  position: relative;
  /* 不参与收缩：宽度由下面的容器查询分档控制，省得文字被截成半截。 */
  flex: none;
  min-width: 0;
  display: inline-flex;
  align-items: center;
  gap: 2px;
  font-size: 12px;
  font-variant-numeric: tabular-nums;
}
.aqc-chip {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
  max-width: 100%;
  height: 24px;
  padding: 0 7px 0 5px;
  border: 1px solid transparent;
  border-radius: 12px;
  background: none;
  font: inherit;
  color: var(--ink-2);
  cursor: pointer;
  white-space: nowrap;
}
.aqc-chip:hover,
.aqc.open .aqc-chip {
  border-color: var(--line);
  background: color-mix(in srgb, var(--ink) 4%, transparent);
}
.aqc-chip:focus-visible,
.aqc-refresh:focus-visible {
  outline: 2px solid var(--azure);
  outline-offset: 1px;
}
.aqc.lv-low .aqc-chip { color: var(--gold-ink); }
.aqc.lv-critical .aqc-chip { color: var(--verm-ink); font-weight: 600; }
/* 数据可能不是最新：整体压低一档，并在右上点一个小点。 */
.aqc.stale .aqc-chip { color: var(--ink-faint); }
.aqc-stale-dot {
  flex: none;
  width: 5px;
  height: 5px;
  margin-left: -3px;
  border-radius: 50%;
  background: var(--gold);
}
/* 没有数字可看的几种状态：低调，不抢标题。 */
.aqc.st-loading .aqc-chip,
.aqc.st-unsupported .aqc-chip,
.aqc.st-unavailable .aqc-chip,
.aqc.st-unobtainable .aqc-chip,
.aqc.st-manual .aqc-chip,
.aqc.st-empty .aqc-chip {
  color: var(--ink-faint);
}
.aqc-text {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
}
.aqc-short {
  display: none;
}
/* 外壳（圆角 / 描边 / 阴影 / 落位 / 层级）由 AnchoredPopover 给；这里只管里面的排版。 */
.aqc-pop {
  padding: 5px 6px 4px;
  font-weight: 400;
  color: var(--ink-2);
  white-space: normal;
}
.aqc-pop-head {
  display: flex;
  flex-direction: column;
  gap: 1px;
  margin-bottom: 9px;
}
.aqc-pop-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--ink);
}
.aqc-pop-account {
  font-size: 11px;
  color: var(--ink-faint);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.aqc-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 10px;
  max-height: 240px;
  overflow-y: auto;
}
.aqc-row {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 4px;
}
.aqc-label {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 12px;
  color: var(--ink-2);
}
.aqc-pct {
  flex: none;
  font-size: 12px;
  color: var(--ink-2);
}
.aqc-pct.lv-low { color: var(--gold-ink); font-weight: 600; }
.aqc-pct.lv-critical { color: var(--verm-ink); font-weight: 600; }
.aqc-bar {
  height: 4px;
  border-radius: 3px;
  background: var(--line);
  overflow: hidden;
}
.aqc-bar i {
  display: block;
  height: 100%;
  border-radius: inherit;
  background: var(--azure);
}
.aqc-bar i.lv-low { background: var(--gold); }
.aqc-bar i.lv-critical { background: var(--vermilion); }
.aqc-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 2px 10px;
  margin-top: 4px;
  font-size: 11px;
  color: var(--ink-faint);
}
.aqc-proj { color: var(--gold-ink); }
.aqc-note {
  margin: 8px 0 0;
  text-wrap: pretty;
  font-size: 11.5px;
  line-height: 1.5;
  color: var(--ink-faint);
}
.aqc-list + .aqc-note { margin-top: 10px; }
.aqc-pop-head + .aqc-note { margin-top: 0; }
.aqc-note.warn { color: var(--gold-ink); }
.aqc-foot {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin: 9px 0 0;
  padding-top: 6px;
  border-top: 1px solid var(--line);
  font-size: 10.5px;
  color: var(--ink-faint);
}
.aqc-foot-status {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.aqc-foot-status.fail {
  color: var(--gold-ink);
}
.aqc-refresh {
  flex: none;
  margin-right: -6px;
  padding: 3px 6px;
  border: 0;
  border-radius: 5px;
  background: none;
  font: inherit;
  font-size: 11.5px;
  color: var(--azure);
  cursor: pointer;
}
.aqc-refresh:hover:not(:disabled) {
  background: var(--azure-wash);
}
.aqc-refresh:disabled {
  color: var(--ink-faint);
  cursor: default;
}
/* 窄处降级（标题优先）：先收成「剩 18%」，再窄只留小环（数字在可访问名称、悬停提示和展开里）。 */
@container ctp-line (max-width: 900px) {
  .aqc-full { display: none; }
  .aqc-short { display: inline; }
}
@container ctp-line (max-width: 700px) {
  .aqc-short { display: none; }
  .aqc-chip { padding: 0 4px; gap: 0; }
}
</style>
