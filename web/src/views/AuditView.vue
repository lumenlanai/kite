<script setup lang="ts">
// 审计：三份记录合成两层。
//
// 在这之前同一批事记在三个页面里，两边各瞎一半——调用审计是平的，看不出哪几条属于同一件事；
// 委派页那张任务表又看不出这件事花了几次调用、卡在哪一次；授权中心还单独有个审计页签。
//
//   上层：一行 = 一件事，或一条不挂在任何一件事下面的独立记录（靠有没有展开箭头区分）
//   下层：一行 = 一次调用或一次权限判定，**展开才取**
//
// 形态基准 = （画板「审计 · 三份记录合一」）。
//
// 🔴 relay 只回码不回文案（服务端没有账号语言这个概念），所以「发生了什么」一律在这里查文案。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import {
  listAuditSteps, listAuditThreads,
  type AuditCategory, type AuditOrigin, type AuditResult, type AuditStep, type AuditThread, type AuditThreadPage,
} from '../api/audit'
import ChevronIcon from '../components/icons/ChevronIcon.vue'
import KSelect from '../components/ui/KSelect.vue'
import FileIcon from '../components/icons/FileIcon.vue'
import { locale, t, type MessageKey } from '../i18n'
import { humanizeError } from '../api/errors'

// 并进「安全」页时（embedded）：标题与分类由左栏接管，分类经 category 传进来。
const props = defineProps<{ embedded?: boolean; category?: AuditCategory | '' }>()
const pageSize = 25
const route = useRoute()
const page = ref(0)
const query = ref('')
// 分类是这一页的主筛选：用户问的是「这是哪一类事」，
// 不是「谁发起的」——后者对「跨机执行命令」这种行只会答出一个没有信息量的「你」。
const categoryFilter = ref<AuditCategory | ''>('')
const resultFilter = ref<AuditResult | ''>('')
const windowFilter = ref<'24h' | '7d' | '30d'>('24h')
const categoryOptions = computed(() => [
  { value: '', label: t('audit.filter.allCategories') },
  { value: 'crossMachine', label: t('audit.category.crossMachine') },
  { value: 'authorization', label: t('audit.category.authorization') },
  { value: 'action', label: t('audit.category.action') },
  { value: 'fromApp', label: t('audit.category.fromApp') },
  { value: 'release', label: t('audit.category.release') },
])
const resultOptions = computed(() => [
  { value: '', label: t('audit.filter.allResults') },
  { value: 'ok', label: t('audit.result.ok') },
  { value: 'error', label: t('audit.result.error') },
  { value: 'denied', label: t('audit.result.denied') },
])
const windowOptions = computed(() => [
  { value: '24h', label: t('audit.filter.last24h') },
  { value: '7d', label: t('audit.filter.last7d') },
  { value: '30d', label: t('audit.filter.last30d') },
])
const data = ref<AuditThreadPage | null>(null)
const loading = ref(false)
const error = ref('')
const slow = ref(false)
let slowTimer: ReturnType<typeof setTimeout> | undefined
// 展开态：一件事一份子行；失败与加载中各自记，免得一处出错整页看不了。
const expanded = ref<Set<string>>(new Set())
const steps = ref<Record<string, AuditStep[]>>({})
const stepsLoading = ref<Set<string>>(new Set())
const stepsError = ref<Record<string, string>>({})
let requestID = 0

const totalPages = computed(() => Math.max(1, Math.ceil((data.value?.total ?? 0) / pageSize)))
const summary = computed(() => data.value?.summary ?? {
  windowMinutes: 15, total: 0, headless: 0, app: 0, failures: 0, baselinePer15: 0,
})

function sinceOf(window: '24h' | '7d' | '30d', anchor: string): string {
  const hours = window === '24h' ? 24 : window === '7d' ? 24 * 7 : 24 * 30
  return new Date(Date.parse(anchor) - hours * 3600_000).toISOString()
}

// Keep one cutoff across pages and expanded rows; explicit reload starts a new window.
let windowUntil = new Date(Date.now()).toISOString()
let windowSince = sinceOf(windowFilter.value, windowUntil)

async function load(reset = false) {
  if (reset) {
    windowUntil = new Date(Date.now()).toISOString()
    windowSince = sinceOf(windowFilter.value, windowUntil)
    page.value = 0
    expanded.value = new Set()
  }
  // 子行是按需拉的，重拉列表时把缓存一起丢掉：否则换了筛选或刷新之后再展开，
  // 看到的还是上一次那份——一个只在「展开过、又刷新」这条路径上出现的假象。
  steps.value = {}
  stepsError.value = {}
  const id = ++requestID
  loading.value = true
  error.value = ''
  slow.value = false
  clearTimeout(slowTimer)
  slowTimer = setTimeout(() => { if (id === requestID) slow.value = true }, 1000)
  try {
    const next = await listAuditThreads({
      q: query.value.trim(), category: categoryFilter.value, result: resultFilter.value,
      since: windowSince, until: windowUntil, limit: pageSize, offset: page.value * pageSize,
    })
    if (id !== requestID) return
    data.value = next
    if (page.value > 0 && next.total > 0 && next.entries.length === 0) {
      page.value = Math.max(0, Math.ceil(next.total / pageSize) - 1)
      await load()
    }
  } catch (e) {
    if (id === requestID) error.value = humanizeError(e instanceof Error ? e.message : '', t('audit.error'))
  } finally {
    if (id === requestID) { loading.value = false; slow.value = false; clearTimeout(slowTimer) }
  }
}

function emptyAction() {
  query.value = ''; resultFilter.value = ''; windowFilter.value = '30d'
  void load(true)
}
function retrySteps(thread: AuditThread) {
  delete stepsError.value[thread.id]
  expanded.value = new Set([...expanded.value].filter(id => id !== thread.id))
  void toggle(thread)
}
onBeforeUnmount(() => { ++requestID; clearTimeout(slowTimer) })

async function toggle(thread: AuditThread) {
  if (!thread.expandable) return
  const open = new Set(expanded.value)
  if (open.has(thread.id)) {
    open.delete(thread.id)
    expanded.value = open
    return
  }
  open.add(thread.id)
  expanded.value = open
  if (steps.value[thread.id]) return
  const busy = new Set(stepsLoading.value)
  busy.add(thread.id)
  stepsLoading.value = busy
  try {
    steps.value = {
      ...steps.value,
      [thread.id]: await listAuditSteps(thread.id, windowSince, windowUntil),
    }
    const { [thread.id]: _dropped, ...rest } = stepsError.value
    stepsError.value = rest
  } catch {
    stepsError.value = {
      ...stepsError.value,
      [thread.id]: t('audit.steps.error'),
    }
  } finally {
    const done = new Set(stepsLoading.value)
    done.delete(thread.id)
    stepsLoading.value = done
  }
}

function turn(delta: number) {
  const next = page.value + delta
  if (next < 0 || next >= totalPages.value) return
  page.value = next
  expanded.value = new Set()
  void load()
}

// 今天的记录只报时刻（画板就是 10:24 这样），**不是今天的补上日期**——
// 「最近 7 天」和「全部时间」下整列都是 hh:mm 的话，根本分不清哪条是哪天的。
function formatTime(value: string) {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  const tag = locale.value === 'zh' ? 'zh-CN' : 'en-US'
  const now = new Date()
  const sameDay = date.getFullYear() === now.getFullYear()
    && date.getMonth() === now.getMonth()
    && date.getDate() === now.getDate()
  if (sameDay) {
    return date.toLocaleTimeString(tag, { hour: '2-digit', minute: '2-digit', hour12: false })
  }
  return date.toLocaleString(tag, {
    month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false,
  })
}

function formatDate(value: string) {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return date.toLocaleString(locale.value === 'zh' ? 'zh-CN' : 'en-US', {
    month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
  })
}

function formatDuration(ms: number) {
  if (!ms) return '—'
  if (ms < 1000) return `${ms} ms`
  if (ms < 60_000) return `${(ms / 1000).toFixed(ms < 10_000 ? 1 : 0)} s`
  const minutes = Math.floor(ms / 60_000)
  const seconds = Math.round((ms % 60_000) / 1000)
  return t('audit.duration.minutes', { m: minutes, s: seconds })
}

// 「发生了什么」：relay 给码，这里查文案；查不到的码退回一句中性的说法，绝不把码本身甩给用户。
// 手机上的确认要连结局一起说：没通过、没办成都不能念成「确认了」。
function eventLabel(code?: string, result?: string) {
  if (!code) return t('audit.event.unknown')
  const outcome = code === 'decision.confirm' && result && result !== 'ok' ? (result === 'failed' ? '.failed' : '.denied') : ''
  const key = `audit.event.${code}${outcome}` as MessageKey
  const text = t(key)
  return text === key ? t('audit.event.unknown') : text
}

function threadLabel(thread: AuditThread) {
  // 折叠出来的容器行：一次传输被切成几十片时，上层只留这一行。
  // 有公共前缀就用它说清折的是什么，没有就退回「N 次<这类事>」，不硬编一个标题。
  if (thread.kind === 'group') {
    if (thread.title) return t('audit.group.repeat', { name: thread.title, count: thread.steps })
    return t('audit.group.repeatUnnamed', { what: eventLabel(thread.event, thread.result), count: thread.steps })
  }
  if (thread.title) return thread.title
  if (thread.event) return eventLabel(thread.event, thread.result)
  return t('audit.event.unknown')
}

function stepLabel(step: AuditStep) {
  if (step.type === 'task') return step.title || eventLabel(step.event)
  if (step.type === 'call' && step.purpose) {
    const key = `audit.purpose.${step.purpose}` as MessageKey
    const text = t(key)
    return text === key ? t('audit.purpose.unknown') : text
  }
  return eventLabel(step.event, step.result)
}

// 这一列说的是「在哪、谁在做」。
// 只有「来自其他应用」那一类才谈来源——那时它确实来自别处（文档应用 / 邮件应用 / 项目管理应用），应用标识不上界面、只用展示名。
// 其余三类都是自己机群里的事：写「你」等于什么都没说，用户想知道的是哪台机器、哪个智能体。
function whoLabel(entry: { category?: AuditCategory; sourceName?: string; sourceApp?: string; machineId?: string; agent?: string }) {
  if (entry.category === 'fromApp') {
    const name = entry.sourceName || entry.sourceApp
    return name ? t('audit.source.byApp', { name }) : t('audit.source.byAppUnknown')
  }
  return targetLabel(entry)
}

function targetLabel(entry: { machineId?: string; agent?: string }) {
  return [entry.machineId, entry.agent].filter(Boolean).join(' · ') || '—'
}

function categoryLabel(category?: AuditCategory) {
  if (!category) return ''
  return t(`audit.category.${category}` as MessageKey)
}

// 结果：relay 回的是码，可能是 ok / error / denied 之外的任何一个（dispatched、revoked、locked…）。
// 查不到文案时退回一句中性的说法——**绝不把文案键甩到界面上**（
// 生产实拍到过结果列写着 `audit.result.disp…`）。与 eventLabel 同一条纪律。
function resultLabel(result?: string) {
  if (!result) return t('audit.result.unknown')
  const key = `audit.result.${result}` as MessageKey
  const text = t(key)
  return text === key ? t('audit.result.unknown') : text
}

// 结果的颜色只认三档，其余一律中性——新增一个码时宁可不上色，也不要蒙一个颜色。
function resultTone(result?: string) {
  return result === 'ok' || result === 'error' || result === 'denied' ? result : ''
}

function statusLabel(thread: AuditThread) {
  if (thread.status) {
    const key = `audit.status.${thread.status}` as MessageKey
    const text = t(key)
    if (text !== key) return text
  }
  return resultLabel(thread.result)
}

// 旧链接的等价筛选（判据 C4 不回归）：委派页迁走时留下的 `?origin=app` 仍要落到「应用委托」。
const legacyOriginToCategory: Record<AuditOrigin, AuditCategory> = {
  app: 'fromApp',
  self: 'action',
  agent: 'crossMachine',
}

watch(() => props.category, (next) => {
  if (next === undefined || next === categoryFilter.value) return
  categoryFilter.value = next
  void load(true)
})

onMounted(() => {
  if (props.category !== undefined) {
    categoryFilter.value = props.category
    void load()
    return
  }
  const category = String(route.query.category ?? '')
  if (category === 'crossMachine' || category === 'authorization' || category === 'action' || category === 'fromApp' || category === 'release') {
    categoryFilter.value = category
  } else if (category === 'delegation') {
    // 旧链接 ?category=delegation 承接一版，落到「来自其他应用」。
    categoryFilter.value = 'fromApp'
  } else {
    const origin = String(route.query.origin ?? '')
    if (origin === 'app' || origin === 'self' || origin === 'agent') {
      categoryFilter.value = legacyOriginToCategory[origin]
    }
  }
  void load()
})
</script>

<template>
  <main class="au-page" :class="{ embedded }" data-testid="audit-view">
    <header class="au-head">
      <h1 v-if="!embedded">{{ t('audit.title') }}</h1>
      <p v-if="!embedded" class="au-intro">{{ t('audit.intro') }}</p>
      <span class="au-window" data-testid="audit-window">
        {{ t('audit.summary.total', { n: summary.windowMinutes, count: summary.total }) }}
      </span>
      <button type="button" class="au-refresh" :disabled="loading" @click="load(true)">
        {{ loading ? t('audit.loading') : t('audit.refresh') }}
      </button>
    </header>

    <aside v-if="summary.anomaly" class="au-anomaly" role="status" data-testid="audit-anomaly">
      <span class="au-anomaly-mark">!</span>
      <div>
        <strong>{{ t(`audit.anomaly.${summary.anomaly.reason}` as MessageKey) }}</strong>
        <p>{{ t('audit.anomaly.detail', {
          current: summary.anomaly.current,
          failures: summary.anomaly.failures,
          baseline: summary.anomaly.baselinePer15.toFixed(1),
        }) }}</p>
      </div>
    </aside>

    <form class="au-filters" @submit.prevent="load(true)">
      <input
        v-model="query" type="search" data-testid="audit-search"
        :placeholder="t('audit.search')" :aria-label="t('audit.search')"
      />
      <KSelect
        v-if="!embedded" :model-value="categoryFilter" :options="categoryOptions" :label="t('audit.filter.category')" testid="audit-category"
        @update:model-value="categoryFilter = $event as AuditCategory | ''" @change="load(true)"
      />
      <KSelect
        :model-value="resultFilter" :options="resultOptions" :label="t('audit.filter.result')" testid="audit-result"
        @update:model-value="resultFilter = $event as AuditResult | ''" @change="load(true)"
      />
      <KSelect
        :model-value="windowFilter" :options="windowOptions" :label="t('audit.filter.window')" testid="audit-window-filter"
        @update:model-value="windowFilter = $event as '24h' | '7d' | '30d'" @change="load(true)"
      />
      <button type="submit">{{ t('audit.filter.apply') }}</button>
    </form>

    <section class="au-ledger" :aria-label="t('audit.table')">
      <div class="au-row au-row-head">
        <span></span>
        <span>{{ t('audit.col.time') }}</span>
        <span>{{ t('audit.col.what') }}</span>
        <span>{{ t('audit.col.category') }}</span>
        <span>{{ t('audit.col.who') }}</span>
        <span>{{ t('audit.col.duration') }}</span>
        <span class="au-right">{{ t('audit.col.result') }}</span>
      </div>

      <div v-if="error" class="au-state au-error" role="alert">
        <span>{{ error }}</span><button type="button" @click="load()">{{ t('audit.retry') }}</button>
      </div>
      <!-- 加载中给骨架行：这一页要读三份记录，慢的时候整页空白
           让人以为坏了。翻页与换筛选同样走这里——不是只有首屏才需要有动静。 -->
      <div v-else-if="loading" class="au-skeletons" role="status" :aria-label="t('audit.loading')" data-testid="audit-skeleton">
        <p v-if="slow" class="au-load-note" data-testid="audit-slow" aria-live="polite">{{ t('audit.loading.slow') }}</p>
        <div v-for="n in 6" :key="n" class="au-row au-skeleton">
          <span></span>
          <span class="au-bar w-time"></span>
          <span class="au-bar w-what"></span>
          <span class="au-bar w-cat"></span>
          <span class="au-bar w-who"></span>
          <span class="au-bar w-dur"></span>
          <span class="au-bar w-res"></span>
        </div>
      </div>
      <div v-else-if="data?.entries.length === 0" class="au-state" data-testid="audit-empty">
        <FileIcon class="au-empty-icon" aria-hidden="true" />
        <p>{{ t('audit.empty') }}</p>
        <button type="button" data-testid="audit-empty-action" @click="emptyAction">{{ t('audit.empty.action') }}</button>
      </div>

      <template v-for="thread in data?.entries ?? []" v-else :key="thread.id">
        <component
          :is="thread.expandable ? 'button' : 'div'"
          class="au-row"
          :class="{ open: expanded.has(thread.id), plain: !thread.expandable, settled: ['done', 'completed', 'cancelled', 'closed', 'failed'].includes(thread.status ?? '') }"
          :type="thread.expandable ? 'button' : undefined"
          :aria-expanded="thread.expandable ? expanded.has(thread.id) : undefined"
          :data-testid="thread.expandable ? 'audit-thread' : 'audit-record'"
          :data-steps="thread.steps"
          @click="toggle(thread)"
        >
          <span class="au-caret">
            <ChevronIcon v-if="thread.expandable" :size="10" :dir="expanded.has(thread.id) ? 'down' : 'right'" />
          </span>
          <time :datetime="thread.at" :title="formatDate(thread.at)">{{ formatTime(thread.at) }}</time>
          <span class="au-what">{{ threadLabel(thread) }}</span>
          <span class="au-cat" :class="thread.category">{{ categoryLabel(thread.category) }}</span>
          <span class="au-source">{{ whoLabel(thread) }}</span>
          <span class="au-duration">{{ formatDuration(thread.durationMs) }}</span>
          <span class="au-right"><i class="au-result" :class="resultTone(thread.result)">{{ statusLabel(thread) }}</i></span>
        </component>

        <div v-if="expanded.has(thread.id)" class="au-steps" :data-testid="`audit-steps-${thread.id}`">
          <div v-if="stepsLoading.has(thread.id)" class="au-step-state">{{ t('audit.steps.loading') }}</div>
          <div v-else-if="stepsError[thread.id]" class="au-step-state err" role="alert">
            {{ stepsError[thread.id] }}
            <button type="button" @click="retrySteps(thread)">{{ t('audit.retry') }}</button>
          </div>
          <div v-else-if="(steps[thread.id] ?? []).length === 0" class="au-step-state">{{ t('audit.steps.empty') }}</div>
          <div v-for="step in steps[thread.id] ?? []" v-else :key="`${step.at}-${step.title ?? step.purpose ?? step.event}`" class="au-row au-step">
            <span></span>
            <time :datetime="step.at" :title="formatDate(step.at)">{{ formatTime(step.at) }}</time>
            <span class="au-what" :title="step.title">{{ stepLabel(step) }}</span>
            <span class="au-cat">{{ categoryLabel(step.category) }}</span>
            <span class="au-source">{{ whoLabel(step) }}</span>
            <span class="au-duration">{{ formatDuration(step.durationMs) }}</span>
            <span class="au-right"><i class="au-result" :class="resultTone(step.result)">{{ resultLabel(step.result) }}</i></span>
          </div>
        </div>
      </template>
    </section>

    <p class="au-privacy" data-testid="audit-privacy">{{ t('audit.privacy') }}</p>

    <footer v-if="(data?.total ?? 0) > pageSize" class="au-pager">
      <button type="button" :disabled="page === 0" @click="turn(-1)">{{ t('audit.page.prev') }}</button>
      <span>{{ t('audit.page.info', { page: page + 1, pages: totalPages }) }}</span>
      <button type="button" :disabled="page + 1 >= totalPages" @click="turn(1)">{{ t('audit.page.next') }}</button>
    </footer>
  </main>
</template>

<style scoped>
/* 审计页的布局与状态样式。
 */
.au-page { width: min(1180px, calc(100% - 40px)); margin: 0 auto; padding: 26px 0 60px; color: var(--ink); }
.au-head { display: flex; align-items: baseline; gap: 12px; flex: none; flex-wrap: wrap; }
.au-head h1 { margin: 0; font-size: 18px; font-weight: 600; }
.au-intro { min-width: 0; margin: 0; color: var(--ink-faint); font-size: 12.5px; }
.au-window { margin-left: auto; color: var(--ink-faint); font-size: 12.5px; font-variant-numeric: tabular-nums; }
.au-refresh, .au-filters button, .au-pager button, .au-error button, .au-state button, .au-step-state button {
  border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2);
  color: var(--ink-2); padding: 6px 12px; font: inherit; font-size: 12.5px; cursor: pointer;
}
button:hover:not(:disabled) { border-color: var(--azure); color: var(--azure); }
button:disabled { opacity: .45; cursor: default; }
.au-anomaly {
  display: flex; gap: 12px; align-items: flex-start; margin: 14px 0 0; padding: 12px 14px;
  border: 1px solid color-mix(in srgb, var(--gold) 45%, var(--line)); border-radius: 10px;
  background: var(--gold-wash); color: var(--gold-ink);
}
.au-anomaly-mark { display: grid; place-items: center; width: 22px; height: 22px; flex: none; border-radius: 50%; background: var(--gold-ink); color: var(--paper); font-weight: 700; }
.au-anomaly p { margin: 4px 0 0; font-size: 12.5px; line-height: 1.5; }
.au-filters { display: grid; grid-template-columns: minmax(220px, 1fr) 148px 132px 148px auto; gap: 8px; margin: 14px 0; }
/* 并进「安全」页：去掉自己的居中宽度，不留分类下拉（左栏已选） */
.au-page.embedded { width: auto; margin: 0; padding: 4px 0 0; }
.au-page.embedded .au-head { justify-content: flex-end; }
.au-page.embedded .au-filters { grid-template-columns: minmax(0, 1fr) 132px 148px auto; }
.au-filters input {
  min-width: 0; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2);
  color: var(--ink); padding: 7px 12px; font: inherit; font-size: 12.5px;
}
.au-filters input:focus { outline: 2px solid var(--azure-wash); border-color: var(--azure); }
.au-filters :deep(.ksel-btn) { font-size: 12.5px; }
.au-ledger { overflow: hidden; border: 1px solid var(--line); border-radius: 11px; background: var(--paper-2); }
.au-row {
  display: grid; grid-template-columns: 16px 62px minmax(0, 1fr) 84px 168px 92px 72px;
  align-items: center; gap: 11px; width: 100%; box-sizing: border-box;
  padding: 12px 16px; border: 0; border-top: 1px solid var(--line-2);
  background: none; color: inherit; font: inherit; text-align: left;
}
.au-ledger > :first-child { border-top: 0; }
button.au-row { cursor: pointer; transition: background 180ms ease, box-shadow 180ms ease; }
button:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.au-row.open { background: var(--azure-wash); box-shadow: inset 3px 0 var(--azure); }
.au-row.settled .au-what { color: var(--ink-2); font-weight: 400; }
.au-load-note { margin: 0; padding: 14px 16px; color: var(--ink-2); font-size: 12.5px; line-height: 1.6; text-wrap: pretty; }
.au-empty-icon { width: 32px; height: 32px; color: var(--ink-faint); }
.au-state p { text-wrap: pretty; }
.au-steps { animation: au-enter 180ms ease; }
@keyframes au-enter { from { opacity: 0; transform: translateY(-4px); } to { opacity: 1; transform: translateY(0); } }
@media (prefers-reduced-motion: reduce) { button.au-row { transition: none; } .au-steps { animation: none; } }
button.au-row:hover { background: var(--paper-3); border-color: var(--line-2); color: inherit; }
.au-row-head { min-height: 38px; padding-top: 9px; padding-bottom: 9px; color: var(--ink-faint); background: var(--paper-3); font-size: 11.5px; }
.au-caret { display: inline-flex; width: 16px; justify-content: center; color: var(--ink-faint); }
.au-row time { color: var(--ink-faint); font-size: 12px; font-variant-numeric: tabular-nums; }
.au-what { overflow: hidden; font-size: 13px; font-weight: 500; text-overflow: ellipsis; white-space: nowrap; }
.au-source, .au-duration { overflow: hidden; color: var(--ink-2); font-size: 12px; text-overflow: ellipsis; white-space: nowrap; }
/* 分类：四类各给一档色，但只上文字色不铺底——这一列是给人扫的，
   不是四块彩色标签。 */
.au-cat { overflow: hidden; font-size: 11.5px; color: var(--ink-faint); text-overflow: ellipsis; white-space: nowrap; }
.au-cat.crossMachine { color: var(--azure-ink); }
.au-cat.authorization { color: var(--gold-ink); }
.au-cat.action { color: var(--teal-ink); }
.au-cat.fromApp { color: var(--ink-2); }
.au-cat.release { color: var(--azure-ink); }
.au-duration { font-variant-numeric: tabular-nums; }
.au-right { text-align: right; }
.au-result { display: inline-flex; font-style: normal; font-size: 11.5px; color: var(--ink-2); }
.au-result.ok { color: var(--teal-ink); }
.au-result.error { color: var(--verm-ink); }
.au-result.denied { color: var(--gold-ink); }
/* 下层：底色比上层深一档、左边缩进，一眼看出它挂在上面那一行下面。 */
.au-steps { background: var(--paper); border-top: 1px solid var(--line-2); padding: 4px 0; }
.au-step { padding: 9px 16px 9px 44px; border-top: 0; }
.au-step .au-what { font-size: 12.5px; font-weight: 400; color: var(--ink-2); }
.au-step-state { padding: 12px 16px 12px 44px; color: var(--ink-faint); font-size: 12.5px; }
.au-step-state.err { color: var(--verm-ink); }
/* 加载骨架：读三份记录要一会儿，整页空白让人以为坏了。 */
.au-skeleton { pointer-events: none; }
.au-bar {
  height: 10px; border-radius: 999px; background: var(--line-2);
  background-image: linear-gradient(90deg, var(--line-2) 0%, var(--paper-3) 50%, var(--line-2) 100%);
  background-size: 200% 100%; animation: au-shimmer 1.25s linear infinite;
}
.au-bar.w-time { width: 38px; }
.au-bar.w-what { width: min(100%, 260px); }
.au-bar.w-cat { width: 52px; }
.au-bar.w-who { width: 96px; }
.au-bar.w-dur { width: 44px; }
.au-bar.w-res { width: 40px; justify-self: end; }
@keyframes au-shimmer { from { background-position: 200% 0; } to { background-position: -200% 0; } }
@media (prefers-reduced-motion: reduce) { .au-bar { animation: none; } }
.au-state { padding: 48px 18px; color: var(--ink-faint); text-align: center; }
.au-error { display: flex; justify-content: center; align-items: center; gap: 12px; color: var(--ink-2); flex-wrap: wrap; }
.au-privacy { margin: 12px 2px 0; color: var(--ink-faint); font-size: 12px; line-height: 1.6; }
.au-pager { display: flex; justify-content: center; align-items: center; gap: 14px; margin-top: 16px; color: var(--ink-faint); font-size: 12px; }

@media (max-width: 1100px) {
  .au-page.embedded .au-filters { grid-template-columns: 1fr 1fr; }
  .au-page.embedded .au-filters input { grid-column: 1 / -1; }
}
@media (max-width: 900px) {
  .au-filters { grid-template-columns: 1fr 1fr; }
  .au-filters input { grid-column: 1 / -1; }
  .au-row { grid-template-columns: 16px 54px minmax(0, 1fr) 78px 84px 64px; gap: 8px; }
  /* 这个宽度上「在哪、谁在做」让位给「做了什么」：它退到展开后看。分类留着——
     它是这一页现在的主线索，先丢它等于把分类改回没做。 */
  .au-row > :nth-child(5) { display: none; }
  .au-step { padding-left: 32px; }
}

@media (max-width: 700px) {
  .au-page { width: min(100% - 24px, 1180px); padding-top: 18px; }
  .au-head h1 { font-size: 17px; }
  .au-intro { flex-basis: 100%; }
  .au-window { margin-left: 0; }
  .au-row { grid-template-columns: 16px minmax(0, 1fr) 64px; }
  /* 第二格按位置藏：表头和骨架里它不是 time，漏掉会把「结果」挤到第二行。 */
  .au-row > :nth-child(2), .au-row > :nth-child(4), .au-row > :nth-child(6) { display: none; }
  .au-step { padding-left: 28px; }
}
</style>
