<script setup lang="ts">
// 对话页右栏（从会话页整体抽出，S2-6）：[文件夹][会话] 两个页签 + 整栏可收起，收起时只留一条细 rail。
// 文件夹默认展开、以会话工作区为根；会话页签里是任务清单、子智能体、git、会话信息、临时文件与用量。
// 页签与收起记在本机（useAsideState）。会话信息里的「升级为代号行动」让轻量行动变成代号行动。
import { computed, nextTick, onBeforeUnmount, reactive, ref, watch } from 'vue'
import { useFleetStore } from '../stores/fleet'
import { useSessionStore } from '../stores/session'
import { useGitStatusStore } from '../stores/gitStatus'
import { useAgentWorkStore } from '../stores/agentWork'
import { useSessionActions } from '../composables/useSessionActions'
import { useSessionLifecycle } from '../composables/useSessionLifecycle'
import { useAsideState, reloadAsideState } from '../composables/useAsideState'
import { kite } from '../api/ws'
import { deliverTextThenEnter } from '../util/termDraft'
import { canUpgrade, lightActionId } from '../util/sessionCodename'
import { sessionPermission } from '../util/chatPermission'
import { chatPermissionMessages } from '../i18n/chatPermission'
import { midEllipsis, sessionLabel, sessionIdentityLabel, compactTokens, formatCost, contextPercent } from '../util/format'
import type { GitExecOp } from '../wire/events'
import type { Session } from '../wire/view'
import ActionRenameDialog from './agentloop/ActionRenameDialog.vue'
import MachineFilesPanel from './MachineFilesPanel.vue'
import TodoList from './TodoList.vue'
import SessionFilePanel from './SessionFilePanel.vue'
import SessionGitCard from './SessionGitCard.vue'
import SessionAsideSection from './SessionAsideSection.vue'
import FolderIcon from './icons/FolderIcon.vue'
import ChevronIcon from './icons/ChevronIcon.vue'
import { t, locale } from '../i18n'

const props = defineProps<{
  /** 当前会话；没有会话时右栏只剩文件夹（跟着 machineId）。 */
  session: Session | null
  /** 没有会话时文件夹跟随的机器。 */
  machineId?: string
}>()
const emit = defineEmits<{ upgraded: [] }>()

reloadAsideState()
const { asideTab, asideCollapsed, setAsideTab, toggleAsideCollapsed } = useAsideState()

const fleet = useFleetStore()
const sessionStore = useSessionStore()
const gitStat = useGitStatusStore()
const works = useAgentWorkStore()
const actions = useSessionActions()

const current = computed(() => props.session)
const sid = computed(() => props.session?.id ?? null)
// 审批方式：与输入框旁的盾牌同一个取法；跟不上实际变化时写「开始时：」。旧对话 / 旧版本不报就不显示这一行。
const approvalText = computed(() => {
  const now = props.session && sessionPermission(props.session, fleet.machines.find((m) => m.id === props.session!.machineId))
  return now ? (now.atStart ? chatPermissionMessages[locale.value].atStart : '') + now.label : ''
})
const filesMachineId = computed(() => props.session?.machineId ?? props.machineId ?? '')
const { running, isTUI } = useSessionLifecycle(current)

// 右栏内部模块折叠：覆盖值按会话保留，未手动操作时才走默认（运行中会话的 Git / 会话信息默认收起）。
type AsideSectionKey = 'todos' | 'git' | 'info' | 'files' | 'usage'
const asideSectionOverrides = reactive<Record<string, Partial<Record<AsideSectionKey, boolean>>>>({})
function asideSectionOpen(section: AsideSectionKey): boolean {
  const id = sid.value
  const override = id ? asideSectionOverrides[id]?.[section] : undefined
  if (override !== undefined) return override
  return !(running.value && (section === 'git' || section === 'info'))
}
function setAsideSectionOpen(section: AsideSectionKey, open: boolean) {
  const id = sid.value
  if (!id) return
  const perSession = (asideSectionOverrides[id] ??= {})
  perSession[section] = open
}
const gitSectionOpen = computed(() => asideSectionOpen('git'))

// ── 工作区 git 状态卡：可见即拉（无缓存时），stale 信号与手动刷新再拉；不做常驻轮询 ──
const gitVisible = computed(() => !!sid.value && asideTab.value === 'session' && !asideCollapsed.value && gitSectionOpen.value)
// 动作可注入：真 TUI + 在跑 + 非 shell。
const gitCanInject = computed(() => isTUI.value && running.value && current.value?.kind !== 'shell')
function refreshGit() {
  const id = sid.value
  if (!id) return
  gitStat.clearStale(id)
  kite.requestGitStatus(id)
}
watch(
  [sid, gitVisible],
  ([id, vis]) => {
    if (!id || !vis) return
    const e = gitStat.entryOf(id)
    if (!e || (!e.loading && gitStat.stale[id])) refreshGit()
  },
  { immediate: true },
)
watch(
  () => (sid.value ? gitStat.stale[sid.value] : false),
  (isStale) => {
    if (isStale && gitVisible.value) refreshGit()
  },
)
// 动作注入：把指令预填到会话输入行（不触发提交），用户可编辑、回车才发——审批回归 TUI 原生。
async function onGitInject(text: string) {
  const s = current.value
  if (!s || !gitCanInject.value) return
  await deliverTextThenEnter((d, opts) => kite.sendTermInput(s.id, d, opts), text, false)
}
function injectTextForExec(payload: { op: GitExecOp; branch?: string }): string {
  switch (payload.op) {
    case 'switch':
      return t('session.git.injectSwitch', { branch: payload.branch ?? '' })
    case 'switch-create':
      return t('session.git.injectSwitchCreate', { branch: payload.branch ?? '' })
    case 'pull':
      return t('session.git.injectSyncPull')
    case 'sync':
      return t('session.git.injectSync')
    default:
      return t('session.git.injectSyncPush')
  }
}
// 受控 git 写命令直执行：成功即刷新卡片；被拒（脏 / 越权 / 超时）时回退注入交智能体；其余保留卡片上的错因。
async function onGitExec(payload: { op: GitExecOp; branch?: string }) {
  const s = current.value
  if (!s) return
  const resp = await kite.requestGitExec(s.id, payload.op, payload.branch)
  if (resp.ok) {
    gitStat.clearExec(s.id)
    refreshGit()
    return
  }
  if (resp.refused === 'clean' || resp.refused === 'scope' || resp.refused === 'timeout') {
    if (gitCanInject.value) {
      gitStat.clearExec(s.id)
      await onGitInject(injectTextForExec(payload))
    }
    return
  }
  if (resp.refused === 'diverged') {
    if (gitCanInject.value) {
      gitStat.clearExec(s.id)
      await onGitInject(t('session.git.injectSyncRebase'))
    }
  }
}

// 会话 ID 点按复制：拒绝（http 页 / 权限拒）时不显示「已复制」。
const sidCopied = ref(false)
let sidCopyTimer: ReturnType<typeof setTimeout> | null = null
function copySessionId() {
  const id = current.value?.id
  if (!id || !navigator.clipboard) return
  navigator.clipboard
    .writeText(id)
    .then(() => {
      sidCopied.value = true
      if (sidCopyTimer) clearTimeout(sidCopyTimer)
      sidCopyTimer = setTimeout(() => (sidCopied.value = false), 1500)
    })
    .catch(() => {})
}

// 用量：只有智能体真上报了才显示，不显示全零。
const usage = computed(() => sessionStore.usageOf(sid.value))
const hasUsage = computed(() => usage.value.reported)
const ctxPct = computed(() => contextPercent(usage.value.contextUsed, usage.value.contextWindow))

// 会话改名：详情里内联编辑，成功后由 relay 推回快照（本地乐观改一下）。
const renaming = ref(false)
const renameText = ref('')
const renameErr = ref('')
function startRename() {
  renameText.value = current.value?.title ?? ''
  renameErr.value = ''
  renaming.value = true
}
function cancelRename() {
  renaming.value = false
}
async function submitRename() {
  if (!current.value) return
  const title = renameText.value.trim()
  try {
    await actions.rename(current.value, title)
    renaming.value = false
  } catch (e) {
    renameErr.value = (e as Error).message || t('session.renameFailed')
  }
}

// 页签滑块：和顶栏菜单（Topbar 的 .nav-ind / placeNavInd）同一种算法与动法——选中块只有一个，按当前 .on 按钮的位置与大小摆放，
// 切换时在两个页签之间弹性滑动。展开态才有；首次定位那一下不做过渡，免得从左上角飞过来。
const tabsEl = ref<HTMLElement | null>(null)
const tabInd = ref<Record<string, string>>({ opacity: '0' })
const tabIndInstant = ref(true)
function placeTabInd() {
  const on = tabsEl.value?.querySelector<HTMLElement>(':scope > .aside-tab.on')
  tabInd.value = on
    ? { opacity: '1', width: `${on.offsetWidth}px`, height: `${on.offsetHeight}px`, transform: `translate(${on.offsetLeft}px, ${on.offsetTop}px)` }
    : { opacity: '0' }
  if (on && tabIndInstant.value) requestAnimationFrame(() => requestAnimationFrame(() => (tabIndInstant.value = false)))
}
let tabsResize: ResizeObserver | null = null
// 页签条每次（重新）出现——首次挂载、从收起态展开——都重新定位，并尚不支持过渡。
watch(tabsEl, (el) => {
  tabsResize?.disconnect()
  tabsResize = null
  tabIndInstant.value = true
  if (!el) return
  placeTabInd()
  if (typeof ResizeObserver !== 'undefined') {
    tabsResize = new ResizeObserver(() => placeTabInd())
    tabsResize.observe(el)
  }
}, { flush: 'post' })
// 选中的页签、语言（改按钮宽度）一变就把滑块挪过去。
watch([asideTab, locale], () => void nextTick(placeTabInd))
onBeforeUnmount(() => tabsResize?.disconnect())

// 升级为代号行动。
const upgrading = ref(false)
const upgradable = computed(() => !!current.value && canUpgrade(current.value))
const upgradeTaskId = computed(() => (current.value ? lightActionId(current.value) : ''))
function onUpgraded() {
  upgrading.value = false
  void works.refreshRecords()
  emit('upgraded')
}
watch(sid, () => {
  renaming.value = false
  upgrading.value = false
})
</script>

<template>
  <aside class="sess-aside" :class="{ collapsed: asideCollapsed }" data-testid="session-aside" :data-collapsed="asideCollapsed ? '1' : '0'">
    <ActionRenameDialog
      v-if="upgrading && current"
      :task-id="upgradeTaskId || undefined"
      :session-id="upgradeTaskId ? undefined : current.id"
      :current="current.title ?? ''"
      :has-codename="false"
      upgrade
      @close="upgrading = false"
      @renamed="onUpgraded"
    />

    <!-- 收起态：细 rail（展开钮 + 两个页签图标，点图标 = 展开并切到该页签）。 -->
    <div v-if="asideCollapsed" class="aside-rail">
      <button class="rail-btn rail-toggle" data-testid="aside-expand" :title="t('aside.expand')" :aria-label="t('aside.expand')" @click="toggleAsideCollapsed"><ChevronIcon :size="15" dir="left" /></button>
      <button class="rail-btn" :class="{ on: asideTab === 'files' }" :title="t('aside.tab.files')" :aria-label="t('aside.tab.files')" @click="setAsideTab('files')"><FolderIcon :size="15" /></button>
      <button class="rail-btn" :class="{ on: asideTab === 'session' }" :title="t('aside.tab.session')" :aria-label="t('aside.tab.session')" @click="setAsideTab('session')">≡</button>
    </div>

    <template v-else>
      <div class="aside-head">
        <div ref="tabsEl" class="aside-tabs">
          <span class="aside-tab-ind" :class="{ instant: tabIndInstant }" :style="tabInd" aria-hidden="true" data-testid="aside-tab-ind"></span>
          <button class="aside-tab" data-testid="aside-tab-files" :class="{ on: asideTab === 'files' }" @click="setAsideTab('files')">{{ t('aside.tab.files') }}</button>
          <button class="aside-tab" data-testid="aside-tab-session" :class="{ on: asideTab === 'session' }" @click="setAsideTab('session')">{{ t('aside.tab.session') }}</button>
        </div>
        <button class="aside-collapse" data-testid="aside-collapse" :title="t('aside.collapse')" :aria-label="t('aside.collapse')" @click="toggleAsideCollapsed"><ChevronIcon :size="16" dir="right" /></button>
      </div>

      <!-- 文件夹：有会话以其工作区为根，没有会话取机器工作区根（面板内置根切换）。 -->
      <MachineFilesPanel
        v-if="asideTab === 'files'"
        :machine-id="filesMachineId"
        :session-root="current?.workspace ?? null"
        :active="asideTab === 'files' && !asideCollapsed"
      />

      <div v-show="asideTab === 'session'" class="aside-session">
        <TodoList v-if="current" :session-id="sid" :open="asideSectionOpen('todos')" @update:open="setAsideSectionOpen('todos', $event)" />
        <SessionGitCard
          v-if="current"
          :session-id="current.id"
          :can-inject="gitCanInject"
          :open="gitSectionOpen"
          @update:open="setAsideSectionOpen('git', $event)"
          @refresh="refreshGit"
          @inject="onGitInject"
          @exec="onGitExec"
        />

        <SessionAsideSection
          v-if="current"
          class="session-info"
          section="info"
          :title="t('session.detail.sectionTitle')"
          :open="asideSectionOpen('info')"
          @update:open="setAsideSectionOpen('info', $event)"
        >
          <dl class="detail">
            <dt>{{ t('session.detail.title') }}</dt>
            <dd>
              <template v-if="!renaming">
                <span class="sess-title">{{ sessionLabel(current) }}</span>
                <button class="rename-btn" :title="t('session.rename')" @click="startRename">✎</button>
              </template>
              <template v-else>
                <input v-model="renameText" class="rename-input" :placeholder="t('session.renamePlaceholder')" @keydown.enter="submitRename" @keydown.esc="cancelRename" />
                <div class="rename-acts">
                  <button class="r-ok" @click="submitRename">{{ t('common.save') }}</button>
                  <button class="r-cancel" @click="cancelRename">{{ t('common.cancel') }}</button>
                </div>
                <div v-if="renameErr" class="rename-err">{{ renameErr }}</div>
              </template>
            </dd>
            <template v-if="upgradable">
              <dt>{{ t('session.detail.codename') }}</dt>
              <dd>
                <span class="codename-none">{{ t('session.detail.codenameNone') }}</span>
                <button class="codename-btn" data-testid="session-codename-btn" @click="upgrading = true">{{ t('actionNav.upgrade.entry') }}</button>
              </dd>
            </template>
            <dt>{{ t('session.detail.machineAgent') }}</dt>
            <dd class="mono" :title="`${current.machineId} · ${current.vendor || 'shell'}`">{{ fleet.machineLabel(current.machineId) }} · {{ sessionIdentityLabel(current.agent, current.vendor) }}</dd>
            <template v-if="approvalText">
              <dt>{{ t('session.detail.approval') }}</dt>
              <dd data-testid="aside-approval">{{ approvalText }}</dd>
            </template>
            <dt>{{ t('session.detail.workspace') }}</dt>
            <dd class="mono" :title="current.workspace">{{ current.workspace }}</dd>
            <dt>{{ t('session.detail.sessionId') }}</dt>
            <dd>
              <button class="sid-copy mono" :title="current.id" @click="copySessionId">
                {{ midEllipsis(current.id) }}<span class="sid-hint">{{ sidCopied ? t('session.detail.idCopied') : t('session.detail.idCopy') }}</span>
              </button>
            </dd>
          </dl>
        </SessionAsideSection>

        <SessionFilePanel v-if="current" :session-id="sid" :open="asideSectionOpen('files')" @update:open="setAsideSectionOpen('files', $event)" />

        <SessionAsideSection
          v-if="current && hasUsage"
          class="usage"
          section="usage"
          :title="t('session.usage.title')"
          :open="asideSectionOpen('usage')"
          @update:open="setAsideSectionOpen('usage', $event)"
        >
          <div v-if="usage.contextWindow > 0" class="ctx">
            <div class="ctx-head">
              <span>{{ t('session.usage.context') }}</span>
              <span class="ctx-pct">{{ ctxPct }}%</span>
            </div>
            <div class="ctx-bar"><span :style="{ width: ctxPct + '%' }" :class="{ hot: ctxPct >= 85 }"></span></div>
            <div class="ctx-num mono">{{ compactTokens(usage.contextUsed) }} / {{ compactTokens(usage.contextWindow) }}</div>
          </div>
          <dl class="usage-grid">
            <div class="cell"><dt>{{ t('session.usage.cost') }}</dt><dd class="mono">{{ formatCost(usage.totalCostUsd) }}</dd></div>
            <div class="cell"><dt>{{ t('session.usage.turns') }}</dt><dd class="mono">{{ usage.turns }}</dd></div>
            <div class="cell"><dt>{{ t('session.usage.input') }}</dt><dd class="mono">{{ compactTokens(usage.cumulativeInputTokens) }}</dd></div>
            <div class="cell"><dt>{{ t('session.usage.output') }}</dt><dd class="mono">{{ compactTokens(usage.cumulativeOutputTokens) }}</dd></div>
            <div class="cell"><dt>{{ t('session.usage.cacheRead') }}</dt><dd class="mono">{{ compactTokens(usage.cacheReadTokens) }}</dd></div>
            <div class="cell"><dt>{{ t('session.usage.cacheWrite') }}</dt><dd class="mono">{{ compactTokens(usage.cacheCreationTokens) }}</dd></div>
          </dl>
        </SessionAsideSection>

        <div v-if="!current" class="reassure">
          {{ t('session.reassure.pre') }}<b>codex</b>{{ t('session.reassure.mid') }}<b>opencode</b>{{ t('session.reassure.post') }}
        </div>
      </div>
    </template>
  </aside>
</template>

<style scoped>
.sess-aside {
  display: flex;
  flex-direction: column;
  min-width: 0;
  min-height: 0;
  padding: 12px 14px;
  overflow: hidden;
  background: var(--paper-2);
  border-left: 1px solid var(--line);
  box-sizing: border-box;
}
.sess-aside.collapsed { padding: 10px 4px; align-items: center; }
.aside-head { display: flex; align-items: center; gap: 6px; flex: none; margin-bottom: 10px; }
.aside-tabs { position: relative; display: inline-flex; gap: 2px; background: var(--paper-3); border: 1px solid var(--line); border-radius: 8px; padding: 2px; }
.aside-tab { position: relative; z-index: 1; font-size: 12px; font-family: inherit; color: var(--ink-2); background: transparent; border: none; border-radius: 6px; padding: 4px 12px; cursor: pointer; }
.aside-tab:hover { color: var(--ink); }
.aside-tab.on { color: var(--azure); font-weight: 600; }
/* 选中块：外观就是原来 .on 按钮的底；只有一个，在两个页签间弹性滑动（曲线与时长同顶栏 .nav-ind）。 */
.aside-tab-ind { position: absolute; left: 0; top: 0; z-index: 0; border-radius: 6px; background: var(--paper-2); pointer-events: none; transition: transform 0.52s cubic-bezier(0.34, 1.62, 0.5, 1), width 0.4s cubic-bezier(0.34, 1.4, 0.6, 1), opacity 0.2s; }
.aside-tab-ind.instant { transition: none; }
@media (prefers-reduced-motion: reduce) { .aside-tab-ind { transition: none; } }
.aside-collapse { margin-left: auto; display: inline-flex; align-items: center; justify-content: center; width: 28px; height: 28px; border: none; background: transparent; color: var(--ink-faint); border-radius: 8px; cursor: pointer; transition: color 0.12s, background 0.12s; }
.aside-collapse:hover { color: var(--azure); background: var(--paper-3); }
.aside-collapse:focus-visible { outline: 2px solid var(--azure-soft); outline-offset: 1px; }
.aside-session { flex: 1; min-height: 0; overflow-y: auto; scrollbar-gutter: stable; overflow-x: hidden; }
.aside-rail { display: flex; flex-direction: column; align-items: center; gap: 8px; }
.rail-btn { width: 28px; height: 28px; display: inline-flex; align-items: center; justify-content: center; border: 1px solid var(--line); background: var(--paper-2); color: var(--ink-faint); border-radius: 7px; cursor: pointer; font-size: 12px; line-height: 1; transition: color 0.12s, border-color 0.12s, background 0.12s; }
.rail-btn:hover { color: var(--azure); border-color: var(--azure-soft); }
.rail-btn:focus-visible { outline: 2px solid var(--azure-soft); outline-offset: 1px; }
.rail-toggle { border: none; background: transparent; }
.rail-toggle:hover { background: var(--paper-3); }
.rail-btn.on { color: var(--azure); border-color: var(--azure-soft); background: var(--azure-wash); }
.sess-title { font-weight: 600; }
.codename-none { color: var(--ink-faint); }
.codename-btn { margin-left: 8px; border: 0; padding: 0; background: none; color: var(--azure-ink); font: inherit; cursor: pointer; }
.codename-btn:hover { color: var(--azure-strong); }
.rename-btn { margin-left: 6px; border: none; background: none; color: var(--ink-faint); cursor: pointer; font-size: 12px; }
.rename-btn:hover { color: var(--azure); }
.sid-copy { border: none; background: none; padding: 0; font-size: 12.5px; color: var(--ink-2); cursor: pointer; }
.sid-copy .sid-hint { margin-left: 6px; font-family: var(--sans); font-size: 11px; color: var(--ink-faint); }
.sid-copy:hover .sid-hint { color: var(--azure); }
.rename-input { width: 100%; font-family: inherit; font-size: 13px; padding: 5px 8px; border: 1px solid var(--azure-soft); border-radius: 7px; box-sizing: border-box; }
.rename-acts { display: flex; gap: 8px; margin-top: 6px; }
.rename-acts button { font-size: 12px; padding: 4px 10px; border-radius: 6px; border: 1px solid var(--line); cursor: pointer; font-family: inherit; }
.rename-acts .r-ok { background: var(--azure); border-color: var(--azure); color: var(--on-accent); }
.rename-err { margin-top: 6px; font-size: 12px; color: var(--vermilion); }
.usage .ctx { margin-bottom: 14px; }
.usage .ctx-head { display: flex; justify-content: space-between; font-size: 12px; color: var(--ink-2); margin-bottom: 5px; }
.usage .ctx-pct { font-family: var(--mono); font-weight: 600; color: var(--azure); }
.usage .ctx-bar { height: 6px; border-radius: 4px; background: var(--paper-3); border: 1px solid var(--line); overflow: hidden; }
.usage .ctx-bar span { display: block; height: 100%; background: var(--azure); border-radius: 4px; transition: width 0.3s ease; }
.usage .ctx-bar span.hot { background: var(--vermilion); }
.usage .ctx-num { font-size: 11px; color: var(--ink-faint); margin-top: 4px; text-align: right; }
.usage-grid { display: grid; grid-template-columns: 1fr 1fr; gap: 8px 14px; margin: 0; }
.usage-grid .cell { display: flex; flex-direction: column; gap: 2px; }
.usage-grid dt { font-size: 11px; color: var(--ink-faint); }
.usage-grid dd { margin: 0; font-size: 13px; color: var(--ink); }
</style>
