<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { KEmpty, KMain, KMainHead, KShell, KTabs, KToast, toast, type KiteApp } from '../../../packages/kite-app-ui/src'
import { errorCode, readTool } from './api'
import { setLocale, t } from './i18n'
import ActionListPane from './components/ActionListPane.vue'
import DispatchView from './components/DispatchView.vue'
import RetroView from './components/RetroView.vue'
import RulesView from './components/RulesView.vue'
import UsageView from './components/UsageView.vue'
import type { ActionListPage, ActionSummary } from './types'

const props = defineProps<{ app: KiteApp }>()

type Page = 'retro' | 'usage' | 'dispatch' | 'rules'
const PATHS: Record<Page, string> = { retro: '/', usage: '/usage', dispatch: '/dispatch', rules: '/rules' }
const wanted = ref<Page | ''>('')
/** 宿主说得出名字的才显示：别处已经提供的页，这里不重复。 */
const hostPages = ref<string[]>([])
const usageMounted = ref(false)
/** 派活分档与守则同时只有一页在。 */
const manageView = ref<{ load: () => Promise<void> }>()
const state = ref<'ended' | 'open'>('ended')
const actions = ref<ActionSummary[]>([])
const selectedId = ref('')
const after = ref('')
const loading = ref(false)
const loadingMore = ref(false)
const failed = ref(false)
const permissionDenied = ref(false)
const usageRefresh = ref(0)
let listSeq = 0

const topTabs = computed(() => [
  { key: 'retro', label: t('actionInsights.tab.retro') },
  { key: 'usage', label: t('actionInsights.tab.usage') },
  ...(['dispatch', 'rules'] as const).filter((key) => hostPages.value.includes(key)).map((key) => ({ key, label: t(`actionInsights.tab.${key}`) })),
])
const topTab = computed(() => (wanted.value && !topTabs.value.some((tab) => tab.key === wanted.value) ? 'retro' : wanted.value))
/** 复盘与用量带左侧行动列表；另外两页占满整个主区。 */
const withList = computed(() => topTab.value === 'retro' || topTab.value === 'usage')
const selectedAction = computed(() => actions.value.find((action) => action.actionId === selectedId.value) ?? null)

async function loadList(reset: boolean) {
  if (!reset && (loading.value || loadingMore.value || !after.value)) return
  const mine = ++listSeq
  if (reset) {
    loading.value = true
    failed.value = false
    permissionDenied.value = false
  } else {
    loadingMore.value = true
  }
  try {
    const args: Record<string, unknown> = { state: state.value, limit: 20 }
    if (!reset && after.value) args.after = after.value
    const page = await readTool<ActionListPage>(props.app, 'kite_list_action_insights', args)
    if (mine !== listSeq) return
    const next = page.actions ?? []
    if (reset) {
      actions.value = next
      selectedId.value = ''
    } else {
      const seen = new Set(actions.value.map((action) => action.actionId))
      actions.value = [...actions.value, ...next.filter((action) => !seen.has(action.actionId))]
    }
    after.value = page.nextAfter ?? ''
  } catch (error) {
    if (mine !== listSeq) return
    if (errorCode(error) === 'app_permission_required') permissionDenied.value = true
    else if (reset) failed.value = true
    else toast(t('actionInsights.err.more'), { tone: 'warn' })
  } finally {
    if (mine === listSeq) {
      loading.value = false
      loadingMore.value = false
    }
  }
}

function changeState(next: 'ended' | 'open') {
  if (state.value === next) return
  state.value = next
  after.value = ''
  actions.value = []
  selectedId.value = ''
  void loadList(true)
}

function pickTopTab(next: string) {
  wanted.value = next as Page
  void props.app.navigate({ path: PATHS[next as Page] }).catch(() => { /* 地址没换成，页签照常切 */ })
}
function takeRoute(path: string) {
  wanted.value = (Object.keys(PATHS) as Page[]).find((key) => PATHS[key] === path) ?? 'retro'
}
// 切到哪一页才取哪一页。
let listAsked = false
watch(topTab, (tab) => {
  if (tab === 'usage') usageMounted.value = true
  if (!withList.value || listAsked) return
  listAsked = true
  void loadList(true)
})

function pickAction(action: ActionSummary) {
  selectedId.value = action.actionId
}

async function openSettings() {
  try {
    const outcome = await props.app.hostOpen('app.permissions', {}) as { changed?: boolean } | undefined
    if (outcome?.changed) {
      await manageView.value?.load()
      if (listAsked) await loadList(true)
      usageRefresh.value += 1
    }
  } catch {
    // Keep the current view when the host cannot open settings.
  }
}

const headTitle = computed(() => t('actionInsights.title'))

function takeContext() {
  setLocale(props.app.locale)
  hostPages.value = props.app.hostContext.pages ?? []
}
setLocale(props.app.locale)
onBeforeUnmount(props.app.onHostContext(takeContext))
onBeforeUnmount(props.app.onRoute((route) => { if (wanted.value) takeRoute(route.path) }))
void props.app.ready.catch(() => undefined).then(() => {
  takeContext()
  takeRoute(props.app.route.path)
})
</script>

<template>
  <div class="ai-root" :class="{ 'is-wide': !withList }" data-testid="action-insights">
    <KShell>
      <ActionListPane
        v-show="withList"
        :actions="actions" :selected-id="selectedId" :state="state" :loading="loading"
        :loading-more="loadingMore" :has-more="!!after" :failed="failed" :denied="permissionDenied"
        @select="pickAction" @state="changeState" @more="loadList(false)" @retry="loadList(true)"
      />
      <KMain>
        <KMainHead :title="headTitle">
          <template #actions>
            <KTabs :tabs="topTabs" :model-value="topTab" @update:model-value="pickTopTab" />
          </template>
        </KMainHead>
        <div v-show="topTab === 'retro'" class="ai-tab-pane" data-testid="ai-retro-tab">
          <KEmpty v-if="permissionDenied" :title="t('actionInsights.err.permission')" data-testid="ai-permission">
            <template #actions>
              <button type="button" class="k-link" data-testid="ai-open-settings" @click="openSettings">{{ t('actionInsights.err.openSettings') }}</button>
            </template>
          </KEmpty>
          <RetroView v-else-if="selectedAction" :app="app" :action="selectedAction" @open-settings="openSettings" />
          <KEmpty v-else :title="t('actionInsights.detail.pick')" />
        </div>
        <UsageView v-if="usageMounted" v-show="topTab === 'usage'" :app="app" :refresh-key="usageRefresh" @open-settings="openSettings" />
        <DispatchView v-if="topTab === 'dispatch'" ref="manageView" :app="app" @open-settings="openSettings" />
        <RulesView v-if="topTab === 'rules'" ref="manageView" :app="app" @open-settings="openSettings" />
      </KMain>
    </KShell>
    <KToast />
  </div>
</template>

<style scoped>
.ai-root { height: 100vh; height: 100dvh; min-height: 0; overflow: hidden; background: var(--k-bg); }
.is-wide :deep(.k-shell) { grid-template-columns: minmax(0, 1fr); grid-template-rows: minmax(0, 1fr); }
.ai-root :deep(.k-main-head .k-tabs) { overflow-x: auto; scrollbar-width: none; }
.ai-root :deep(.k-main-head .k-tab) { flex: none; margin-bottom: 0; }
.ai-root :deep(.k-main-head h2) { flex: none; }
.ai-root :deep(.k-main-actions) { min-width: 0; }
.ai-tab-pane { display: flex; flex-direction: column; flex: 1 1 auto; min-height: 0; overflow: hidden; }
.k-link { min-height: 28px; padding: 2px 6px; border: 0; background: none; color: var(--k-accent); font: inherit; font-size: 13px; cursor: pointer; }
.k-link:disabled { opacity: .5; cursor: default; }
</style>
