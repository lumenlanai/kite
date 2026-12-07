<script setup lang="ts">
// 带代号的行动的主区（牵线 J4）：大号代号作标题，状态与按钮在页头，下面分页 概览 / 文件 / 运行记录 / 对话。
// 「对话」就是原来的主对话 + 任务对话那一块，由外面通过插槽放进来；没人主持时页头如实说明，并给「继续」。
import { computed, inject, onBeforeUnmount, provide, ref, watch } from 'vue'
import { pageHeadNoticeKey } from './pageHeadNotice'
import { routeLocationKey, routerKey } from 'vue-router'
import WbTabs from '../WbTabs.vue'
import ConfirmDialog from '../ConfirmDialog.vue'
import ActionGoalDialog from './ActionGoalDialog.vue'
import ActionStartDialog from './ActionStartDialog.vue'
import ActionRenameDialog from './ActionRenameDialog.vue'
import EndActionDialog from './EndActionDialog.vue'
import ActionDependencyDialog from './ActionDependencyDialog.vue'
import ActionOverviewTab from './ActionOverviewTab.vue'
import ActionFilesTab from './ActionFilesTab.vue'
import ActionLogTab from './ActionLogTab.vue'
import ActionDevicesTab from './ActionDevicesTab.vue'
import ActionProjectTab from './ActionProjectTab.vue'
import { actionDocOpenerKey, actionFileFromQuery, actionFileLinkKey, actionFileRoute } from './actionDocOpener'
import { deleteDraft, getDependencies, getDossier, type ActionDependencies, type ActionState, type DossierView, type StartMode } from '../../api/actionDossier'
import { actionErrorText } from '../../util/actionCodenameError'
import { startFailureText } from '../../util/actionStartFailure'
import { waitingSummary } from '../../util/actionDependency'
import { actionSection, groupAlive, groupHasNoSession, groupLaunchClient, type WorkGroup } from '../../stores/agentWork'
import { launchedByText } from '../../util/launchSource'
import { useFleetStore } from '../../stores/fleet'
import { useRouteDialogsStore } from '../../stores/routeDialogs'
import { actionFilesHook } from '@lumenlanai/kite-web/hooks'
import type { DossierUsage } from '../../wire/events'
import { toast, toastSuccess } from '../../composables/useToast'
import { t, type MessageKey } from '../../i18n'

const props = defineProps<{ group: WorkGroup }>()
const emit = defineEmits<{ changed: []; started: [sessionId: string]; deleted: []; openSession: [sessionId: string]; 'update:tab': [string] }>()
const fleet = useFleetStore()
const routeDialogs = useRouteDialogsStore()

// 对话页头的「最近进展」传送到这里：标题与页签同一行。
const noticeHost = ref<HTMLElement | null>(null)
provide(pageHeadNoticeKey, noticeHost)

const tab = ref<'overview' | 'files' | 'log' | 'talk' | 'devices' | 'project'>('overview')
const dossier = ref<DossierView | null>(null)
const loading = ref(true)
const slowLoading = ref(false)
let slowTimer: ReturnType<typeof setTimeout> | undefined
const failed = ref(false)
const goalOpen = ref(false)
const renameOpen = ref(false)
const startMode = ref<StartMode | null>(null)
const deps = ref<ActionDependencies | null>(null)
const depsOpen = ref(false)
const deleting = ref(false)
const ending = ref(false)
const deleteBusy = ref(false)
let seq = 0

const taskId = computed(() => props.group.taskId ?? '')
const state = computed<ActionState>(() => {
  const s = props.group.recordStatus
  if (s === 'draft' || s === 'unhosted' || s === 'ended' || s === 'active') return s
  return actionSection(props.group) === 'history' ? 'ended' : 'active'
})
const codename = computed(() => props.group.codename || props.group.name)
// 应用替用户发起的：标题后一枚中性小标签；放不下就换到下一行，不压缩标题。
const launchedBy = computed(() => launchedByText(groupLaunchClient(props.group)))

async function load(quiet = false) {
  if (!taskId.value) return
  const mine = ++seq
  if (!quiet) loading.value = true
  clearTimeout(slowTimer)
  slowLoading.value = false
  if (!quiet && !dossier.value) slowTimer = setTimeout(() => { if (mine === seq && loading.value) slowLoading.value = true }, 1000)
  failed.value = false
  try {
    const d = await getDossier(taskId.value)
    if (mine === seq) dossier.value = d
    // 这条行动的主持 / 各路会话多半早已结束，不在已加载的会话列表里：按编号补取，对话分页与概览才有它们。
    void fleet.ensureSessions([d.action.mainSessionId, ...d.lanes.map((l) => l.sessionId)]).catch(() => {})
    // 先存下的行动要看它等的事有没有完成；读不到不挡页面（启动时服务端还会再查一遍）。
    if (mine === seq) await loadDeps(mine, d.action.state)
  } catch {
    if (mine === seq) failed.value = true
  } finally {
    if (mine === seq) { loading.value = false; clearTimeout(slowTimer) }
  }
}
async function loadDeps(mine: number, st: ActionState) {
  if (st !== 'draft') {
    deps.value = null
    return
  }
  try {
    const d = await getDependencies(taskId.value)
    if (mine === seq) deps.value = d
  } catch {
    if (mine === seq) deps.value = null
  }
}
// 换了一条行动：回到「概览」重新读；档案修订号或状态变了：静默重读。
// 进页默认落在「对话」（最常用）；还没有任何对话（如草稿）时对话分页是空的，落在「概览」。
// 例外：没有对话的进行中行动，对话分页里有「结束行动」，落在那里。
watch(taskId, () => { dossier.value = null; deps.value = null; tab.value = props.group.sessions.length || groupHasNoSession(props.group) ? 'talk' : 'overview'; void load() }, { immediate: true })
// 多源写法：按每一项各自比较，机群快照换了一份对象但修订号与状态没变时不重读。
watch([() => props.group.dossierRev, () => props.group.recordStatus, () => props.group.sessions.map(s => [s.id, s.running, s.blocked, s.endedAt, s.suspendedAt, s.startedAt].join(':')).join('|')], () => void load(true))
const refreshTimer = setInterval(() => { if (!document.hidden && tab.value === 'overview') void load(true) }, 30000)
onBeforeUnmount(() => { seq++; clearInterval(refreshTimer); clearTimeout(slowTimer) })

const startKind = computed<StartMode | null>(() => {
  switch (state.value) {
    case 'draft': return 'launch'
    case 'unhosted': return 'resume'
    case 'active': return 'handover'
    case 'ended': return 'reopen'
  }
  return null
})
const startLabel = computed(() => t(`actionCodename.${startKind.value === 'launch' ? 'start' : startKind.value === 'handover' ? 'handover' : 'resume'}` as MessageKey))
const startIcon = computed(() => (startKind.value === 'handover' ? 'swap' : 'resume'))
const headline = computed(() => (startKind.value === 'resume' || startKind.value === 'launch' ? 'primary' : ''))

// 上一次主会话没能启动：横幅改写成「在 <电脑> 上没能启动：<原因>」，重试时先避开那台电脑。
const startFailure = computed(() => (state.value === 'unhosted' ? dossier.value?.action.startFailure : undefined))
const startFailureLine = computed(() => (startFailure.value ? t('actionCodename.banner.startFailed', { line: startFailureText(startFailure.value), hint: t('actionCodename.banner.startFailedHint') }) : ''))

const bannerKey = computed<MessageKey | ''>(() => {
  if (state.value === 'draft') return 'actionCodename.banner.draft'
  if (state.value === 'unhosted') return 'actionCodename.banner.unhosted'
  if (state.value === 'ended') return 'actionCodename.banner.ended'
  return ''
})
// 先存下的行动在等什么：没满足的依赖让「启动」点不了，横幅里写明在等哪几项。
const unmetDeps = computed(() => (state.value === 'draft' ? (deps.value?.dependencies ?? []).filter((d) => !d.satisfied) : []))
const depCount = computed(() => (state.value === 'draft' ? (deps.value?.dependencies.length ?? 0) : 0))
const startBlocked = computed(() => unmetDeps.value.length > 0)
const draftBannerText = computed(() => {
  if (unmetDeps.value.length) return waitingSummary(unmetDeps.value)
  if (depCount.value) return t('actionCodename.dep.bannerReady')
  return t(bannerKey.value as MessageKey)
})
const hostedWhere = computed(() => {
  const m = props.group.main
  if (!m || state.value !== 'active') return ''
  return [fleet.machineLabel(m.machineId), m.agent].filter(Boolean).join(' · ')
})
// 进行中却一个对话都没有：状态字如实说「还没有对话」，和列表、轻量行动页头一致，别写「进行中」。
const stateText = computed(() => (state.value === 'active' && groupHasNoSession(props.group) ? t('actionNav.list.noSession') : t(`actionCodename.state.${state.value}` as MessageKey)))
// 一个对话都没有的进行中行动不呼吸（没有什么在跑），和列表里「还没有对话」的行保持一致。
const dotState = computed(() => (state.value === 'unhosted' ? 'waiting' : state.value === 'ended' || state.value === 'draft' ? 'off' : groupHasNoSession(props.group) ? 'idle' : 'running'))

// 档案用量：「文件」标签上的计数按用量换色（快满琥珀、满了朱红，字与宽度不变）；用量与「加大」在文件页签里左栏底部那一行。老服务端没有这个字段就一切照旧。
const usage = computed<DossierUsage | null>(() => dossier.value?.dossier ?? null)
const freeUpHook = actionFilesHook()?.FreeUp
const freeUpOpen = ref(false)
function onExpanded(u: DossierUsage) {
  if (dossier.value) dossier.value = { ...dossier.value, dossier: u }
  void load(true)
}
function onFreedUp() {
  freeUpOpen.value = false
  void load(true)
}
// 页面开着时用量从「还够 / 快满」变成「满了」：右上角浮层说一次（不进文档流），带「腾出空间」。
watch(() => usage.value?.state, (now, before) => {
  if (now !== 'full' || (before !== 'ok' && before !== 'near')) return
  toast(t('dossierUsage.toastFull', { codename: codename.value }), 4000, 'info', freeUpHook ? { label: t('dossierUsage.freeUp'), run: () => { freeUpOpen.value = true } } : undefined)
})
watch(taskId, () => { freeUpOpen.value = false })

// 按使用频率排：对话最常用，其次概览、文件、运行记录。
const tabs = computed(() => [
  { key: 'talk', label: t('actionCodename.tab.talk'), count: props.group.sessions.length || undefined },
  { key: 'overview', label: t('actionCodename.tab.overview') },
  { key: 'files', label: t('actionCodename.tab.files'), count: dossier.value?.docsTotal || undefined, ...(usage.value && usage.value.state !== 'ok' ? { tone: usage.value.state } : {}) },
  { key: 'log', label: t('actionCodename.tab.log') },
  { key: 'devices', label: t('devTab.tabName') },
  { key: 'project', label: t('projTab.tabName') },
])

const focusPath = ref('')
const focusVersion = ref(0)
function onTab(k: string) {
  tab.value = k as typeof tab.value
  focusPath.value = ''
  focusVersion.value = 0
}
// 对话里的弹框（如结束确认）带用户去看某份档案：切到「文件」并选中它；给了版本就停在那一版。
function openDoc(path: string, version = 0) {
  focusPath.value = path
  focusVersion.value = version
  tab.value = 'files'
}
provide(actionDocOpenerKey, openDoc)
// 报告与条件里点到档案文件的引用：同一条行动就切到文件页那一版，别的行动带用户过去、到了停在那一版。
const router = inject(routerKey, null)
const route = inject(routeLocationKey, null)
provide(actionFileLinkKey, (ref) => {
  if (ref.taskId === taskId.value) openDoc(ref.path, ref.version)
  else if (router) void router.push(actionFileRoute(ref))
})
// 从别处带着文件引用进来（地址上 task 是这条行动，另有 file / version）：打开文件页的那一版，再把这两项从地址上拿掉，
// 免得之后每次刷新都被拽回文件页。排在「换了行动就回到默认分页」那一步之后，才不会被它盖掉。
watch([taskId, () => route?.query.file, () => route?.query.version], () => {
  const want = route ? actionFileFromQuery(route.query, props.group.key) : null
  if (!want || !route) return
  openDoc(want.path, want.version)
  const { file: _f, version: _v, ...rest } = route.query
  void router?.replace({ path: route.path, query: rest })
}, { immediate: true })
function openSession(id: string) {
  tab.value = 'talk'
  emit('openSession', id)
}

async function onStarted(sessionId: string, asked: boolean) {
  startMode.value = null
  emit('changed')
  void load(true)
  if (asked) toast(t('actionCodename.startDialog.asked'), 6000)
  else toastSuccess(t('actionCodename.startDialog.started'))
  if (sessionId) {
    tab.value = 'talk'
    emit('started', sessionId)
  }
}

function onRenamed() {
  renameOpen.value = false
  emit('changed')
  void load(true)
}

async function confirmDelete() {
  deleteBusy.value = true
  try {
    await deleteDraft(taskId.value)
    deleting.value = false
    emit('changed')
    emit('deleted')
  } catch (e) {
    toast(actionErrorText(e), 5000, 'error')
    deleting.value = false
    emit('changed')
  } finally {
    deleteBusy.value = false
  }
}
const showGroupAlive = computed(() => groupAlive(props.group))
// 结束这条行动是行动级的操作，放在标题行；没有对话的行动在「对话」分页由零对话面板自带结束入口，不重复。
const endable = computed(() => !!taskId.value && (state.value === 'active' || state.value === 'unhosted') && !(tab.value === 'talk' && groupHasNoSession(props.group)))
function onEnded() {
  ending.value = false
  emit('changed')
}
defineExpose({ tab })
</script>

<template>
  <section class="wb-main acp" data-testid="action-codename-page" :data-state="state" :data-codename="codename">
    <header class="wb-main-head acp-head">
      <i class="acp-dot" :data-state="dotState" role="img" :aria-label="stateText"></i>
      <h2 class="acp-title" :title="group.brief || codename" data-testid="acp-title">{{ codename }}</h2>
      <button type="button" class="acp-rename" :title="t('actionCodename.rename.entryTitle')" :aria-label="t('actionCodename.rename.entryTitle')" data-testid="acp-rename" @click="renameOpen = true">
        <i class="wb-ico" style="--src: url(/icons/wb/edit.svg)" aria-hidden="true"></i>
      </button>
      <span v-if="launchedBy" class="wb-tag acp-launch" data-testid="acp-launch-source">{{ launchedBy }}</span>
      <span class="wb-tag acp-state" :class="{ warn: state === 'unhosted', az: state === 'active' }" data-testid="acp-state">{{ stateText }}</span>
      <WbTabs :items="tabs" :model-value="tab" @update:model-value="onTab" />
      <span ref="noticeHost" class="acp-notice" data-testid="acp-notice"></span>
      <span class="r">
        <button type="button" class="wb-btn acp-btn" data-testid="acp-goal" @click="goalOpen = true">
          <i class="wb-ico" style="--src: url(/icons/wb/target.svg)" aria-hidden="true"></i>{{ t('actionCodename.viewGoal') }}
        </button>
        <button v-if="state === 'draft'" type="button" class="wb-btn acp-btn" data-testid="acp-delete" :disabled="!dossier" @click="deleting = true">
          <i class="wb-ico" style="--src: url(/icons/wb/trash.svg)" aria-hidden="true"></i>{{ t('actionCodename.deleteDraft') }}
        </button>
        <button v-if="endable" type="button" class="wb-btn acp-btn" data-testid="acp-end" @click="ending = true">{{ t('tasks.end.entry') }}</button>
        <button
          v-if="startKind && state !== 'unhosted'"
          type="button"
          class="wb-btn acp-btn"
          :class="headline"
          data-testid="acp-start"
          :disabled="!dossier || startBlocked"
          :title="startBlocked ? t('actionCodename.dep.startBlocked') : undefined"
          :aria-describedby="startBlocked ? 'acp-banner-text' : undefined"
          @click="startMode = startKind"
        >
          <i class="wb-ico" :style="`--src: url(/icons/wb/${startIcon}.svg)`" aria-hidden="true"></i>{{ startLabel }}
        </button>
      </span>
    </header>

    <div v-if="bannerKey" class="acp-banner" :class="[state, { waiting: startBlocked }]" data-testid="acp-banner" role="status">
      <span id="acp-banner-text" class="acp-banner-t" data-testid="acp-banner-text">{{ state === 'draft' ? draftBannerText : startFailureLine || t(bannerKey) }}</span>
      <button v-if="state === 'unhosted'" type="button" class="wb-btn primary" data-testid="acp-resume" @click="startMode = 'resume'">{{ startFailure ? t('actionCodename.banner.startFailedAction') : t('actionCodename.banner.unhostedAction') }}</button>
      <button v-if="state === 'draft'" type="button" class="wb-btn acp-dep" data-testid="acp-deps" :disabled="!dossier" @click="depsOpen = true">
        {{ depCount ? t('actionCodename.dep.entryCount', { n: depCount }) : t('actionCodename.dep.entry') }}
      </button>
    </div>
    <!-- 对话分页里每个对话的页头已写明电脑与智能体，这一行只在其它分页出现。 -->
    <div v-else-if="hostedWhere && tab !== 'talk'" class="acp-where" data-testid="acp-where">{{ t('actionCodename.banner.hostedBy', { where: hostedWhere }) }}</div>

    <div class="acp-body" :class="{ flush: tab === 'talk', stage: tab === 'overview' }" :key="tab">
      <template v-if="tab === 'talk'">
        <slot name="talk" :alive="showGroupAlive"></slot>
      </template>
      <ActionDevicesTab v-else-if="tab === 'devices'" :task-id="taskId" />
      <div v-else-if="loading && !dossier" data-testid="acp-loading" aria-busy="true">
        <div class="acp-skeleton"></div><div class="acp-skeleton short"></div>
        <p v-if="slowLoading" class="acp-faint" role="status">{{ t('actionCodename.loading') }}</p>
      </div>
      <p v-else-if="failed && !dossier" class="acp-faint" data-testid="acp-failed">{{ t('actionCodename.loadFailed') }} <button type="button" class="acp-link" @click="load()">{{ t('actionCodename.retry') }}</button></p>
      <template v-else-if="dossier">
        <ActionOverviewTab v-if="tab === 'overview'" :dossier="dossier" :group="group" @open-session="openSession" @open-goal="goalOpen = true" @open-doc="openDoc" @open-decisions="routeDialogs.open('waiting', { task: taskId })" @changed="load(true)" />
        <ActionFilesTab v-else-if="tab === 'files'" :task-id="taskId" :total="dossier.docsTotal" :stamp="dossier.docsStamp" :revision="dossier.action.dossierRevision" :focus-path="focusPath" :focus-version="focusVersion" :usage="usage" @free-up="freeUpOpen = true" @expanded="onExpanded" />
        <ActionProjectTab v-else-if="tab === 'project'" :bindings="dossier.bindingView?.governance.binding.projects ?? []" :hints="dossier.bindingView?.governance.repoLinkHints ?? []" :hosted="state === 'active'" />
        <ActionLogTab v-else :entries="dossier.log" />
      </template>
    </div>

    <component :is="freeUpHook" v-if="freeUpHook && freeUpOpen" :task-id="taskId" :codename="codename" :usage="usage ?? undefined" @close="freeUpOpen = false" @done="onFreedUp" />
    <ActionRenameDialog
      v-if="renameOpen"
      :task-id="taskId"
      :current="codename"
      has-codename
      :revision="dossier?.action.dossierRevision ?? group.dossierRev"
      @close="renameOpen = false"
      @renamed="onRenamed"
    />
    <ActionDependencyDialog v-if="depsOpen && dossier" :task-id="taskId" :items="deps?.dependencies ?? []" @close="depsOpen = false" @changed="load(true)" />
    <EndActionDialog v-if="ending && taskId" :task-id="taskId" :dossier-revision="group.dossierRev" @close="ending = false" @ended="onEnded" />
    <ActionGoalDialog v-if="goalOpen && dossier" :dossier="dossier" @close="goalOpen = false" @changed="emit('changed'); load(true)" />
    <ActionStartDialog v-if="startMode && dossier" :action="dossier.action" :mode="startMode" :avoid-machine-id="startFailure?.machineId" @close="startMode = null" @started="onStarted" />
    <ConfirmDialog
      :open="deleting"
      :title="t('actionCodename.deleteDraftTitle')"
      :message="t('actionCodename.deleteDraftBody', { name: codename })"
      :confirm-label="t('actionCodename.deleteDraftConfirm')"
      :cancel-label="t('actionCodename.cancel')"
      danger
      :busy="deleteBusy"
      @confirm="confirmDelete"
      @cancel="deleting = false"
    />
  </section>
</template>

<style scoped>
.acp { height: 100%; width: 100%; min-width: 0; }
.acp-head { flex-wrap: wrap; row-gap: 8px; }
.acp-launch { flex: none; max-width: 100%; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.acp-head .r { flex-wrap: wrap; }
.acp-title { min-width: 0; max-width: 18ch; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 20px !important; font-weight: 700 !important; letter-spacing: .01em; }
.acp-dot { position: relative; flex: none; box-sizing: border-box; width: 9px; height: 9px; border-radius: 50%; background: var(--teal); }
.acp-dot[data-state='running'] { animation: wb-breathe 1.6s ease-in-out infinite; }
.acp-dot[data-state='waiting'] { background: var(--gold); }
.acp-dot[data-state='waiting']::after { content: ''; position: absolute; inset: -3px; border: 1px solid var(--gold); border-radius: 50%; animation: wb-ring 2.6s ease-out infinite; }
.acp-dot[data-state='off'] { border: 1.5px solid var(--ink-faint); background: none; }
.acp-dot[data-state='idle'] { background: var(--ink-faint); }
.acp-notice { flex: 1 1 14em; min-width: 8em; display: flex; overflow: hidden; }
.acp-notice:empty { display: none; }
.acp-rename { flex: none; display: inline-grid; place-items: center; width: 26px; height: 26px; padding: 0; border: 0; border-radius: 7px; background: none; color: var(--ink-faint); cursor: pointer; transition: background .15s, color .15s; }
.acp-rename:hover { background: var(--paper-3); color: var(--azure); }
.acp-rename:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.acp-rename .wb-ico { width: 14px; height: 14px; }
.acp-btn { display: inline-flex; align-items: center; gap: 6px; }
.acp-btn .wb-ico { width: 13px; height: 13px; }
.acp-btn:disabled, .acp-btn.primary:disabled { background: var(--paper-3); border-color: var(--line); color: var(--ink-faint); cursor: default; opacity: 1; }
.acp-banner { display: flex; align-items: center; gap: 14px; flex: none; padding: 10px 16px; border-bottom: 1px solid var(--line-2); background: var(--paper-3); color: var(--ink-2); font-size: 13px; }
.acp-banner.unhosted { background: var(--gold-wash); color: var(--gold-ink); }
.acp-banner.waiting { background: var(--gold-wash); color: var(--ink); }
.acp-dep { flex: none; }
.acp-banner > .wb-btn { flex: none; white-space: nowrap; }
.acp-banner-t { flex: 1 1 auto; min-width: 0; line-height: 1.65; text-wrap: pretty; line-break: strict; }
.acp-where { flex: none; padding: 6px 16px; border-bottom: 1px solid var(--line-2); color: var(--ink-faint); font-size: 12px; }
.acp-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 16px; animation: wb-rise .2s cubic-bezier(.22, 1, .36, 1) both; }
.acp-body.flush { display: flex; flex-direction: column; padding: 0; overflow: hidden; animation: none; }
/* 概览场景：左右不留内边距（场景自己居中、两侧露出墙色），并给滚动条留出稳定的槽位，出现与否都不改变内容宽度。 */
.acp-body.stage { padding-inline: 0; scrollbar-gutter: stable; }
.acp-faint { margin: 0; color: var(--ink-faint); font-size: 13px; }
.acp-skeleton { height: 120px; margin-bottom: 16px; border-radius: 10px; background: var(--paper-3); }
.acp-skeleton.short { height: 28px; width: 55%; }
.acp-link { border: 0; background: none; color: var(--azure); font: inherit; cursor: pointer; }
@media (prefers-reduced-motion: reduce) { .acp-dot, .acp-dot[data-state='waiting']::after, .acp-body { animation: none; } }
</style>
