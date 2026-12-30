<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { KEmpty, KFailed, KTable, KTabs, KTag, toast, type KiteApp, type KTableColumn } from '../../../../packages/kite-app-ui/src'
import { errorCode, readTool, ToolError } from '../api'
import { t } from '../i18n'
import { formatBytes, formatTime, friendlyState } from '../format'
import { renderMarkdown } from '../markdown'
import { logBodyText, logKindText } from '../log'
import type { ActionFile, ActionFilesPage, ActionFolder, ActionLogPage, ActionSummary, DocSlice, RetroFacts } from '../types'

const props = defineProps<{ app: KiteApp; action: ActionSummary | null }>()
const emit = defineEmits<{ openSettings: [] }>()

const sub = ref<'retro' | 'files' | 'log'>('retro')
const facts = ref<RetroFacts | null>(null)
const factsState = ref<'idle' | 'loading' | 'ready' | 'failed'>('idle')
const factsCode = ref('')
const doc = ref<DocSlice | null>(null)
const docState = ref<'idle' | 'loading' | 'ready' | 'missing' | 'failed'>('idle')
const docLoadingMore = ref(false)
const filesPage = ref<ActionFilesPage | null>(null)
const filesState = ref<'idle' | 'loading' | 'ready' | 'failed'>('idle')
const filesDir = ref('')
const filesLoadingMore = ref(false)
const filesDenied = ref(false)
const filesMoreFailed = ref(false)
const logPage = ref<ActionLogPage | null>(null)
const logState = ref<'idle' | 'loading' | 'ready' | 'failed'>('idle')
const logDenied = ref(false)
const logEarlierMore = ref(false)
const logEarlierCursor = ref<number | null>(null)
const logEarlierLoading = ref(false)
const logTailFirstId = ref(0)
let token = 0
let filesSeq = 0

const actionId = computed(() => props.action?.actionId ?? '')
const subTabs = computed(() => [
  { key: 'retro', label: t('actionInsights.detail.retro') },
  { key: 'files', label: t('actionInsights.detail.files') },
  { key: 'log', label: t('actionInsights.detail.log') },
])

function reset() {
  facts.value = null
  factsState.value = 'idle'
  factsCode.value = ''
  doc.value = null
  docState.value = 'idle'
  docLoadingMore.value = false
  filesPage.value = null
  filesState.value = 'idle'
  filesDir.value = ''
  filesLoadingMore.value = false
  filesDenied.value = false
  filesMoreFailed.value = false
  filesSeq += 1
  logPage.value = null
  logState.value = 'idle'
  logDenied.value = false
  logEarlierMore.value = false
  logEarlierCursor.value = null
  logEarlierLoading.value = false
  logTailFirstId.value = 0
  sub.value = 'retro'
}

function moreFailedToast() {
  toast(t('actionInsights.err.more'), { tone: 'warn' })
}

function failureCode(error: unknown): string {
  return errorCode(error) || (error instanceof ToolError ? error.code : '')
}

async function loadFacts(mine: number) {
  const id = actionId.value
  if (!id) return
  factsState.value = 'loading'
  try {
    const result = await readTool<RetroFacts>(props.app, 'kite_get_action_retro_facts', { actionId: id })
    if (mine !== token) return
    facts.value = result
    factsState.value = 'ready'
  } catch (error) {
    if (mine !== token) return
    factsCode.value = failureCode(error)
    factsState.value = 'failed'
  }
}

async function loadDoc(mine: number, offset?: number, version?: number) {
  const id = actionId.value
  if (!id) return
  const continuation = offset !== undefined && doc.value !== null
  if (continuation) {
    if (docLoadingMore.value) return
    docLoadingMore.value = true
  } else if (!doc.value) {
    docState.value = 'loading'
  }
  try {
    const args: Record<string, unknown> = { actionId: id, path: '报告/复盘.md' }
    if (version !== undefined) args.version = version
    if (offset !== undefined) args.offset = offset
    const result = await readTool<DocSlice>(props.app, 'kite_read_action_doc', args)
    if (mine !== token) return
    if (doc.value && offset !== undefined) {
      doc.value = { ...result, text: `${doc.value.text ?? ''}${result.text ?? ''}`, offset: doc.value.offset }
    } else {
      doc.value = result
    }
    docState.value = 'ready'
  } catch (error) {
    if (mine !== token) return
    if (continuation) {
      moreFailedToast()
      return
    }
    if (failureCode(error) === 'doc_not_found') {
      docState.value = 'missing'
      return
    }
    docState.value = 'failed'
  } finally {
    if (mine === token) docLoadingMore.value = false
  }
}

function loadAction() {
  const mine = ++token
  reset()
  if (!props.action) return
  void loadFacts(mine)
  void loadDoc(mine)
}

function mergeByPath<T extends { path: string }>(left: T[] | undefined, right: T[] | undefined): T[] {
  const byPath = new Map<string, T>()
  for (const item of [...(left ?? []), ...(right ?? [])]) {
    if (!byPath.has(item.path)) byPath.set(item.path, item)
  }
  return [...byPath.values()]
}

async function loadFiles(mine: number, dir = '', after = '') {
  if (!props.action) return
  const req = ++filesSeq
  filesMoreFailed.value = false
  if (!after) {
    filesState.value = 'loading'
    filesLoadingMore.value = false
    filesDenied.value = false
  } else {
    filesLoadingMore.value = true
  }
  try {
    const result = await readTool<ActionFilesPage>(props.app, 'kite_list_action_files', { actionId: props.action.actionId, dir, limit: 50, ...(after ? { after } : {}) })
    if (mine !== token || req !== filesSeq) return
    if (after && filesPage.value) {
      filesPage.value = {
        ...filesPage.value,
        ...result,
        folders: mergeByPath(filesPage.value.folders, result.folders),
        files: mergeByPath(filesPage.value.files, result.files),
      }
    } else {
      filesPage.value = result
      filesDir.value = dir
    }
    filesDenied.value = false
    filesState.value = 'ready'
  } catch (error) {
    if (mine !== token || req !== filesSeq) return
    if (failureCode(error) === 'app_permission_required') {
      filesDenied.value = true
      filesState.value = 'ready'
    } else if (after) {
      filesMoreFailed.value = true
      moreFailedToast()
    } else {
      filesState.value = 'failed'
    }
  } finally {
    if (mine === token && req === filesSeq) filesLoadingMore.value = false
  }
}

async function loadLog(mine: number, after?: number) {
  if (!props.action) return
  const initial = after === undefined
  if (initial) {
    logState.value = 'loading'
    logDenied.value = false
  } else {
    if (logEarlierLoading.value) return
    logEarlierLoading.value = true
  }
  try {
    const args: Record<string, unknown> = { actionId: props.action.actionId, limit: 30 }
    if (after !== undefined) args.after = after
    const result = await readTool<ActionLogPage>(props.app, 'kite_list_action_log', args)
    if (mine !== token) return
    if (!initial && logPage.value) {
      const seen = new Set((logPage.value.items ?? []).map((item) => item.id))
      const merged = [...(logPage.value.items ?? []), ...(result.items ?? []).filter((item) => !seen.has(item.id))]
      merged.sort((a, b) => a.id - b.id)
      logPage.value = { ...logPage.value, ...result, items: merged }
      const next = result.nextAfter
      const matchTail = typeof next === 'number' && next > 0 && logTailFirstId.value > 0 && next < logTailFirstId.value - 1
      logEarlierMore.value = matchTail
      logEarlierCursor.value = matchTail ? next : null
    } else {
      logPage.value = result
      const items = result.items ?? []
      logTailFirstId.value = items.length ? items[0].id : 0
      logEarlierMore.value = !!result.earlier
      logEarlierCursor.value = null
      logDenied.value = false
    }
    logState.value = 'ready'
  } catch (error) {
    if (mine !== token) return
    if (initial) {
      if (failureCode(error) === 'app_permission_required') {
        logDenied.value = true
        logState.value = 'ready'
      } else {
        logState.value = 'failed'
      }
    } else if (failureCode(error) === 'app_permission_required') {
      logDenied.value = true
    } else {
      moreFailedToast()
    }
  } finally {
    if (mine === token) logEarlierLoading.value = false
  }
}

function pickSub(next: string) {
  sub.value = next as 'retro' | 'files' | 'log'
  if (!props.action) return
  const mine = token
  if (next === 'files' && filesState.value === 'idle') void loadFiles(mine, filesDir.value)
  if (next === 'log' && logState.value === 'idle') void loadLog(mine)
}

function retryTab() {
  if (!props.action) return
  const mine = token
  if (sub.value === 'files') void loadFiles(mine, filesDir.value)
  if (sub.value === 'log') void loadLog(mine)
}

function moreFiles() {
  if (!props.action || !filesPage.value?.nextAfter || filesLoadingMore.value) return
  void loadFiles(token, filesDir.value, filesPage.value.nextAfter)
}

function openFolder(folder: ActionFolder) {
  if (!props.action) return
  filesPage.value = null
  void loadFiles(token, folder.path)
}

function upFolder() {
  if (!props.action || !filesDir.value) return
  const parent = filesDir.value.split('/').slice(0, -1).join('/')
  filesPage.value = null
  void loadFiles(token, parent)
}

type FileRow = { key: string; kind: 'folder' | 'file'; name: string; path: string; bytes?: number; version?: number; updatedAt?: string; folder?: ActionFolder; file?: ActionFile }
const fileRows = computed<FileRow[]>(() => {
  const rows: FileRow[] = []
  for (const f of filesPage.value?.folders ?? []) rows.push({ key: `d:${f.path}`, kind: 'folder', name: f.name, path: f.path, bytes: f.bytes, folder: f })
  for (const f of filesPage.value?.files ?? []) rows.push({ key: `f:${f.path}`, kind: 'file', name: f.name || f.path.split('/').pop() || f.path, path: f.path, bytes: f.bytes ?? f.size, version: f.version, updatedAt: f.updatedAt, file: f })
  return rows
})
const fileColumns = computed<KTableColumn[]>(() => [
  { key: 'name', label: t('actionInsights.files.name') },
  { key: 'bytes', label: t('actionInsights.files.size'), align: 'right', nowrap: true },
  { key: 'updatedAt', label: t('actionInsights.files.updated'), align: 'right', nowrap: true },
])
function clickFileRow(row: FileRow) {
  if (!props.action) return
  if (row.kind === 'folder' && row.folder) {
    openFolder(row.folder)
    return
  }
  if (!row.file?.version) return
  void props.app.hostOpen('action.file', { actionId: props.action.actionId, path: row.file.path, version: row.file.version })
}

const logRows = computed(() => (logPage.value?.items ?? []).map((item) => ({ ...item })))
const logColumns = computed<KTableColumn[]>(() => [
  { key: 'at', label: t('actionInsights.log.time'), nowrap: true },
  { key: 'kind', label: t('actionInsights.log.kind'), nowrap: true },
  { key: 'body', label: t('actionInsights.log.body') },
])

const reworkTotal = computed(() => (facts.value?.lanes ?? []).reduce((sum, lane) => sum + (lane.reworkRounds ?? 0), 0))
const laneCount = computed(() => facts.value?.lanes?.length ?? facts.value?.laneCount ?? 0)
const ciTotals = computed(() => {
  const items = facts.value?.ci ?? []
  const readable = items.filter((item) => item.runs !== null && item.runs !== undefined)
  if (!readable.length) return null
  return { runs: readable.reduce((sum, item) => sum + (item.runs ?? 0), 0), failures: readable.reduce((sum, item) => sum + (item.failures ?? 0), 0) }
})
const toolFailureTotal = computed(() => (facts.value?.toolFailures ?? []).reduce((sum, item) => sum + (item.count ?? 1), 0))
const markdownHtml = computed(() => renderMarkdown(doc.value?.text ?? ''))
const factsPermission = computed(() => factsCode.value === 'app_permission_required')

function clickLoadEarlier() {
  if (!props.action || logEarlierLoading.value) return
  void loadLog(token, logEarlierCursor.value ?? 0)
}

watch(() => props.action?.actionId, () => { loadAction() }, { immediate: true })
</script>

<template>
  <section class="ai-detail" data-testid="ai-detail">
    <header class="ai-detail-head">
      <div class="ai-detail-title">
        <h2>{{ action?.title || action?.codename }}</h2>
        <KTag v-if="action" small>{{ friendlyState(action.state) }}</KTag>
      </div>
    </header>
    <KTabs :tabs="subTabs" :model-value="sub" @update:model-value="pickSub" />
    <div v-if="sub === 'retro'" class="ai-panel ai-panel-scroll" data-testid="ai-retro">
      <KEmpty v-if="factsPermission" :title="t('actionInsights.err.permission')">
        <template #actions><button type="button" class="k-link" @click="emit('openSettings')">{{ t('actionInsights.err.openSettings') }}</button></template>
      </KEmpty>
      <template v-else>
        <KFailed v-if="factsState === 'failed'" :message="factsCode === 'action_not_found' ? t('actionInsights.err.actionMissing') : t('actionInsights.retro.noFacts')" :retry-label="t('actionInsights.retry')" @retry="loadAction" />
        <div v-else-if="factsState === 'loading'" class="ai-loading">{{ t('actionInsights.loading') }}</div>
        <template v-else-if="facts">
          <div class="ai-fact-summary" data-testid="ai-fact-summary">
            <span>{{ t('actionInsights.retro.member', { n: facts.memberCount ?? 0 }) }}</span>
            <span>{{ t('actionInsights.retro.lane', { n: laneCount }) }}</span>
            <span>{{ t('actionInsights.retro.rework', { n: reworkTotal }) }}</span>
            <span v-if="ciTotals" data-testid="ai-ci-runs">{{ t('actionInsights.ci.runs', { runs: ciTotals.runs, failures: ciTotals.failures }) }}</span>
            <span v-if="toolFailureTotal">{{ t('actionInsights.retro.toolFailures', { n: toolFailureTotal }) }}</span>
          </div>
          <ul v-if="facts.ci?.length" class="ai-ci-list" data-testid="ai-ci-list">
            <li v-for="(ci, i) in facts.ci" :key="i">
              <span>{{ ci.repo || '' }}</span>
              <span v-if="ci.runs !== null && ci.runs !== undefined">{{ t('actionInsights.ci.runs', { runs: ci.runs, failures: ci.failures ?? 0 }) }}</span>
            </li>
          </ul>
          <div v-if="facts.lanes?.length" class="ai-lanes" data-testid="ai-lanes">
            <h3>{{ t('actionInsights.retro.lanes') }}</h3>
            <div v-for="lane in facts.lanes" :key="lane.laneKey" class="ai-lane-row">
              <b>{{ lane.laneKey }}</b>
              <span>{{ t('actionInsights.retro.rework', { n: lane.reworkRounds ?? 0 }) }}</span>
              <span v-if="lane.deliverables?.length"> · {{ t('actionInsights.retro.deliverables', { n: lane.deliverables.length }) }}</span>
            </div>
          </div>
        </template>
        <div class="ai-doc" data-testid="ai-retro-doc">
          <h3>{{ t('actionInsights.retro.doc') }}</h3>
          <div v-if="docState === 'loading'" class="ai-loading">{{ t('actionInsights.loading') }}</div>
          <KEmpty v-else-if="docState === 'missing'" :title="t('actionInsights.retro.emptyDoc')" data-testid="ai-doc-missing" />
          <KFailed v-else-if="docState === 'failed'" :message="t('actionInsights.err.generic')" :retry-label="t('actionInsights.retry')" @retry="loadAction" />
          <template v-else-if="docState === 'ready' && doc">
            <div class="ai-markdown" data-testid="ai-markdown" v-html="markdownHtml"></div>
            <button v-if="doc.truncated && doc.nextOffset !== undefined" type="button" class="k-link" data-testid="ai-doc-more" :disabled="docLoadingMore" :aria-busy="docLoadingMore" @click="loadDoc(token, doc.nextOffset, doc.version)">{{ t('actionInsights.retro.loadMore') }}</button>
          </template>
        </div>
      </template>
    </div>
    <div v-else-if="sub === 'files'" class="ai-panel" data-testid="ai-files">
      <KEmpty v-if="filesDenied" :title="t('actionInsights.err.permission')" data-testid="ai-files-permission">
        <template #actions><button type="button" class="k-link" @click="emit('openSettings')">{{ t('actionInsights.err.openSettings') }}</button></template>
      </KEmpty>
      <template v-else>
        <div v-if="filesDir" class="ai-files-bar">
          <button type="button" class="k-link" data-testid="ai-files-up" @click="upFolder">{{ t('actionInsights.files.up') }}</button>
        </div>
        <KFailed v-if="filesState === 'failed'" :message="t('actionInsights.err.generic')" :retry-label="t('actionInsights.retry')" @retry="retryTab" />
        <KTable
          v-else
          :columns="fileColumns" :rows="fileRows" :row-key="'key'" clickable
          :has-more="!!filesPage?.nextAfter && !filesMoreFailed" :loading="filesLoadingMore"
          data-testid="ai-files-table" @more="moreFiles" @row-click="clickFileRow"
        >
          <template #empty>{{ filesState === 'loading' ? t('actionInsights.loading') : t('actionInsights.files.empty') }}</template>
          <template #cell-name="{ row }">
            <span class="ai-file-name" :data-kind="row.kind">{{ row.name }}</span>
          </template>
          <template #cell-bytes="{ row }">{{ formatBytes(row.bytes) }}</template>
          <template #cell-updatedAt="{ row }">{{ formatTime(row.updatedAt) }}</template>
          <template v-if="filesPage?.nextAfter" #foot>
            <button type="button" class="k-link" data-testid="ai-files-more" :disabled="filesLoadingMore" @click="moreFiles">{{ t('actionInsights.list.more') }}</button>
          </template>
        </KTable>
      </template>
    </div>
    <div v-else class="ai-panel" data-testid="ai-log">
      <KEmpty v-if="logDenied" :title="t('actionInsights.err.permission')" data-testid="ai-log-permission">
        <template #actions><button type="button" class="k-link" @click="emit('openSettings')">{{ t('actionInsights.err.openSettings') }}</button></template>
      </KEmpty>
      <KFailed v-else-if="logState === 'failed'" :message="t('actionInsights.err.generic')" :retry-label="t('actionInsights.retry')" @retry="retryTab" />
      <KTable v-else :columns="logColumns" :rows="logRows" :row-key="'id'">
        <template #empty>{{ logState === 'loading' ? t('actionInsights.loading') : t('actionInsights.log.empty') }}</template>
        <template #cell-at="{ row }">{{ formatTime(row.at) }}</template>
        <template #cell-kind="{ row }">{{ logKindText(row.kind) }}</template>
        <template #cell-body="{ row }">{{ logBodyText(row.kind, row.body) }}</template>
        <template #foot>
          <button v-if="logEarlierMore" type="button" class="k-link" data-testid="ai-log-earlier" :disabled="logEarlierLoading" @click="clickLoadEarlier">{{ t('actionInsights.log.earlier') }}</button>
        </template>
      </KTable>
    </div>
  </section>
</template>

<style scoped>
.ai-detail { display: flex; flex-direction: column; flex: 1 1 auto; min-height: 0; overflow: hidden; }
.ai-detail-head { flex: none; padding: 12px 16px 6px; }
.ai-detail-title { display: flex; align-items: center; gap: 8px; min-width: 0; }
.ai-detail-title h2 { margin: 0; min-width: 0; overflow: hidden; font-size: 15px; font-weight: 600; text-overflow: ellipsis; white-space: nowrap; }
.ai-panel { display: flex; flex-direction: column; flex: 1 1 auto; min-height: 0; overflow: hidden; padding: 12px 16px 14px; }
.ai-panel-scroll { overflow-y: auto; }
.ai-loading { padding: 18px 0; color: var(--k-text-3); font-size: 13px; }
.ai-fact-summary { display: flex; flex-wrap: wrap; gap: 8px 14px; padding: 10px 12px; border: var(--k-bw) solid var(--k-line); border-radius: 10px; background: var(--k-surface-2); color: var(--k-text-2); font-size: 13px; font-variant-numeric: tabular-nums; }
.ai-ci-list { margin: 8px 0 0; padding: 0; list-style: none; color: var(--k-text-2); font-size: 12.5px; }
.ai-ci-list li { display: flex; flex-wrap: wrap; gap: 8px; padding: 3px 0; }
.ai-lanes { margin-top: 12px; }
.ai-lanes h3, .ai-doc h3 { margin: 12px 0 6px; font-size: 13px; font-weight: 600; color: var(--k-text-2); }
.ai-lane-row { display: flex; flex-wrap: wrap; gap: 8px; padding: 4px 0; border-bottom: var(--k-bw) solid var(--k-line-2); color: var(--k-text-2); font-size: 12.5px; }
.ai-lane-row b { color: var(--k-text); font-weight: 600; }
.ai-doc { margin-top: 4px; }
.ai-markdown { max-width: 78ch; color: var(--k-text); font-size: 13px; line-height: 1.7; overflow-wrap: anywhere; }
.ai-markdown :deep(h1), .ai-markdown :deep(h2), .ai-markdown :deep(h3), .ai-markdown :deep(h4) { margin: 14px 0 6px; font-size: 14px; }
.ai-markdown :deep(p) { margin: 8px 0; }
.ai-markdown :deep(pre), .ai-markdown :deep(code) { background: var(--k-surface-2); border-radius: 6px; }
.ai-markdown :deep(pre) { padding: 10px 12px; overflow-x: auto; }
.ai-markdown :deep(code) { padding: 1px 4px; }
.ai-markdown :deep(blockquote) { margin: 8px 0; padding: 4px 12px; border-left: 3px solid var(--k-line); color: var(--k-text-2); }
.ai-markdown :deep(table) { border-collapse: collapse; }
.ai-markdown :deep(th), .ai-markdown :deep(td) { padding: 4px 8px; border: var(--k-bw) solid var(--k-line); }
.ai-files-bar { flex: none; padding-bottom: 8px; }
.ai-file-name[data-kind='folder'] { font-weight: 600; }
.ai-file-name[data-kind='folder']::before { content: '▸ '; color: var(--k-text-3); }
</style>
