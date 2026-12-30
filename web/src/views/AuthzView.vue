<script setup lang="ts">
// 授权中心（design）：跨机授权的管理面——
//   · 应用代执行 / ④全机群解锁 / ③点对点委派 / ③′临时接入 / ②命令规则 分组罗列 + 开/撤。
//     **预授权门内绝不出现具体命令**（②展示为规则对象、③④完全无命令）。
// 跨机授权与智能体接入的单条待决项由「等你决定」处理（kind=access）：
// 这里不再列它们；从旧地址（/authz、/trust?section=pending）进来时打开「等你决定」。
// 安全红线：命令原文纯文本绑定（不 v-html）、等宽不截断、窄屏折行。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { useRoute } from 'vue-router'
import { t } from '../i18n'
import { useAuthzStore } from '../stores/authz'
import { useRouteDialogsStore } from '../stores/routeDialogs'
import { useFleetStore } from '../stores/fleet'
import UnlockFleetDialog from '../components/authz/UnlockFleetDialog.vue'
import DelegateMachineDialog from '../components/authz/DelegateMachineDialog.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import { isOpPwCancelled } from '../api/opPassword'
import type { AuthzRule, AuthzDelegation, AuthzAttachLink } from '../api/authz'
import type { Machine } from '../wire/view'

const authz = useAuthzStore()
const fleet = useFleetStore()
const { rules, delegations, attachLinks, fleetUnlock } = storeToRefs(authz)

// 「设立」入口：复用机群树的委派对话框（同操作密码门），target 空 + 传本人所有机器由用户挑。
const showDelegate = ref(false)
const ownedMachines = computed<Machine[]>(() => fleet.machines.filter((m) => m.owned !== false))
function onDelegateClose() {
  showDelegate.value = false
  void authz.loadDelegations() // 设立成功后刷新常设区（取消亦刷新，无害）。
}

// 并进「安全」页时（embedded）：标题由左栏接管。单独打开旧地址（窄屏 /authz）时自带标题；
// 那个地址原本就是「等你授权」——除非明说要看授权管理（?section=manage），进来就在这一页上打开「等你决定」。
const props = defineProps<{ embedded?: boolean }>()
const route = useRoute() as ReturnType<typeof useRoute> | undefined
const dialogs = useRouteDialogsStore()
// 每行独立锁（BUG-10：原全局单 busyId 会让「任一行在途时其它行按钮」被 `if(busyId) return` 静默吞掉，
// 而按钮 :disabled 只按本行 key 判 → 点了没反应又不置灰）。改按 key 集合，各行互不阻塞。
const busyIds = ref(new Set<string>())
const rowError = ref('')

// 秒级时钟（倒计时 / 相对时间）。
const now = ref(Date.now())
let clock: ReturnType<typeof setInterval> | null = null
onMounted(() => {
  clock = setInterval(() => (now.value = Date.now()), 1000)
  void authz.loadManagement()
  void authz.loadAudit()
  if (!props.embedded && route?.query.section !== 'manage') dialogs.open('waiting')
})

onBeforeUnmount(() => {
  if (clock) clearInterval(clock)
})
// ── 查询 + 分页（范式对齐委派/归档列表）：搜索 300ms 去抖回第一页重拉。──
const searchInput = ref('')
let searchTimer: ReturnType<typeof setTimeout> | null = null
watch(searchInput, (v) => {
  if (searchTimer) clearTimeout(searchTimer)
  searchTimer = setTimeout(() => {
    authz.setQuery(v)
    reloadActive()
  }, 300)
})
onBeforeUnmount(() => {
  if (searchTimer) clearTimeout(searchTimer)
})
function reloadActive() {
  void authz.loadManagement()
}
const pages = (total: number) => Math.max(1, Math.ceil(total / authz.pageSize))
function turnRules(delta: number) {
  authz.rulesOffset = Math.max(0, authz.rulesOffset + delta * authz.pageSize)
  void authz.loadRules()
}
function turnDelegations(delta: number) {
  authz.delegationsOffset = Math.max(0, authz.delegationsOffset + delta * authz.pageSize)
  void authz.loadDelegations()
}
function turnAttachLinks(delta: number) {
  authz.attachLinksOffset = Math.max(0, authz.attachLinksOffset + delta * authz.pageSize)
  void authz.loadAttachLinks()
}

// ── 机器名解析（路由展示，回落 id）──
function machineLabel(id: string): string {
  const m = fleet.machines.find((x) => x.id === id)
  return m?.displayName?.trim() || m?.hostname || id
}

// ── 倒计时格式化（BUG-07：单位走 i18n，英文 locale 不再显中文/硬编码）──
// 依赖 now.value（每秒 tick）保持实时刷新。
function countdown(expiryIso?: string): string {
  if (!expiryIso) return t('authz.term.longterm')
  const ms = new Date(expiryIso).getTime() - now.value
  if (ms <= 0) return '—'
  let s = Math.floor(ms / 1000)
  const d = Math.floor(s / 86400)
  s -= d * 86400
  const h = Math.floor(s / 3600)
  s -= h * 3600
  const m = Math.floor(s / 60)
  s -= m * 60
  const pad = (n: number) => String(n).padStart(2, '0')
  const base = `${h}:${pad(m)}:${pad(s)}`
  const withDays = d > 0 ? `${t('authz.term.days', { d })} ${base}` : base
  return t('authz.term.remaining', { t: withDays })
}

// ── 全机群解锁 pill 文案 ──
const fleetPill = computed(() => {
  if (!fleetUnlock.value.unlocked) return { locked: true, text: t('authz.pill.locked') }
  if (fleetUnlock.value.expiry) return { locked: false, text: countdown(fleetUnlock.value.expiry) }
  return { locked: false, text: t('authz.pill.unlocked') }
})

const showUnlock = ref(false)

// ── ②③④ 撤销 / 锁定 ──
async function onRevokeRule(r: AuthzRule) {
  await run(ruleKey(r), () => authz.revokeRule(r))
}
async function onRevokeDelegation(d: AuthzDelegation) {
  await run(d.controllerMachine + '>' + d.targetMachine, () => authz.revokeDelegation(d))
}
// 临时接入转常设（提权）：先确认谁控制谁、范围与期限，再过操作密码门——密码 5 分钟内免重输时也要确认，免得误点就成了长期授权。
const promoting = ref<AuthzAttachLink | null>(null)
const promoteRoute = computed(() => {
  const name = (id?: string) => {
    const m = fleet.machines.find((x) => x.id === id)
    return m?.displayName?.trim() || m?.hostname || t('authz.manage.unknownMachine')
  }
  return `${name(promoting.value?.controllerMachine)} ▶ ${name(promoting.value?.targetMachine)}`
})
async function onPromote() {
  const a = promoting.value
  promoting.value = null
  if (!a) return
  await run('promote:' + a.controllerMachine + '>' + a.targetMachine, () => authz.promoteDelegation(a))
}
// 委派来源标注：帮用户理解「常设」区块每行从哪来（手动设立 / 接入审批·始终允许）。
// 只有持久形态会进本区块（attach-linked 临时放行 relay 已过滤），故这里只区分两种持久来源。
function delegSourceLabel(d: AuthzDelegation): string {
  return d.provenance === 'attach-approved'
    ? t('authz.manage.delegSrcApproved')
    : t('authz.manage.delegSrcManual')
}
async function onLockFleet() {
  await run('fleet', () => authz.lockFleet())
}

function ruleKey(r: AuthzRule): string {
  return [r.originMachine, r.targetMachine, r.action, r.command].join('|')
}

async function run(key: string, fn: () => Promise<void>) {
  if (busyIds.value.has(key)) return // 只锁本行；其它行仍可并发操作（BUG-10）
  busyIds.value.add(key)
  rowError.value = ''
  try {
    await fn()
  } catch (e) {
    // 用户在操作密码门主动取消 → 静默 no-op（规则 / 委派完好保留），不冒红字（BUG-06）。
    if (!isOpPwCancelled(e)) rowError.value = (e as Error).message || t('authz.actionFailed')
  } finally {
    busyIds.value.delete(key)
  }
}

</script>

<template>
  <div class="authz-wrap" :class="{ embedded }">
    <!-- 工具条：标题 + 全机群解锁 pill + 快捷入口。 -->
    <div class="toolbar">
      <div v-if="!embedded" class="titles">
        <h1 class="ttl">{{ t('authz.title') }}</h1>
        <p class="sub">{{ t('authz.sub') }}</p>
      </div>
      <!-- 右侧操作区成组（B5 真机验：pill 与按钮整体与标题块同水平线，窄屏一起换行）。 -->
      <div class="tb-actions">
        <span class="win-pill" :class="{ locked: fleetPill.locked, open: !fleetPill.locked }" data-testid="fleet-pill">
          <span class="lk"></span><span class="cd tnum">{{ fleetPill.text }}</span>
        </span>
        <button type="button" class="btn pri" data-testid="unlock-fleet-btn" @click="showUnlock = true">
          {{ t('authz.toolbar.unlockFleet') }}
        </button>
      </div>
    </div>

    <!-- 工具条：搜索应用于下面各列表（机器 / 命令）。 -->
    <div class="authz-toolbar">
      <input
        v-model="searchInput"
        type="search"
        class="authz-search"
        :placeholder="t('authz.search.placeholder')"
        data-testid="authz-search"
        :aria-label="t('authz.search.placeholder')"
      />
    </div>

    <p v-if="rowError" class="row-error" role="alert">{{ rowError }}</p>

    <!-- ② ③ ④ 授权管理：预授权门内绝不出现具体命令（②展示为规则对象、③④无命令）。 -->
    <section class="manage" data-testid="panel-manage">
      <!-- ④ 全机群解锁 -->
      <div class="grp">
        <h4>{{ t('authz.manage.fleetTitle') }}</h4>
        <div class="desc">{{ t('authz.manage.fleetDesc') }}</div>
        <div class="mrow">
          <span class="mroute">{{ t('authz.manage.fleetWhole') }}</span>
          <span class="mterm tnum" :class="{ perm: !fleetUnlock.expiry && fleetUnlock.unlocked }">
            {{ fleetPill.locked ? t('authz.manage.locked') : fleetPill.text }}
          </span>
          <button v-if="fleetPill.locked" type="button" class="btn pri sm" data-testid="manage-unlock" @click="showUnlock = true">
            {{ t('authz.manage.unlock') }}
          </button>
          <button v-else type="button" class="btn revoke" :disabled="busyIds.has('fleet')" data-testid="manage-lock" @click="onLockFleet">
            {{ t('authz.manage.lockNow') }}
          </button>
        </div>
      </div>

      <!-- ③ 点对点委派（无命令）。 -->
      <div class="grp">
        <div class="grp-head">
          <h4>{{ t('authz.manage.delegTitle') }}</h4>
          <!-- 设立入口显化（此前藏在机群树某机操作菜单，用户找不到）：弹委派对话框。 -->
          <button type="button" class="btn pri sm" data-testid="deleg-new" @click="showDelegate = true">
            {{ t('authz.manage.delegNew') }}
          </button>
        </div>
        <div class="desc">{{ t('authz.manage.delegDesc') }}</div>
        <div v-if="delegations.length === 0" class="grp-empty">{{ t('authz.manage.delegEmpty') }}</div>
        <div v-for="d in delegations" :key="d.controllerMachine + '>' + d.targetMachine" class="mrow" data-testid="deleg-row">
          <span class="mroute">
            <span class="mono">{{ machineLabel(d.controllerMachine) }}</span> ▶ <span class="mono">{{ machineLabel(d.targetMachine) }}</span>
            <span class="deleg-src" data-testid="deleg-src">{{ delegSourceLabel(d) }}</span>
          </span>
          <span class="mterm tnum" :class="{ perm: !d.expiry }">{{ countdown(d.expiry) }}</span>
          <button
            type="button"
            class="btn revoke"
            :disabled="busyIds.has(d.controllerMachine + '>' + d.targetMachine)"
            data-testid="deleg-revoke"
            @click="onRevokeDelegation(d)"
          >
            {{ t('authz.manage.revoke') }}
          </button>
        </div>
        <div v-if="authz.delegationsTotal > authz.pageSize" class="authz-pager" data-testid="deleg-pager">
          <button type="button" class="authz-page-btn" :disabled="authz.delegationsOffset <= 0" @click="turnDelegations(-1)">{{ t('page.prev') }}</button>
          <span class="authz-page-info">{{ t('page.info', { page: authz.delegationsOffset / authz.pageSize + 1, pages: pages(authz.delegationsTotal) }) }}</span>
          <button type="button" class="authz-page-btn" :disabled="authz.delegationsOffset + authz.pageSize >= authz.delegationsTotal" @click="turnDelegations(1)">{{ t('page.next') }}</button>
        </div>
      </div>

      <!-- ③′ 临时接入 · 随会话回收：会话级临时授权可见化 + 便捷转常设。 -->
      <div class="grp" data-testid="attach-links-grp">
        <h4>{{ t('authz.manage.attachLinksTitle') }}</h4>
        <div class="desc">{{ t('authz.manage.attachLinksDesc') }}</div>
        <div v-if="attachLinks.length === 0" class="grp-empty" data-testid="attach-links-empty">{{ t('authz.manage.attachLinksEmpty') }}</div>
        <div v-for="a in attachLinks" :key="a.controllerMachine + '>' + a.targetMachine" class="mrow" data-testid="attach-link-row">
          <span class="mroute">
            <span class="mono">{{ machineLabel(a.controllerMachine) }}</span> ▶ <span class="mono">{{ machineLabel(a.targetMachine) }}</span>
            <span class="deleg-src" data-testid="attach-link-tag">{{ t('authz.manage.attachLinksTag') }}</span>
          </span>
          <span class="mterm tnum">{{ a.expiry ? countdown(a.expiry) : '—' }}</span>
          <button
            type="button"
            class="btn pri sm"
            :disabled="busyIds.has('promote:' + a.controllerMachine + '>' + a.targetMachine)"
            data-testid="attach-link-promote"
            @click="promoting = a"
          >
            {{ t('authz.manage.promote') }}
          </button>
        </div>
        <div v-if="authz.attachLinksTotal > authz.pageSize" class="authz-pager" data-testid="attach-links-pager">
          <button type="button" class="authz-page-btn" :disabled="authz.attachLinksOffset <= 0" @click="turnAttachLinks(-1)">{{ t('page.prev') }}</button>
          <span class="authz-page-info">{{ t('page.info', { page: authz.attachLinksOffset / authz.pageSize + 1, pages: pages(authz.attachLinksTotal) }) }}</span>
          <button type="button" class="authz-page-btn" :disabled="authz.attachLinksOffset + authz.pageSize >= authz.attachLinksTotal" @click="turnAttachLinks(1)">{{ t('page.next') }}</button>
        </div>
      </div>

      <!-- ② 命令规则（命令是"规则对象"、非"待执行命令"——展示为规则）。 -->
      <div class="grp">
        <h4>{{ t('authz.manage.ruleTitle') }}</h4>
        <div class="desc">{{ t('authz.manage.ruleDesc') }}</div>
        <div v-if="rules.length === 0" class="grp-empty">{{ t('authz.manage.ruleEmpty') }}</div>
        <div v-for="r in rules" :key="ruleKey(r)" class="mrow rule" data-testid="rule-row">
          <span class="mroute">
            <span class="mono">{{ machineLabel(r.originMachine) }}</span> ▶ <span class="mono">{{ machineLabel(r.targetMachine) }}</span>
          </span>
          <span class="mcmd">{{ r.command }}</span>
          <span class="mterm">{{ t('authz.term.always') }}</span>
          <button type="button" class="btn revoke" :disabled="busyIds.has(ruleKey(r))" data-testid="rule-revoke" @click="onRevokeRule(r)">
            {{ t('authz.manage.revoke') }}
          </button>
        </div>
        <div v-if="authz.rulesTotal > authz.pageSize" class="authz-pager" data-testid="rule-pager">
          <button type="button" class="authz-page-btn" :disabled="authz.rulesOffset <= 0" @click="turnRules(-1)">{{ t('page.prev') }}</button>
          <span class="authz-page-info">{{ t('page.info', { page: authz.rulesOffset / authz.pageSize + 1, pages: pages(authz.rulesTotal) }) }}</span>
          <button type="button" class="authz-page-btn" :disabled="authz.rulesOffset + authz.pageSize >= authz.rulesTotal" @click="turnRules(1)">{{ t('page.next') }}</button>
        </div>
      </div>
    </section>

    <ConfirmDialog
      :open="!!promoting"
      data-testid="promote-confirm"
      :title="t('authz.manage.promoteTitle')"
      :message="promoteRoute"
      :lines="[t('authz.manage.promoteScope'), t('authz.manage.promoteTerm')]"
      :confirm-label="t('authz.manage.promote')"
      @confirm="onPromote"
      @cancel="promoting = null"
    />
    <UnlockFleetDialog :open="showUnlock" @close="showUnlock = false" />
    <!-- 设立点对点委派：target 空 + targets/controllers 传本人所有机器，用户在对话框内挑双方 + 期限。 -->
    <DelegateMachineDialog :open="showDelegate" :target="null" :targets="ownedMachines" :controllers="ownedMachines" @close="onDelegateClose" />
  </div>
</template>

<style scoped>
.authz-wrap {
  max-width: 1000px;
  margin: 0 auto;
  padding: 22px 20px 60px;
}
.authz-wrap.embedded { max-width: none; margin: 0; padding: 4px 0 0; }
.authz-wrap.embedded .toolbar { justify-content: flex-end; margin-bottom: 8px; }
.toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px 16px;
  margin-bottom: 16px;
  flex-wrap: wrap;
}
/* 右侧操作区：pill + 解锁按钮成组，整体垂直居中、窄屏一起换行（B5）。 */
.tb-actions {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}
.titles .ttl {
  font-size: 18px;
  font-weight: 600;
  color: var(--ink);
  margin: 0;
}
.titles .sub {
  font-size: 12.5px;
  color: var(--ink-2);
  margin: 4px 0 0;
}
/* 全机群解锁 pill：锁定=灰方块、解锁=牵丝金圆点（design）。金只做状态点。 */
.win-pill {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  font-size: 12px;
  padding: 6px 12px;
  border-radius: 999px;
  border: 1px solid var(--line);
  background: var(--paper-2);
  white-space: nowrap;
  color: var(--ink-2);
}
.win-pill.locked .lk {
  width: 8px;
  height: 8px;
  border-radius: 2px;
  border: 1.5px solid var(--ink-faint);
}
.win-pill.open .lk {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: var(--gold);
}
.win-pill .cd {
  font-weight: 600;
  color: var(--ink);
}
.btn {
  font-size: 12.5px;
  font-family: inherit;
  border-radius: 8px;
  padding: 6px 13px;
  border: 1px solid var(--line);
  background: var(--paper-2);
  color: var(--ink-2);
  cursor: pointer;
}
.btn:hover {
  background: var(--paper-3);
}
.btn:disabled {
  opacity: 0.55;
  cursor: default;
}
.btn.pri {
  border-color: var(--azure-soft);
  color: var(--azure-strong);
  background: var(--azure-wash);
}
.btn.pri.sm {
  padding: 4px 11px;
  font-size: 12px;
}
.row-error {
  font-size: 12px;
  color: var(--vermilion);
  margin: 0 0 10px;
}
.ev-acts {
  display: flex;
  gap: 7px;
  flex: none;
}
.ev-acts .btn {
  padding: 4px 10px;
  font-size: 12px;
}
/* 次级动作（中性，需操作密码），不诱导。 */
.btn.always {
  border-color: var(--line);
  color: var(--ink-2);
  background: var(--paper);
}
/* ── 授权管理（B6 真机验：分区卡片化 + 行网格列骨架，去参差）── */
.manage {
  display: flex;
  flex-direction: column;
  gap: 14px;
}
/* 每分区独立卡片，明确边界（此前几个列表糊在一起）。 */
.grp {
  border: 1px solid var(--line);
  border-radius: 12px;
  background: var(--paper-2);
  padding: 13px 16px;
}
.grp h4 {
  font-size: 12.5px;
  color: var(--ink);
  margin: 0 0 3px;
  font-weight: 600;
}
/* 分区标题行：标题 + 右侧「设立」入口。 */
.grp-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
}
.grp-head h4 {
  margin: 0;
}
.grp .desc {
  font-size: 11px;
  color: var(--ink-faint);
  margin-bottom: 8px;
}
.grp-empty {
  font-size: 12px;
  color: var(--ink-faint);
  padding: 6px 0 2px;
}
/* 共享列骨架：路由 | 时间/状态 | 操作（③④）；② 命令规则多一列命令（.mrow.rule）。 */
.mrow {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto auto;
  align-items: center;
  gap: 8px 14px;
  padding: 9px 0;
  border-bottom: 1px solid var(--line-2);
  font-size: 12.5px;
}
.mrow.rule {
  grid-template-columns: minmax(0, 1fr) minmax(0, 1.4fr) auto auto;
}
.mrow:last-child {
  border-bottom: none;
}
.mroute {
  font-family: var(--mono);
  font-size: 12px;
  color: var(--ink-2);
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.mroute .mono {
  font-family: var(--mono);
}
/* 委派来源标注：小字次级、与路由同排，帮用户理解每行从哪来。 */
.deleg-src {
  font-family: var(--sans);
  font-size: 10.5px;
  color: var(--ink-faint);
  margin-left: 8px;
  padding: 1px 6px;
  border: 1px solid var(--line);
  border-radius: 5px;
  white-space: nowrap;
}
.mcmd {
  font-family: var(--mono);
  font-size: 11.5px;
  color: var(--cmd-ink);
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.mterm {
  font-size: 11.5px;
  color: var(--ink-faint);
  white-space: nowrap;
  text-align: right;
}
/* 长期 / 常设项用金墨（牵丝金细字，非平铺）。 */
.mterm.perm {
  color: var(--gold-ink);
}
.btn.revoke {
  color: var(--vermilion);
  border-color: var(--line);
  padding: 4px 11px;
  font-size: 12px;
}
.btn.revoke:hover {
  background: var(--verm-wash);
}
/* 窄屏：命令列独占一行、其余保持 路由|时间|操作 顺序不参差（B6）。 */
@media (max-width: 680px) {
  .mrow,
  .mrow.rule {
    grid-template-columns: minmax(0, 1fr) auto auto;
    row-gap: 6px;
  }
  /* 两台电脑的名字独占一行、写全；期限与按钮在下一行。 */
  .mroute {
    grid-column: 1 / -1;
    overflow: visible;
    white-space: normal;
    overflow-wrap: anywhere;
  }
  .mterm {
    text-align: left;
  }
  .btn {
    flex: none;
    white-space: nowrap;
  }
  .mrow.rule .mcmd {
    grid-column: 1 / -1;
    order: 9;
  }
}
/* ── 审计 ── */
.audit {
  border: 1px solid var(--line);
  border-radius: 12px;
  background: var(--paper-2);
  overflow: hidden;
  font-size: 12px;
}
.aud-row {
  display: grid;
  grid-template-columns: 96px 60px 1fr 116px;
  gap: 12px;
  align-items: center;
  padding: 10px 14px;
  border-bottom: 1px solid var(--line-2);
}
.aud-row.head {
  color: var(--ink-faint);
  font-size: 11px;
  background: var(--paper);
  border-bottom: 1px solid var(--line);
}
.aud-row:last-child {
  border-bottom: none;
}
.aud-row .right {
  text-align: right;
}
.aud-ts {
  font-family: var(--mono);
  font-size: 11px;
  color: var(--ink-faint);
}
.aud-by {
  font-size: 11.5px;
  color: var(--ink-2);
}
.aud-detail {
  font-family: var(--mono);
  font-size: 11.5px;
  color: var(--cmd-ink);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.aud-res {
  font-size: 11.5px;
  text-align: right;
}
.aud-res.done {
  color: var(--teal);
}
.aud-res.rej {
  color: var(--vermilion);
}
.aud-res.denied {
  color: var(--gold-ink);
}
@media (max-width: 680px) {
  .aud-row {
    grid-template-columns: 72px 48px 1fr 84px;
    gap: 8px;
  }
}
/* ── 工具条 + 分页（观感对齐归档/委派列表）── */
.authz-toolbar {
  display: flex;
  align-items: center;
  gap: 10px;
  margin: 10px 0 12px;
}
.authz-search {
  flex: 0 1 300px;
  min-width: 180px;
  font: inherit;
  font-size: 13px;
  color: var(--ink);
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 6px 11px;
}
.authz-search:focus {
  outline: none;
  border-color: var(--azure);
}
.authz-pager {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 12px;
  padding: 12px 0 2px;
}
.authz-page-btn {
  font: inherit;
  font-size: 12.5px;
  color: var(--ink-2);
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 5px 14px;
  cursor: pointer;
}
.authz-page-btn:hover:not(:disabled) {
  border-color: var(--azure);
  color: var(--azure);
}
.authz-page-btn:disabled {
  opacity: 0.45;
  cursor: default;
}
.authz-page-info {
  font-size: 12.5px;
  color: var(--ink-faint);
  font-variant-numeric: tabular-nums;
}
</style>
