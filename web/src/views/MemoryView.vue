<script setup lang="ts">
/**
 * 记忆——导航第六格。
 *
 * 🔴 **两种形态不许混**：事实用表格、上下文用卡片。
 * 把两者混成一个统一的「记忆条目列表」，一屏几十条自然语言，用户读不下去也不知道
 * 该信哪条——那正是右栏崩掉的同一种崩法。
 *
 * 控件一律抄既有的那一份（控件出处表）：左栏容器抄 ActionCenterView 的
 * `.ac-list`，主按钮抄 `.ac-new`（**云鸢没有实心填充的主按钮**——所有强调按钮都是
 * 「wash 底 + soft 边 + ink 字」，画成实心蓝白字是错的），卡片抄 kite.css 的 `.card`。
 */
import { computed, onMounted, ref } from 'vue'
import MemoryLibrary from '../components/MemoryLibrary.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import { useSettingsUiStore } from '../stores/settingsUi'
import { t } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import { useMemoryGovern } from '../composables/useMemoryGovern'
import { useFitViewportHeight } from '../composables/useFitViewportHeight'
import { hasRealTime } from '../util/zeroTime'
import {
  MEMORY_CATEGORIES,
  deleteMemoryEntry,
  fetchMemoryContext,
  fetchMemoryFacts,
  updateMemoryEntry,
  type MemoryCategory,
  type MemoryContext,
  type MemoryEntry,
  type MemoryFactProject,
} from '../api/memory'

const settingsUi = useSettingsUiStore()

/** 左栏五格：一格事实 + 四格上下文。事实那一格永远在——它没有开关。 */
type MemorySection = 'facts' | MemoryCategory

const section = ref<MemorySection>('facts')
const facts = ref<MemoryFactProject[]>([])
const context = ref<MemoryContext | null>(null)
const loading = ref(true)
const failed = ref(false)
const editingEntry = ref<string | null>(null)
const editingDraft = ref('')
const editBusy = ref(false)
const editError = ref('')
const pendingChange = ref<{ entry: MemoryEntry; remove: boolean } | null>(null)
const editedMemory = computed(()=>context.value?.entries.find(entry=>entry.id===editingEntry.value))
const evidenceOpen = ref<string | null>(null)

const CATEGORY_LABEL: Record<MemoryCategory, MessageKey> = {
  alias: 'memory.category.alias',
  pairing: 'memory.category.pairing',
  habit: 'memory.category.habit',
  portrait: 'memory.category.portrait',
}

const SOURCE_LABEL: Record<string, MessageKey> = {
  agent: 'memory.source.agent',
  kite: 'memory.source.kite',
  session: 'memory.source.session',
  user: 'memory.source.user',
  digest: 'memory.source.digest',
}


async function load() {
  const initialLoad = context.value === null
  if (initialLoad) loading.value = true
  failed.value = false
  try {
    const [factRows, contextRows] = await Promise.all([fetchMemoryFacts(), fetchMemoryContext()])
    facts.value = factRows
    context.value = contextRows
  } catch {
    failed.value = true
  } finally {
    if (initialLoad) loading.value = false
  }
}

onMounted(load)

// ── 页面高度钉在视口剩下的那一截（抽成共用 composable）──────────
// 工作台各页同一口径：useFitViewportHeight（首帧兜底见 kite.css 的 --kite-fit-h）。
const pageEl = ref<HTMLElement | null>(null)
useFitViewportHeight(pageEl)

// ── 记忆整理这一件事──────────────────────────
//
// 此入口开启一场记忆整理会话并填入开场提示，
// 有需求当场跟它说。此前这里摆了两个按钮（「让智能体整理一下」+「现在整理一次」），
// 用户当场问「不都是让智能体整理么」——那两个的区别是**实现路径**，不该出现在界面上。
// 没人看的那条（每天/空闲自动）仍走无人值守，但那不需要按钮。
//
// 🔴 这一段整体抽进了 useMemoryGovern：归档页现在也有同样这三个入口，
// 而起 PTY 会话那三节（起 / 等它真进权威快照 / 超时兜底）是踩出来的，不是想出来的——
// 复制第二份就等于把「回执先于快照到达」那个坑再踩一遍。
const {
  governing,
  governError,
  governReady,
  governBlockedReason,
  governGoModels,
  stoppingDigest,
  digesting,
  digestStartedAt,
  lastRunLine,
  relativeDuration,
  stopDigest,
  governWithAgent,
} = useMemoryGovern({ context, reload: load })

const contextEnabled = computed(() => context.value?.enabled === true)
const hasMemoryAgent = computed(() => Boolean(context.value?.settings.agentMachineId))

/** 事实层的条数：项目数，不是路径数——左栏说的是「几个项目」。 */
const factCount = computed(() => facts.value.length + (context.value?.entries.length ?? 0))

function categoryCount(category: MemoryCategory): number {
  return context.value?.counts?.[category] ?? 0
}

/** 实心点 = 有内容；空心点 = 这一类还没有（上下文层关着时下面三类都是空心）。 */
function categoryFilled(category: MemoryCategory): boolean {
  return contextEnabled.value && categoryCount(category) > 0
}

const visibleEntries = computed(() => {
  if (!context.value || section.value === 'facts') return []
  return context.value.entries.filter((entry) => entry.category === section.value)
})

const portraitEntry = computed(
  () => context.value?.entries.find((entry) => entry.category === 'portrait') ?? null,
)

function relativeTime(iso?: string): string {
  // 🔴 「没有这个时间」必须在这里就被认出来。
  //
  // 此前这里只挡了 `!iso` 与 `Number.isNaN(diff)`，而 Go 的零值时间
  // `"0001-01-01T00:00:00Z"` 两条都不满足：非空、可解析、差值是个合法的巨大数字，
  // 于是它一路走到「{n} 天前」——用户看到的是「最近一次 739860 天前」
  // （739860 天 ÷ 365.25 ≈ 2026 年，正是从公元元年数到今天）。
  if (!hasRealTime(iso)) return t('memory.neverUsed')
  const diff = Date.now() - new Date(iso as string).getTime()
  if (Number.isNaN(diff)) return t('memory.neverUsed')
  const minutes = Math.round(diff / 60_000)
  if (minutes < 1) return t('memory.justNow')
  if (minutes < 60) return t('memory.minutesAgo').replace('{n}', String(minutes))
  const hours = Math.round(minutes / 60)
  if (hours < 24) return t('memory.hoursAgo').replace('{n}', String(hours))
  const days = Math.round(hours / 24)
  return t('memory.daysAgo').replace('{n}', String(days))
}

function sourceText(entry: MemoryEntry): string {
  const key = SOURCE_LABEL[entry.source]
  return key ? t(key) : t('memory.source.kite')
}

// 「依据」和「读过」是两件事，各说各的：
//   - 依据：这条记忆凭什么这么说（记下它的那几次会话），时间是依据发生的时候；
//   - 读过：之后有智能体经工具把它读走了几次，时间是最近一次被读走的时候。
// 此前依据那一行在「依据没带时间」时借用了 memory.neverUsed，于是被读过好几次的记忆
// 也写着「最近一次 还没用过」。依据没时间就只说次数，不借任何「用没用过」的话。
function evidenceText(entry: MemoryEntry): string {
  const count = entry.sampleCount || entry.evidence.length
  // 零值时间是 truthy，`find((item) => item.at)` 会把它当成一条有效证据选中——
  // 同一个坑的另一半，同样走 hasRealTime 那把尺子。
  const latest = latestRealTime(entry.evidence.map((item) => item.at))
  if (!count) return t('memory.evidenceUnknown')
  if (!latest) return t('memory.evidenceCount').replace('{n}', String(count))
  return t('memory.evidenceSummary')
    .replace('{n}', String(count))
    .replace('{when}', relativeTime(latest))
}

function readText(entry: MemoryEntry): string {
  const count = entry.readCount ?? 0
  if (count <= 0) return t('memory.readNever')
  if (!hasRealTime(entry.lastReadAt)) return t('memory.readCount').replace('{n}', String(count))
  return t('memory.readSummary')
    .replace('{n}', String(count))
    .replace('{when}', relativeTime(entry.lastReadAt))
}

function latestRealTime(values: Array<string | undefined | null>): string | undefined {
  let best: string | undefined
  let bestAt = -Infinity
  for (const value of values) {
    if (!hasRealTime(value)) continue
    const at = new Date(value as string).getTime()
    if (!Number.isNaN(at) && at > bestAt) {
      bestAt = at
      best = (value as string).trim()
    }
  }
  return best
}

function startEdit(entry: MemoryEntry) {
  editingEntry.value = entry.id
  editingDraft.value = entry.content
}

async function commitEdit(entry: MemoryEntry | undefined) {
 if(!entry || editBusy.value)return
 const next=editingDraft.value.trim();if(!next)return
 editBusy.value=true;editError.value=''
 try {if(next!==entry.content)await updateMemoryEntry(entry.id,{content:next});editingEntry.value=null;await load()}catch{editError.value=t('memory.library.saveFailed')}finally{editBusy.value=false}
}
function toggleEntryState(entry: MemoryEntry) { pendingChange.value={entry,remove:false} }
function removeEntry(entry: MemoryEntry) { pendingChange.value={entry,remove:true} }
async function applyEntryChange() {
 if(!pendingChange.value || editBusy.value)return
 editBusy.value=true;editError.value=''
 try{const action=pendingChange.value;if(action.remove)await deleteMemoryEntry(action.entry.id);else await updateMemoryEntry(action.entry.id,{state:action.entry.state==='active'?'disabled':'active'});pendingChange.value=null;await load()}catch{editError.value=t('memory.library.saveFailed')}finally{editBusy.value=false}
}



function openSettings() {
  // 就在知识页上开设置弹框的「记忆」一栏，不把人带走。
  settingsUi.openAt('memory')
}

</script>

<template>
  <main ref="pageEl" class="mem-page" data-testid="memory-page">
    <div class="mem-grid" :class="{ 'library-home': section === 'facts' }">
      <!-- ══ 左：分类，不是列表 ══ -->
      <aside class="mem-nav" data-testid="memory-nav">
        <!-- 图书馆首页的整理入口在工具栏「更多」里，这里只在分类页出现。 -->
        <template v-if="section !== 'facts'">
        <button
          type="button"
          class="mem-govern"
          data-testid="memory-govern"
          :disabled="!governReady || governing"
          :title="governBlockedReason || t('memory.govern.hint')"
          @click="governWithAgent()"
        >
          {{ governing ? t('memory.govern.opening') : t('memory.governWithAgent') }}
        </button>
        <p v-if="governBlockedReason" class="mem-govern-note" data-testid="memory-govern-blocked">
          {{ governBlockedReason }}
          <router-link v-if="governGoModels" to="/team/models">{{ t('team.mem.block.goModels') }}</router-link>
        </p>
        <p v-else-if="governError" class="mem-govern-note error" data-testid="memory-govern-error">
          {{ governError }}
        </p>
        <!-- 起得来就要停得掉，而且要在用户看得见的那个地方停：
             一轮整理最长跑几分钟，这几分钟里既起不了新的一轮，也不该只能干等。 -->
        <p v-if="digesting" class="mem-govern-note" data-testid="memory-digest-running">
          {{ t('memory.digest.running', { duration: relativeDuration(digestStartedAt) }) }}
          <button
            type="button"
            class="mem-note-action"
            data-testid="memory-digest-stop"
            :disabled="stoppingDigest"
            @click="stopDigest"
          >
            {{ stoppingDigest ? t('memory.digest.stopping') : t('memory.digest.stop') }}
          </button>
        </p>
        <!-- 整理入口从设置页收敛到这里之后，「上次整理」也该在这儿看得见；
             自动跑的那一轮还要说得出它是自动来的。 -->
        <p v-else-if="lastRunLine" class="mem-govern-note" data-testid="memory-last-run">
          {{ lastRunLine }}
        </p>
        </template>

        <nav class="mem-nav-scroll" :aria-label="t('memory.title')">
          <button
            type="button"
            class="mem-item"
            :class="{ on: section === 'facts' }"
            data-testid="memory-nav-facts"
            :aria-current="section === 'facts' ? 'page' : undefined"
            @click="section = 'facts'"
          >
            <span class="mem-dot" :class="{ filled: factCount > 0 }" aria-hidden="true"></span>
            <span class="mem-item-name">{{ t('memory.library.title') }}</span>
            <span class="mem-item-count">{{ factCount || '—' }}</span>
          </button>

          <button
            v-for="category in MEMORY_CATEGORIES"
            :key="category"
            type="button"
            class="mem-item"
            :class="{ on: section === category }"
            :data-testid="`memory-nav-${category}`"
            :aria-current="section === category ? 'page' : undefined"
            @click="section = category"
          >
            <span class="mem-dot" :class="{ filled: categoryFilled(category) }" aria-hidden="true"></span>
            <span class="mem-item-name">{{ t(CATEGORY_LABEL[category]) }}</span>
            <span class="mem-item-count">{{ categoryFilled(category) ? categoryCount(category) : '—' }}</span>
          </button>
        </nav>

        <button v-if="section !== 'facts'" type="button" class="mem-settings" data-testid="memory-settings-link" @click="openSettings">
          {{ t('memory.settingsEntry') }}
        </button>
      </aside>

      <!-- ══ 右：内容 ══ -->
      <section class="mem-main" data-testid="memory-main">
        <p v-if="loading" class="mem-muted">{{ t('memory.loading') }}</p>
        <p v-else-if="failed" class="mem-muted" data-testid="memory-failed">{{ t('memory.loadFailed') }}</p>

        <!-- 图书馆首页不再单开一行放整理与设置：整理、设置收进工具栏「更多」，
             上次整理写在整理那一项下面；正在整理 / 开会话 / 出错这类要人知道的，才在工具栏露一个状态。 -->
        <MemoryLibrary v-else-if="section === 'facts'" :context="context" :facts="facts" @changed="load">
          <template #status>
            <span v-if="governing" class="mem-status" data-testid="memory-govern-opening">{{ t('memory.govern.opening') }}</span>
            <span v-else-if="digesting" class="mem-status" data-testid="memory-digest-running">
              <i class="mem-status-dot" aria-hidden="true"></i>
              <span class="mem-status-text">{{ t('memory.digest.running', { duration: relativeDuration(digestStartedAt) }) }}</span>
              <button type="button" class="mem-note-action" data-testid="memory-digest-stop" :disabled="stoppingDigest" @click="stopDigest">
                {{ stoppingDigest ? t('memory.digest.stopping') : t('memory.digest.stop') }}
              </button>
            </span>
            <span v-else-if="governError" class="mem-status error" role="alert" :title="governError" data-testid="memory-govern-error">{{ governError }}</span>
          </template>
          <template #menu-top>
            <button type="button" data-testid="memory-govern" :disabled="!governReady || governing" :title="governBlockedReason || t('memory.govern.hint')" @click="governWithAgent()">
              <span>{{ t('memory.governWithAgent') }}</span>
              <small v-if="governBlockedReason" class="mem-menu-note" data-testid="memory-govern-blocked">{{ governBlockedReason }}<router-link v-if="governGoModels" to="/team/models" @click.stop>{{ t('team.mem.block.goModels') }}</router-link></small>
              <small v-else-if="lastRunLine" class="mem-menu-note" data-testid="memory-last-run">{{ lastRunLine }}</small>
            </button>
            <hr />
          </template>
          <template #menu-bottom>
            <hr />
            <button type="button" data-testid="memory-settings-link" @click="openSettings">{{ t('memory.settingsEntry') }}</button>
          </template>
        </MemoryLibrary>

        <!-- ── 上下文层关着：这一格仍在，下面是说明 + 去开的入口 ── -->
        <template v-else-if="!contextEnabled">
          <header class="mem-head">
            <h2>{{ t(CATEGORY_LABEL[section as MemoryCategory]) }}</h2>
          </header>
          <div class="mem-notice" data-testid="memory-context-off">
            <p class="mem-notice-lead">{{ t('memory.off.lead') }}</p>
            <p>{{ t('memory.off.detail') }}</p>
            <button type="button" class="mem-primary" data-testid="memory-enable" @click="openSettings">
              {{ t('memory.off.action') }}
            </button>
          </div>
        </template>

        <!-- ── 「云鸢眼中的你」：一段短文，不是条目堆砌 ── -->
        <template v-else-if="section === 'portrait'">
          <header class="mem-head">
            <h2>{{ t('memory.category.portrait') }}</h2>
          </header>
          <p class="mem-caveat" data-testid="memory-portrait-caveat">{{ t('memory.portrait.caveat') }}</p>
          <p v-if="!portraitEntry" class="mem-empty" data-testid="memory-portrait-empty">
            {{ t('memory.empty.portrait') }}
          </p>
          <template v-else>
            <div class="card mem-portrait" data-testid="memory-portrait">
              <p class="mem-portrait-text">{{ portraitEntry.content }}</p>
              <p class="mem-provenance">
                <span data-testid="memory-portrait-read">{{ readText(portraitEntry) }}</span>
                <span class="mem-provenance-by">
                  {{ t('memory.writtenBy').replace('{who}', sourceText(portraitEntry)) }}
                </span>
              </p>
            </div>
            <div class="mem-portrait-acts">
              <button type="button" class="btn" data-testid="memory-portrait-edit" @click="startEdit(portraitEntry)">
                {{ t('memory.edit') }}
              </button>
              <button type="button" class="btn" data-testid="memory-portrait-forget" @click="removeEntry(portraitEntry)">
                {{ t('memory.forgetAll') }}
              </button>
            </div>
          </template>
        </template>

        <!-- ── 上下文层：卡片。一句话必须连着它的来历一起读 ── -->
        <template v-else>
          <header class="mem-head">
            <h2>{{ t(CATEGORY_LABEL[section as MemoryCategory]) }}</h2>
            <span class="mem-head-count">
              {{ t('memory.entryCount').replace('{n}', String(visibleEntries.length)) }}
            </span>
          </header>

          <p v-if="!hasMemoryAgent" class="mem-notice-inline" data-testid="memory-no-agent">
            {{ t('memory.empty.noAgent') }}
            <button type="button" class="mem-ghost" @click="openSettings">{{ t('memory.pickAgent') }}</button>
          </p>

          <p v-if="visibleEntries.length === 0" class="mem-empty" data-testid="memory-entries-empty">
            {{ t('memory.empty.freshlyEnabled') }}
          </p>

          <article
            v-for="entry in visibleEntries"
            :key="entry.id"
            class="card mem-card"
            :class="{ disabled: entry.state !== 'active' }"
            data-testid="memory-card"
          >
            <p class="mem-card-text">{{ entry.content }}</p>
            <p class="mem-provenance">
              <span data-testid="memory-evidence">{{ evidenceText(entry) }}</span>
              <span class="mem-provenance-read" data-testid="memory-read">{{ readText(entry) }}</span>
              <button
                v-if="entry.evidence.length"
                type="button"
                class="mem-link"
                data-testid="memory-evidence-toggle"
                @click="evidenceOpen = evidenceOpen === entry.id ? null : entry.id"
              >
                {{ t('memory.seeEvidence') }}
              </button>
              <span class="mem-provenance-by">
                {{ t('memory.writtenBy').replace('{who}', sourceText(entry)) }}
              </span>
            </p>

            <ul v-if="evidenceOpen === entry.id" class="mem-evidence-list" data-testid="memory-evidence-list">
              <li v-for="(item, index) in entry.evidence" :key="`${entry.id}-${index}`">
                <span class="mem-evidence-label">{{ item.label || t('memory.evidenceUnnamed') }}</span>
                <span v-if="hasRealTime(item.at)" class="mem-evidence-when">{{ relativeTime(item.at) }}</span>
              </li>
            </ul>

            <p v-if="entry.state !== 'active'" class="mem-disabled-note" data-testid="memory-disabled-note">
              {{ t('memory.disabledNote') }}
            </p>

            <div class="mem-card-acts">
              <button type="button" class="btn" data-testid="memory-card-edit" @click="startEdit(entry)">
                {{ t('memory.edit') }}
              </button>
              <button type="button" class="btn" data-testid="memory-card-toggle" @click="toggleEntryState(entry)">
                {{ entry.state === 'active' ? t('memory.disable') : t('memory.enable') }}
              </button>
              <button type="button" class="btn no" data-testid="memory-card-delete" @click="removeEntry(entry)">
                {{ t('memory.delete') }}
              </button>
            </div>
          </article>
        </template>
      </section>
    </div>
  </main>
  <Teleport to="body"><ConfirmDialog :open="!!editingEntry" :title="t('memory.edit')" :confirm-label="t('common.save')" :busy="editBusy" @cancel="editingEntry=null" @confirm="commitEdit(editedMemory)"><textarea v-model="editingDraft" data-testid="memory-card-input" :aria-label="t('memory.edit')" maxlength="2000" rows="6" style="width:100%;font:inherit;padding:10px;border:1px solid var(--line);background:var(--paper);color:var(--ink);border-radius:8px"/><p v-if="editError" role="alert">{{ editError }}</p></ConfirmDialog><ConfirmDialog :open="!!pendingChange" :title="pendingChange?.remove ? t('memory.delete') : t(pendingChange?.entry.state==='active'?'memory.disable':'memory.enable')" :message="pendingChange?.remove ? t('memory.library.deleteHint') : t('memory.library.stateHint')" :danger="pendingChange?.remove" :busy="editBusy" @cancel="pendingChange=null" @confirm="applyEntryChange"><p v-if="editError" role="alert">{{ editError }}</p></ConfirmDialog></Teleport>
</template>

<style scoped>
.mem-page {
  display: flex;
  flex-direction: column;
  /* 首帧兜底（顶栏 + 订阅横幅）；挂载后 useFitViewportHeight 写行内高度覆盖它。 */
  height: var(--kite-fit-h);
  min-height: 420px;
  box-sizing: border-box;
  padding: 12px 20px 16px;
}
.mem-grid {
  /* 分类栏宽 244px，右侧为主要内容区。 */
  display: grid;
  grid-template-columns: 244px minmax(0, 1fr);
  gap: 12px;
  flex: 1 1 auto;
  min-height: 0;
}

/* ── 左栏：抄 ActionCenterView 的 .ac-list ── */
.mem-nav {
  display: flex;
  flex-direction: column;
  min-width: 0;
  min-height: 0;
  overflow: hidden;
  padding: 10px;
  border: 1px solid var(--line);
  border-radius: 12px;
  background: var(--paper-2);
}
/* 强调按钮 = wash 底 + soft 边 + ink 字。云鸢没有实心填充的主按钮。 */
.mem-govern,
.mem-primary {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  flex: none;
  width: 100%;
  min-height: 34px;
  margin-bottom: 10px;
  border: 1px solid var(--azure-soft);
  border-radius: 9px;
  padding: 6px 10px;
  background: var(--azure-wash);
  color: var(--azure-ink);
  font: inherit;
  font-size: 13px;
  font-weight: 600;
  cursor: pointer;
}
.mem-govern:hover,
.mem-primary:hover {
  border-color: var(--azure);
  background: var(--paper-3);
  color: var(--azure-strong);
}
.mem-primary { width: auto; margin: 12px 0 0; padding: 6px 14px; }
/* 「现在整理一次」比「让智能体整理一下」低一档：同样的形状，去掉 wash 底与重字重。
   云鸢没有实心填充的主按钮，这里也不例外。 */
.mem-digest-now {
  display: flex;
  align-items: center;
  justify-content: center;
  flex: none;
  width: 100%;
  min-height: 30px;
  margin: -4px 0 10px;
  border: 1px solid var(--line);
  border-radius: 9px;
  padding: 5px 10px;
  background: transparent;
  color: var(--ink-soft);
  font: inherit;
  font-size: 12px;
  cursor: pointer;
}
.mem-digest-now:hover:not(:disabled) { border-color: var(--azure-soft); color: var(--azure-ink); }
.mem-digest-now:disabled { opacity: 0.5; cursor: not-allowed; }
/* 注脚，不是结论。
   此前 .mem-govern-note 全仓**没有任何一条样式规则**——它就是个裸 <p>：正文字号、
   正文颜色，与主内容一样重。于是「上次整理：… 读了 25 条归档」喧宾夺主，
   而它本该是一句注脚。左栏那一格的层级是：按钮 > 分类导航 > 注脚。 */
.mem-govern-note {
  flex: none;
  margin: -4px 0 10px;
  color: var(--ink-faint);
  font-size: 12px;
  line-height: 1.5;
}
/* 出错那一行要看得出是错误，不与普通注脚同色（同样此前没有规则）。 */
.mem-govern-note.error { color: var(--vermilion); }
/* 注脚里的那个动作（「停下这一轮」）：跟着注脚走，别长成第二个主按钮。 */
.mem-note-action {
  margin-left: 6px;
  border: none;
  padding: 0;
  background: none;
  font: inherit;
  font-size: 12px;
  color: var(--azure);
  text-decoration: underline;
  cursor: pointer;
}
.mem-note-action:hover:not(:disabled) { color: var(--azure-strong); }
.mem-note-action:disabled { color: var(--ink-faint); cursor: default; text-decoration: none; }
.mem-nav-scroll { flex: 1 1 auto; min-height: 0; overflow-y: auto; }
.mem-item {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  margin-bottom: 4px;
  padding: 8px 9px;
  border: 1px solid transparent;
  border-radius: 9px;
  background: none;
  font: inherit;
  font-size: 13px;
  text-align: left;
  color: var(--ink);
  cursor: pointer;
}
.mem-item:hover { background: var(--paper-3); }
.mem-item.on { border-color: var(--azure-soft); background: var(--azure-wash); font-weight: 600; }
.mem-item-name { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.mem-item-count { flex: none; color: var(--ink-faint); font-size: 12px; font-variant-numeric: tabular-nums; }
/* 实心点 = 有内容；空心点 = 这一类还没有。 */
.mem-dot {
  flex: none;
  box-sizing: border-box;
  width: 8px;
  height: 8px;
  border: 1px solid var(--ink-faint);
  border-radius: 50%;
  background: none;
}
.mem-dot.filled { border-color: var(--teal); background: var(--teal); }
.mem-settings {
  flex: none;
  margin-top: 10px;
  padding: 7px 9px;
  border: 1px solid var(--line);
  border-radius: 9px;
  background: var(--paper-2);
  color: var(--ink-2);
  font: inherit;
  font-size: 12.5px;
  cursor: pointer;
}
.mem-settings:hover { border-color: var(--azure-soft); color: var(--azure-ink); }

/* ── 右栏 ── */
.mem-main {
  min-width: 0;
  min-height: 0;
  overflow-y: auto;
  padding: 2px 4px 0 0;
}
.mem-head { display: flex; align-items: baseline; gap: 10px; margin: 2px 0 12px; }
.mem-head h2 { margin: 0; font-size: 15px; font-weight: 600; color: var(--ink); }
.mem-head-count { color: var(--ink-faint); font-size: 12px; }
.mem-head .mem-ghost { margin-left: auto; }
.mem-muted, .mem-empty { color: var(--ink-faint); font-size: 13px; line-height: 1.6; }
.mem-empty { padding: 28px 0; max-width: 46em; }
.mem-ghost {
  border: 1px solid transparent;
  border-radius: 7px;
  padding: 3px 8px;
  background: none;
  color: var(--ink-2);
  font: inherit;
  font-size: 12px;
  cursor: pointer;
}
.mem-ghost:hover { border-color: var(--line); background: var(--paper-3); color: var(--ink); }
.mem-link {
  border: 0;
  padding: 0 2px;
  background: none;
  color: var(--azure);
  font: inherit;
  font-size: 12px;
  cursor: pointer;
}
.mem-sr {
  position: absolute;
  width: 1px;
  height: 1px;
  overflow: hidden;
  clip-path: inset(50%);
  white-space: nowrap;
}

/* ── 事实：表格 ── */
.mem-project {
  margin-bottom: 12px;
  border: 1px solid var(--line);
  border-radius: 10px;
  background: var(--paper-2);
  padding: 11px 13px 6px;
}
.mem-project-head { display: flex; align-items: baseline; gap: 10px; margin-bottom: 6px; min-width: 0; }
.mem-project-name { font-size: 13.5px; font-weight: 600; color: var(--ink); }
.mem-project-remote {
  min-width: 0;
  overflow: hidden;
  color: var(--ink-faint);
  font-family: var(--mono);
  font-size: 11.5px;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.mem-table { width: 100%; border-collapse: collapse; font-size: 12.5px; }
.mem-table th {
  padding: 4px 6px;
  border-bottom: 1px solid var(--line-2);
  color: var(--ink-faint);
  font-size: 11px;
  font-weight: 600;
  text-align: left;
}
.mem-table td { padding: 7px 6px; border-bottom: 1px solid var(--line-2); color: var(--ink); vertical-align: top; }
.mem-table tr:last-child td { border-bottom: 0; }
.mem-table tr.stale td { color: var(--ink-faint); }
.mem-path { font-family: var(--mono); font-size: 12px; word-break: break-all; }
.mem-stale { display: block; color: var(--ink-faint); font-size: 11px; }
.mem-row-acts { text-align: right; white-space: nowrap; }

/* ── 上下文：卡片 ── */
.mem-card { margin-bottom: 10px; }
.mem-card.disabled { background: var(--paper); }
.mem-card.disabled .mem-card-text { color: var(--ink-faint); }
.mem-card-text { margin: 0 0 9px; font-size: 13.5px; line-height: 1.6; color: var(--ink); }
.mem-card-input {
  width: 100%;
  margin-bottom: 9px;
  padding: 6px 9px;
  border: 1px solid var(--azure-soft);
  border-radius: 7px;
  background: var(--paper);
  color: var(--ink);
  font: inherit;
  font-size: 13.5px;
}
.mem-provenance {
  display: flex;
  align-items: baseline;
  flex-wrap: wrap;
  gap: 6px;
  margin: 0;
  color: var(--ink-faint);
  font-size: 12px;
}
.mem-provenance-by { margin-left: auto; }
.mem-provenance-read::before { content: '·'; margin-right: 6px; }
.mem-evidence-list { margin: 8px 0 0; padding: 8px 10px; border-radius: 8px; background: var(--paper); list-style: none; }
.mem-evidence-list li { display: flex; gap: 10px; padding: 3px 0; font-size: 12px; color: var(--ink-2); }
.mem-evidence-label { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.mem-evidence-when { margin-left: auto; flex: none; color: var(--ink-faint); }
.mem-disabled-note { margin: 8px 0 0; color: var(--ink-faint); font-size: 12px; }
.mem-card-acts { display: flex; align-items: center; gap: 9px; margin-top: 12px; }
.mem-portrait-acts { display: flex; align-items: center; gap: 9px; margin-top: 12px; }
.mem-portrait-text { margin: 0 0 10px; font-size: 14px; line-height: 1.75; color: var(--ink); }
.mem-caveat { max-width: 44em; margin: 0 0 12px; color: var(--ink-2); font-size: 12.5px; line-height: 1.6; }
.mem-notice {
  max-width: 44em;
  padding: 14px 16px;
  border: 1px solid var(--line);
  border-radius: 10px;
  background: var(--paper-2);
  color: var(--ink-2);
  font-size: 13px;
  line-height: 1.65;
}
.mem-notice p { margin: 0 0 8px; }
.mem-notice-lead { color: var(--ink); font-weight: 600; }
.mem-notice-inline {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  margin: 0 0 12px;
  padding: 9px 11px;
  border: 1px solid var(--gold-line);
  border-radius: 10px;
  color: var(--ink-2);
  font-size: 12.5px;
}

@media (max-width: 900px) {
  .mem-page { padding: 10px 12px 14px; }
  .mem-grid { grid-template-columns: minmax(0, 1fr); }
  .mem-nav { max-height: 42vh; }
  .mem-project { padding: 10px 11px 4px; }
  .mem-table thead { display: none; }
  .mem-table td { display: block; padding: 3px 0; border-bottom: 0; }
  .mem-table tr { display: block; padding: 8px 0; border-bottom: 1px solid var(--line-2); }
  .mem-row-acts { text-align: left; }
}

.mem-grid.library-home{grid-template-columns:minmax(0,1fr);grid-template-rows:minmax(0,1fr)}.library-home .mem-nav{display:none}.library-home .mem-main{display:flex;flex-direction:column;padding:0}
.mem-status{display:inline-flex;align-items:center;gap:8px;min-width:0;height:30px;padding:0 10px;border-radius:999px;border:1px solid var(--line);background:var(--paper-2);font-size:12px;color:var(--ink-2);white-space:nowrap}
.mem-status-text{overflow:hidden;text-overflow:ellipsis}
.mem-status{max-width:100%;box-sizing:border-box}
.mem-status.error{display:block;border-color:color-mix(in srgb,var(--vermilion) 45%,transparent);color:var(--verm-ink);line-height:28px;overflow:hidden;text-overflow:ellipsis;border-radius:10px}
@media(max-width:1000px){.mem-status.error{white-space:normal;line-height:1.4;height:auto;min-height:30px;padding:5px 10px}}
.mem-status-dot{width:7px;height:7px;border-radius:50%;background:var(--azure);flex:none;animation:mem-pulse 1.4s ease-in-out infinite}
@keyframes mem-pulse{50%{opacity:.35}}
@media (prefers-reduced-motion:reduce){.mem-status-dot{animation:none}}
.mem-menu-note{font-size:11px;line-height:1.5;color:var(--ink-faint);font-weight:400}
</style>
