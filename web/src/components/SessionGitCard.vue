<script setup lang="ts">
// 会话工作区 git 卡（只读态 → 可操作化）：codex 行式动作面。
// 状态区（脏态 + 最近提交，只读）压顶；动作区每功能独占一行（图标 + 文字）：分支选择器 /
// 同步远端 / 提交或推送 / 创建 PR。干净时机械动作（同步/切分支）走 daemon 受控直执行（emit exec），
// 脏树 / 非 ff / 无直执行权 → 回退注入交 agent（emit inject）；提交/PR 恒注入。图标一律独立 SVG
// 文件经 CSS mask + currentColor 承 kite token 变色（禁 emoji/unicode 作图标，全局规范）。
import { computed, ref } from 'vue'
import { useGitStatusStore } from '../stores/gitStatus'
import { t } from '../i18n'
import type { GitExecOp } from '../wire/events'
import { naturalCompare } from '../util/naturalCompare'
import SessionAsideSection from './SessionAsideSection.vue'

const props = withDefaults(
  defineProps<{
    sessionId: string
    /** 会话可注入指令（真 TUI + 在跑 + 非 shell）：假则注入类动作（提交/PR）置灰。 */
    canInject: boolean
    open?: boolean
  }>(),
  { open: true },
)
const emit = defineEmits<{
  (e: 'inject', text: string): void
  (e: 'exec', payload: { op: GitExecOp; branch?: string }): void
  (e: 'refresh'): void
  (e: 'update:open', open: boolean): void
}>()

const gitStat = useGitStatusStore()
const entry = computed(() => gitStat.entryOf(props.sessionId))
const data = computed(() => entry.value?.data ?? null)
const execState = computed(() => gitStat.execOf(props.sessionId))
const execRunning = computed(() => !!execState.value?.running)

const firstLoading = computed(() => !!entry.value?.loading && !entry.value?.fetched)
const unavailable = computed(() => !!entry.value?.timedOut && !data.value)

const dirtyTotal = computed(
  () => (data.value?.staged ?? 0) + (data.value?.unstaged ?? 0) + (data.value?.untracked ?? 0),
)
const isClean = computed(() => dirtyTotal.value === 0)
const ahead = computed(() => data.value?.ahead ?? 0)
const behind = computed(() => data.value?.behind ?? 0)
const hasUpstream = computed(() => !!data.value?.hasUpstream)
const diverged = computed(() => ahead.value > 0 && behind.value > 0)
const inSync = computed(() => hasUpstream.value && ahead.value === 0 && behind.value === 0)
const branch = computed(() => data.value?.branch ?? '')
const detached = computed(() => !!data.value?.detached)
const localBranches = computed(() => data.value?.localBranches ?? [])
// 远端分支：形如 `origin/release/v0.6.3`（daemon 已剔 origin/HEAD）。
// 旧 daemon 不带该字段 → 空数组 → 下方逻辑诚实降级回旧行为（不误判、不崩）。
const remoteBranches = computed(() => data.value?.remoteBranches ?? [])
// 远端分支去掉 remote 前缀后的本地态名字（origin/release/v0.6.3 → release/v0.6.3）。
// 用于「重名判定」与「远端专属条目」——切过去时传的正是这个本地名，daemon 侧解析回
// `switch --track <remote>/<name>` 建跟踪分支。
const remoteLocalNames = computed(() => {
  const names = new Set<string>()
  for (const r of remoteBranches.value) {
    const i = r.indexOf('/')
    if (i > 0 && i < r.length - 1) names.add(r.slice(i + 1))
  }
  return names
})
// 仅远端有、本地没有的分支：选择器里单列一档，选中即建跟踪分支切过去。
const remoteOnlyBranches = computed(() =>
  [...remoteLocalNames.value].filter((n) => !localBranches.value.includes(n)),
)

// 分支可展开：非 detached 即可（选择器兼作「新建分支」入口——即便无其它本地分支，
// 也要能新建 task 分支）。直执行 switch/switch-create 不依赖 canInject（daemon 直执行）；
// 脏树点选时回退注入（需 canInject，会话页侧兜底）。
const canPickBranch = computed(() => !detached.value)
// 同步可点：非「已同步且干净」（那种无可同步 → 置灰）。干净+ff → 直执行；否则注入。
const canSync = computed(() => !(inSync.value && isClean.value))
// 提交/推送：干净时置灰（需求4「无改动可提交」），有脏 / ahead 时可用（注入 agent）。
const canCommit = computed(() => props.canInject && (dirtyTotal.value > 0 || ahead.value > 0))

// 分支选择器展开态 + 筛选（复用 DirPicker 的 filter 交互底子）。
const pickerOpen = ref(false)
const branchFilter = ref('')
// 分支候选 = 本地分支 + 仅远端有的分支。远端项带 remote 标记，
// UI 区分显示、选中创建跟踪分支。此前列表只有本地分支，远端真实存在的分支
// 完全不显示、也无法切过去（现网：origin/release/v0.6.3 有 12 条提交却不在下拉里）。
type BranchOption = { name: string; remote: boolean }
const filteredBranches = computed<BranchOption[]>(() => {
  const q = branchFilter.value.trim().toLowerCase()
  const opts: BranchOption[] = [
    ...localBranches.value.map((name) => ({ name, remote: false })),
    ...remoteOnlyBranches.value.map((name) => ({ name, remote: true })),
  ]
  const hit = q ? opts.filter((o) => o.name.toLowerCase().includes(q)) : opts
  // daemon 提供分支列表。显示前按自然序排序，避免数字版本号按字典序错位。
  // web 侧排正——对旧 daemon 同样立即生效。本地项排在远端项前（本地优先）。
  return [...hit].sort((a, b) =>
    a.remote !== b.remote ? Number(a.remote) - Number(b.remote) : naturalCompare(a.name, b.name),
  )
})

function togglePicker() {
  if (!canPickBranch.value || execRunning.value) return
  pickerOpen.value = !pickerOpen.value
  if (pickerOpen.value) branchFilter.value = ''
}
function onPickBranch(b: string) {
  pickerOpen.value = false
  if (b === branch.value) return
  if (isClean.value) emit('exec', { op: 'switch', branch: b })
  else emit('inject', t('session.git.injectSwitch', { branch: b }))
}

// 新建分支：筛选框输入的不存在名即候选新支名——干净直执行 switch-create
// （daemon 在 agent sandbox 之外跑 git switch -c，agent 全程不写 .git，绕开 codex workspace-write
// 「.git 只读 → 审批升级 → guardian 审查超时」链）；脏树回退注入交 agent。
// 客户端只做轻校验（非空 / 非 `-` 起头 / 无空白 / 不与已存在分支重名），daemon 侧 check-ref-format +
// 撞名闸终判。
//
// 🔴 重名判定**必须同时查本地与远端**。此前只查 localBranches，而远端分支
// 从未进过响应（R1）→ 用户输入 `release/v0.6.3`（origin 上真实存在、本地没有）会被判为「新建分支」
// → switch-create → `git switch -c` 从当前 HEAD 派生 → 静默造出一条与 origin/release/v0.6.3
// 会得到从当前 HEAD 派生、与远端同名分支无关的本地分支。
// 命中远端的名字不出「新建」候选，改由 filteredBranches 的远端项创建跟踪分支。
const createName = computed(() => {
  const b = branchFilter.value.trim()
  if (!b || b.startsWith('-') || /\s/.test(b)) return ''
  if (localBranches.value.includes(b)) return ''
  if (remoteLocalNames.value.has(b)) return ''
  return b
})
function onCreateBranch() {
  const b = createName.value
  if (!b || execRunning.value) return
  pickerOpen.value = false
  if (isClean.value) emit('exec', { op: 'switch-create', branch: b })
  else emit('inject', t('session.git.injectSwitchCreate', { branch: b }))
}
function onSync() {
  if (!canSync.value || execRunning.value) return
  // 干净 + 有 upstream → 真·一键同步：走 daemon 复合 sync op
  // （pull --ff-only 先拉+快进 → push；分叉/非快进 daemon 回 refused=diverged 转终端 rebase）。
  // **不再用陈旧 ahead/behind 猜单向 pull/push**——behind 只由本地追踪引用算、未 fetch 刷新即陈旧，
  // 远端领先时会误判「本地领先→push」→ 裸 push 被非快进拒并甩 git 原文（本次现场根因）。
  if (isClean.value && hasUpstream.value) {
    emit('exec', { op: 'sync' })
    return
  }
  // 否则注入交 agent：无 upstream→设 upstream+推送 / 脏树按当前态给最贴近的 rebase/拉取/推送指令。
  if (!hasUpstream.value) emit('inject', t('session.git.injectSyncPush'))
  else if (diverged.value) emit('inject', t('session.git.injectSyncRebase'))
  else if (behind.value > 0) emit('inject', t('session.git.injectSyncPull'))
  else emit('inject', t('session.git.injectSyncPush'))
}
function onCommit() {
  if (!canCommit.value || execRunning.value) return
  emit('inject', t('session.git.injectCommit'))
}
function onPr() {
  if (!props.canInject || execRunning.value) return
  emit('inject', t('session.git.injectPr'))
}

// exec 结果提示：clean/scope/timeout（已回退注入/交终端）显低调提示；whitelist/error 显错因。
const execHint = computed(() => {
  const e = execState.value
  if (!e || e.running) return ''
  if (e.error) return t('session.git.execError', { msg: e.error })
  if (e.refused === 'whitelist') return t('session.git.execError', { msg: 'whitelist' })
  // diverged（仅 sync）：本地与上游分叉/非快进——快进不可、须终端 rebase。不可注入时显此低调提示
  // （可注入时 会话页已清 execState 并转注入 rebase，走不到这里）。绝不甩 git 原文。
  if (e.refused === 'diverged') return t('session.git.diverged')
  if (e.refused === 'clean' || e.refused === 'scope' || e.refused === 'timeout')
    return t('session.git.toTerminal')
  return ''
})
const execIsError = computed(() => {
  const e = execState.value
  return !!(e && !e.running && (e.error || e.refused === 'whitelist'))
})
// spinner 挂在正在跑的动作行上：sync 相关 op（fetch/pull/push）在同步行，switch/switch-create 在选择器行。
const isSwitchOp = computed(
  () => execState.value?.op === 'switch' || execState.value?.op === 'switch-create',
)
const syncRunning = computed(() => execRunning.value && !isSwitchOp.value)
const switchRunning = computed(() => execRunning.value && isSwitchOp.value)

const syncTitle = computed(() =>
  canSync.value ? t('session.git.sync') : t('session.git.syncDisabled'),
)
const commitTitle = computed(() =>
  canCommit.value ? t('session.git.commitPush') : t('session.git.commitDisabledHint'),
)
</script>

<template>
  <SessionAsideSection
    class="gitcard"
    section="git"
    :title="t('session.git.title')"
    :open="open"
    @update:open="emit('update:open', $event)"
  >
    <template #actions>
      <button
        class="git-refresh"
        :title="t('session.git.refresh')"
        :aria-label="t('session.git.refresh')"
        :disabled="entry?.loading ?? false"
        @click="emit('refresh')"
      >
        <span class="gi gi-refresh" aria-hidden="true" />
      </button>
    </template>

    <!-- 首次获取中。 -->
    <div v-if="firstLoading" class="git-meta">{{ t('session.git.loading') }}</div>

    <!-- 旧 daemon / 链路黑洞：诚实缺省 + 重试（动作区整体降级为只读）。 -->
    <div v-else-if="unavailable" class="git-meta">
      {{ t('session.git.timeout') }}
      <button class="git-retry" @click="emit('refresh')">{{ t('session.git.retry') }}</button>
    </div>

    <!-- 采集失败（git 未装 / 超时等）：显错因（超时兜底可能带回分支）+ 重试，无动作区。 -->
    <template v-else-if="data && data.error">
      <div v-if="data.branch" class="git-branch mono">
        <span class="b-name" :title="data.branch">{{ data.branch }}</span>
      </div>
      <div class="git-meta err">
        {{ data.error }}
        <button class="git-retry" @click="emit('refresh')">{{ t('session.git.retry') }}</button>
      </div>
    </template>

    <!-- 诚实态：工作区不是 git 仓（低调一行，无动作区）。 -->
    <div v-else-if="data && !data.isRepo" class="git-meta">{{ t('session.git.notRepo') }}</div>

    <!-- 主体：状态区（脏态 + 最近提交，只读）+ 行式动作区。 -->
    <template v-else-if="data">
      <div class="git-dirty">
        <template v-if="dirtyTotal">
          <span v-if="data.staged" class="chip staged tnum">{{ t('session.git.staged', { n: data.staged }) }}</span>
          <span v-if="data.unstaged" class="chip unstaged tnum">{{ t('session.git.unstaged', { n: data.unstaged }) }}</span>
          <span v-if="data.untracked" class="chip untracked tnum">{{ t('session.git.untracked', { n: data.untracked }) }}</span>
        </template>
        <span v-else class="clean">{{ t('session.git.clean') }}</span>
      </div>
      <div v-if="data.lastCommitShortSha" class="git-last" :title="data.lastCommitSubject">
        <span class="sha mono">{{ data.lastCommitShortSha }}</span>
        <span class="subj">{{ data.lastCommitSubject }}</span>
      </div>
      <!-- 后台刷新超时（有旧数据可显）：诚实标注在显示的是较早快照（G1）。 -->
      <div v-if="entry?.timedOut" class="git-meta stalehint">
        {{ t('session.git.staleRefresh') }}
        <button class="git-retry" @click="emit('refresh')">{{ t('session.git.retry') }}</button>
      </div>

      <!-- 行式动作区（每功能独占一行：图标 + 文字；hover 低调反馈；禁用态 opacity + title 述因）。 -->
      <div class="git-rows">
        <!-- 1 · 分支选择器（增量C）：干净直切 / 脏注入 / detached 只显不切。 -->
        <div class="git-row-wrap">
          <button
            class="git-row"
            :class="{ expandable: canPickBranch, open: pickerOpen }"
            :disabled="!canPickBranch"
            :title="canPickBranch ? t('session.git.branchPicker') : t('session.git.noOtherBranches')"
            @click="togglePicker"
          >
            <span class="gi gi-branch" aria-hidden="true" />
            <span class="row-text mono">
              <span v-if="detached" class="b-detached">{{ t('session.git.detached') }}</span>
              <span class="b-name">{{ branch || '—' }}</span>
            </span>
            <span v-if="switchRunning" class="spin" aria-hidden="true" />
            <span v-else-if="canPickBranch" class="chev" :class="{ open: pickerOpen }" aria-hidden="true" />
          </button>
          <div v-if="pickerOpen" class="branch-dd">
            <input
              v-model="branchFilter"
              class="branch-filter"
              type="search"
              :placeholder="t('session.git.branchFilter')"
              data-testid="git-branch-filter"
            />
            <ul class="branch-list">
              <li v-for="b in filteredBranches" :key="(b.remote ? 'r:' : 'l:') + b.name">
                <button
                  class="branch-item mono"
                  :class="{ current: b.name === branch }"
                  :data-testid="b.remote ? 'git-branch-remote-item' : 'git-branch-local-item'"
                  @click="onPickBranch(b.name)"
                >
                  <span class="bi-name">{{ b.name }}</span>
                  <!-- 远端专属分支：本地没有、仅远端有。标注让用户看清
                       「选它会建一条跟踪分支」，而非误以为是本地已有分支。 -->
                  <span v-if="b.remote" class="bi-remote">{{ t('session.git.branchRemote') }}</span>
                  <span v-if="b.name === branch" class="bi-cur">{{
                    t('session.git.branchCurrent')
                  }}</span>
                </button>
              </li>
              <li v-if="!filteredBranches.length && !createName" class="branch-empty">
                {{ t('session.git.noOtherBranches') }}
              </li>
              <!-- 新建分支：筛选框输入不存在的合法名即出现；干净直执行
                   switch-create（daemon 在 agent sandbox 之外 git switch -c）、脏树回退注入。 -->
              <li v-if="createName">
                <button
                  class="branch-item branch-create"
                  data-testid="git-branch-create"
                  :disabled="execRunning"
                  @click="onCreateBranch"
                >
                  <span class="bc-label">{{ t('session.git.branchCreate') }}</span>
                  <span class="bi-name mono">{{ createName }}</span>
                </button>
              </li>
            </ul>
          </div>
        </div>

        <!-- 2 · 同步远端（增量B）：干净+ff 直执行、脏/非 ff/无 upstream 注入；in-sync+干净置灰。 -->
        <button
          class="git-row"
          :disabled="!canSync || execRunning"
          :title="syncTitle"
          @click="onSync"
        >
          <span class="gi gi-sync" aria-hidden="true" />
          <span class="row-text">{{ t('session.git.sync') }}</span>
          <span v-if="hasUpstream && (ahead || behind)" class="sync-badge tnum">
            <span v-if="ahead" class="ahead">↑{{ ahead }}</span>
            <span v-if="behind" class="behind">↓{{ behind }}</span>
          </span>
          <span v-if="syncRunning" class="spin" aria-hidden="true" />
        </button>

        <!-- 3 · 提交或推送：干净置灰（需求4）；有脏/ahead 时注入 agent。 -->
        <button
          class="git-row"
          :disabled="!canCommit || execRunning"
          :title="commitTitle"
          @click="onCommit"
        >
          <span class="gi gi-commit" aria-hidden="true" />
          <span class="row-text">{{ t('session.git.commitPush') }}</span>
        </button>

        <!-- 4 · 创建拉取请求：注入 agent（沿）；会话不可注入时置灰。 -->
        <button
          class="git-row"
          :disabled="!canInject || execRunning"
          :title="canInject ? t('session.git.createPr') : t('session.git.actionDisabled')"
          @click="onPr"
        >
          <span class="gi gi-pr" aria-hidden="true" />
          <span class="row-text">{{ t('session.git.createPr') }}</span>
        </button>
      </div>

      <!-- exec 结果提示：回退注入 / 交终端（低调）或错因（醒目）。 -->
      <div v-if="execHint" class="git-meta exechint" :class="{ err: execIsError }">{{ execHint }}</div>
    </template>
  </SessionAsideSection>
</template>

<style scoped>
.git-refresh {
  display: inline-flex;
  align-items: center;
  background: none;
  border: none;
  padding: 2px;
  line-height: 0;
  color: var(--ink-faint);
  cursor: pointer;
}
.git-refresh:hover:not(:disabled) {
  color: var(--azure);
}
.git-refresh:disabled {
  opacity: 0.5;
  cursor: default;
}
.git-meta {
  font-size: 12px;
  color: var(--ink-faint);
  line-height: 1.5;
}
.git-meta.err {
  color: var(--ink-2);
}
.git-meta.stalehint {
  margin-top: 7px;
}
.git-meta.exechint {
  margin-top: 9px;
}
.git-retry {
  margin-left: 6px;
  background: none;
  border: none;
  padding: 0;
  font-size: 12px;
  font-family: inherit;
  color: var(--azure);
  cursor: pointer;
}
.git-branch {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 13px;
  color: var(--ink);
  min-width: 0;
}
.git-branch .b-name {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-weight: 600;
}
.git-dirty {
  display: flex;
  flex-wrap: wrap;
  gap: 5px;
}
.git-dirty .chip {
  font-size: 11px;
  border-radius: 5px;
  padding: 1px 6px;
  border: 1px solid var(--line-2);
  color: var(--ink-2);
  background: var(--paper-2);
}
.git-dirty .chip.staged {
  color: var(--teal);
  border-color: var(--line-2);
}
.git-dirty .clean {
  font-size: 12px;
  color: var(--teal);
}
.git-last {
  display: flex;
  align-items: baseline;
  gap: 7px;
  margin-top: 8px;
  font-size: 12px;
  min-width: 0;
}
.git-last .sha {
  flex: none;
  color: var(--ink-faint);
}
.git-last .subj {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--ink-2);
}

/* ── 行式动作区（codex 行式设计：每功能一行、图标 + 文字、hover 低调反馈）─────────────── */
.git-rows {
  margin-top: 12px;
  display: flex;
  flex-direction: column;
  gap: 1px;
}
.git-row-wrap {
  position: relative;
}
.git-row {
  width: 100%;
  display: flex;
  align-items: center;
  gap: 9px;
  padding: 6px 7px;
  background: none;
  border: none;
  border-radius: 6px;
  font-size: 12.5px;
  font-family: inherit;
  color: var(--ink-2);
  cursor: pointer;
  text-align: left;
}
.git-row:hover:not(:disabled) {
  background: var(--paper-2);
  color: var(--azure);
}
.git-row:disabled {
  opacity: 0.45;
  cursor: default;
}
.git-row .row-text {
  flex: 1 1 auto;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.git-row .row-text .b-name {
  font-weight: 600;
}
.git-row .b-detached {
  font-size: 10.5px;
  font-family: var(--sans);
  color: var(--ink-2);
  border: 1px solid var(--line-2);
  border-radius: 4px;
  padding: 0 4px;
  margin-right: 5px;
}

/* SVG 图标（独立文件经 CSS mask 承 currentColor：随 hover / 禁用态变色，禁 emoji/unicode 作图标）。 */
.gi {
  flex: none;
  display: inline-block;
  width: 15px;
  height: 15px;
  background-color: currentColor;
  -webkit-mask-repeat: no-repeat;
  mask-repeat: no-repeat;
  -webkit-mask-position: center;
  mask-position: center;
  -webkit-mask-size: contain;
  mask-size: contain;
}
.gi-branch {
  -webkit-mask-image: url(/icons/git-branch.svg);
  mask-image: url(/icons/git-branch.svg);
}
.gi-sync {
  -webkit-mask-image: url(/icons/git-sync.svg);
  mask-image: url(/icons/git-sync.svg);
}
.gi-commit {
  -webkit-mask-image: url(/icons/git-commit.svg);
  mask-image: url(/icons/git-commit.svg);
}
.gi-pr {
  -webkit-mask-image: url(/icons/github-pr.svg);
  mask-image: url(/icons/github-pr.svg);
}
.gi-refresh {
  width: 14px;
  height: 14px;
  -webkit-mask-image: url(/icons/refresh.svg);
  mask-image: url(/icons/refresh.svg);
}

/* ahead/behind 同步徽记（数据标注，非图标——沿 ↑↓ 文字样式）。 */
.sync-badge {
  flex: none;
  display: inline-flex;
  gap: 5px;
  font-size: 11.5px;
}
.sync-badge .ahead {
  color: var(--azure);
}
.sync-badge .behind {
  color: var(--ink-2);
}

/* chevron 下拉指示（CSS 三角，非 unicode 字形）。 */
.chev {
  flex: none;
  width: 0;
  height: 0;
  border-left: 4px solid transparent;
  border-right: 4px solid transparent;
  border-top: 5px solid currentColor;
  opacity: 0.6;
  transition: transform 0.12s ease;
}
.chev.open {
  transform: rotate(180deg);
}

/* 分支下拉（复用 DirPicker filter 交互底子：筛选 + 当前高亮）。 */
.branch-dd {
  margin: 3px 0 4px;
  border: 1px solid var(--line-2);
  border-radius: 7px;
  background: var(--paper);
  overflow: hidden;
}
.branch-filter {
  width: 100%;
  box-sizing: border-box;
  padding: 6px 9px;
  border: none;
  border-bottom: 1px solid var(--line);
  background: none;
  font-size: 12px;
  font-family: inherit;
  color: var(--ink);
  outline: none;
}
.branch-list {
  list-style: none;
  margin: 0;
  padding: 3px;
  max-height: 168px;
  overflow-y: auto;
}
.branch-item {
  width: 100%;
  display: flex;
  align-items: center;
  gap: 7px;
  padding: 5px 7px;
  background: none;
  border: none;
  border-radius: 5px;
  font-size: 12px;
  color: var(--ink-2);
  cursor: pointer;
  text-align: left;
}
.branch-item:hover {
  background: var(--paper-2);
  color: var(--azure);
}
.branch-item .bi-name {
  flex: 1 1 auto;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.branch-item.current {
  color: var(--ink);
  cursor: default;
}
.branch-item.current:hover {
  background: none;
  color: var(--ink);
}
.branch-item .bi-cur {
  flex: none;
  font-size: 10px;
  font-family: var(--sans);
  color: var(--ink-faint);
  border: 1px solid var(--line-2);
  border-radius: 4px;
  padding: 0 4px;
}
/* 远端专属分支标注：与「当前分支」同规格的中性角标，
   只作事实标注（本地无此分支、选中会建跟踪分支），不喧宾夺主、不用动作色。 */
.branch-item .bi-remote {
  flex: none;
  font-size: 10px;
  font-family: var(--sans);
  color: var(--ink-faint);
  border: 1px solid var(--line-2);
  border-radius: 4px;
  padding: 0 4px;
}
/* 新建分支行：动作语义走长空青，与切换项区分；名字仍等宽。 */
.branch-item.branch-create {
  border-top: 1px solid var(--line);
  border-radius: 0 0 5px 5px;
  color: var(--azure);
}
.branch-item.branch-create .bc-label {
  flex: none;
  font-size: 11px;
  font-family: var(--sans);
}
.branch-item.branch-create:disabled {
  opacity: 0.5;
  cursor: default;
}
.branch-empty {
  padding: 7px 9px;
  font-size: 11.5px;
  color: var(--ink-faint);
}

/* 执行中 spinner（低调、reduced-motion 尊重）。 */
.spin {
  flex: none;
  width: 12px;
  height: 12px;
  border: 1.6px solid var(--line-2);
  border-top-color: var(--azure);
  border-radius: 50%;
  animation: git-spin 0.7s linear infinite;
}
@keyframes git-spin {
  to {
    transform: rotate(360deg);
  }
}
@media (prefers-reduced-motion: reduce) {
  .spin {
    animation-duration: 1.6s;
  }
  .chev {
    transition: none;
  }
}
</style>
