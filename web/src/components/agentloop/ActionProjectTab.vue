<script setup lang="ts">
// 行动页「项目」页签：这场行动关联的项目走到哪了。
// 数据只读：当前里程碑、判据、计划来自项目管理应用，验收结论来自验收应用，由服务端代读。
// 读不到就如实说「暂时读不到项目进度」，绝不把读不到画成 0%。
import { computed, inject, onBeforeUnmount, ref, watch } from 'vue'
import { routerKey } from 'vue-router'
import ActionBindProjectDialog from './ActionBindProjectDialog.vue'
import type { PlanItem, ProjectAcceptance, ProjectMilestone, ProjectsState } from '../../api/projectTypes'
import type { BindingProject, FlickerLink, RepoLinkHint } from '../../api/actionDossier'
import { projectsHook } from '@lumenlanai/kite-web/hooks'
import { ecoProductUrl } from '../../api/config'
import { msVersion } from '../../util/milestoneTree'
import { locale, t, type MessageKey } from '../../i18n'
import { registeredAppName, type AppNameForm } from '../../i18n/ecoApps'

const props = withDefaults(defineProps<{ bindings: BindingProject[]; hosted: boolean; hints?: RepoLinkHint[] }>(), { hints: () => [] })

// 应用名取自已登记的应用数据；英文按模板里 {product} 所处的位置传写法（定语 / 句中 / 句首）。
const appName = (code: 'robin' | 'flicker', form: AppNameForm) => registeredAppName(code, locale.value, form)

type Read = 'ok' | 'unreadable' | 'denied' | 'not_connected'
interface Block {
  id: string
  name: string
  loading: boolean
  read: Read
  milestone?: ProjectMilestone
  planRead: 'ok' | 'unreadable'
  plan: PlanItem[]
  acceptance?: ProjectAcceptance
  basis?: BindingProject['basis']
  /** 依据里的里程碑名（读得到才有）。 */
  basisMilestone?: string
}

const blocks = ref<Block[]>([])
const bindOpen = ref(false)
let seq = 0

const readOf = (s: ProjectsState): Read => (s === 'connected' ? 'ok' : s === 'denied' ? 'denied' : s === 'not_connected' ? 'not_connected' : 'unreadable')

// 绑定里写了里程碑就看其中进行中的那一段；没写（整个项目都跟）就看项目里进行中的那一段。
function pickMilestone(all: ProjectMilestone[], bound: string[]): ProjectMilestone | undefined {
  const pool = bound.length ? bound.map((id) => all.find((m) => m.id === id)).filter((m): m is ProjectMilestone => !!m) : all
  return pool.find((m) => m.status === 'active') ?? pool.find((m) => m.status === 'planned') ?? pool[pool.length - 1]
}

async function load() {
  const mine = ++seq
  const bound = props.bindings
  if (!bound.length) { blocks.value = []; return }
  blocks.value = bound.map((b) => ({ id: b.robinProjectId, name: '', loading: true, read: 'ok', planRead: 'ok', plan: [], basis: b.basis }))
  const names = await projectsHook().list().then((r) => new Map(r.projects.map((p) => [p.id, p.name]))).catch(() => new Map<string, string>())
  if (mine !== seq) return
  await Promise.all(bound.map(async (b, i) => {
    const id = b.robinProjectId
    const block: Block = { id, name: names.get(id) ?? '', loading: false, read: 'ok', planRead: 'ok', plan: [], basis: b.basis }
    try {
      const ms = await projectsHook().milestones(id)
      block.read = readOf(ms.state)
      if (ms.state === 'connected') {
        block.milestone = pickMilestone(ms.milestones, b.milestoneIds)
        const basisMs = b.basis?.milestoneId ? ms.milestones.find((m) => m.id === b.basis?.milestoneId) : undefined
        if (basisMs) block.basisMilestone = milestoneTitle(basisMs)
        const [plan, acc] = await Promise.all([
          block.milestone ? projectsHook().plan(id, block.milestone.id).catch(() => null) : Promise.resolve(null),
          block.milestone ? projectsHook().acceptance(id, block.milestone.id).catch(() => null) : Promise.resolve(null),
        ])
        if (plan) { block.plan = plan.items; block.planRead = plan.state === 'connected' ? 'ok' : 'unreadable' } else if (block.milestone) block.planRead = 'unreadable'
        block.acceptance = acc ?? undefined
      }
    } catch {
      block.read = 'unreadable'
    }
    if (mine !== seq) return
    blocks.value = blocks.value.map((x, j) => (j === i ? block : x))
  }))
}
watch(() => props.bindings.map((b) => `${b.robinProjectId}:${b.milestoneIds.join('+')}:${b.basis?.kind ?? ''}:${b.basis?.milestoneId ?? ''}:${b.basis?.path ?? ''}`).join(','), () => void load(), { immediate: true })
onBeforeUnmount(() => { seq++ })

const readText = (r: Read) =>
  r === 'denied' ? t('projects.progress.denied', { product: appName('robin', 'name') })
    : r === 'not_connected' ? t('projects.notConnected.title', { product: appName('robin', 'start') })
      : t('projTab.unreadable')

// 关联依据一句话：手动 / 绑定了它的哪个里程碑（哪一路派出时发现） / 哪一路在哪个目录里工作、那是哪个仓库。
// 旧数据没有依据，按手动关联；依据字段缺信息时退回不带细节的说法，不编造。
function basisText(b: Block): string {
  const x = b.basis
  if (!x || x.kind === 'manual') return t('projTab.basis.manual')
  if (x.kind === 'workspace') {
    return x.path && x.repo
      ? t('projTab.basis.workspace', { lane: x.laneKey ?? '', dir: x.path, repo: x.repo })
      : t('projTab.basis.workspaceBare')
  }
  return b.basisMilestone
    ? t('projTab.basis.milestone', { lane: x.laneKey ?? '', milestone: b.basisMilestone })
    : t('projTab.basis.milestoneBare')
}

// 每个里程碑在验收应用里的关联：服务端自己写、这里只读。linked 才有「去验收应用」的链接；其余各说一句为什么还没关联，
// 认不得的新状态按「暂时没关联」说，不露码。没试过的里程碑（还没有这一项）不画。
const flickerHref = ecoProductUrl('flicker')
const flickerRows = (id: string): FlickerLink[] => props.bindings.find((x) => x.robinProjectId === id)?.flickerLinks ?? []
const FLICKER_STATE_KEYS: Record<string, MessageKey> = {
  not_connected: 'action.project.flicker.notConnected',
  unavailable: 'action.project.flicker.unavailable',
  project_missing: 'action.project.flicker.projectMissing',
  version_unnamed: 'action.project.flicker.versionUnnamed',
}
function flickerText(l: FlickerLink): string {
  if (l.state === 'linked') return t('action.project.flicker.linked', { version: l.version ?? '' })
  return t(FLICKER_STATE_KEYS[l.state] ?? 'action.project.flicker.unavailable')
}

// 还没连上验收应用：有一行 not_connected 就在那块下面给一个连接按钮（整块只一个）；点成功后服务端补关联，页面按修订号自己刷新。
const connectPhase = ref<'' | 'busy' | 'done' | 'failed'>('')
const needsConnect = (id: string) => flickerRows(id).some((l) => l.state === 'not_connected')
async function connectFlicker() {
  connectPhase.value = 'busy'
  try {
    connectPhase.value = (await projectsHook().reconnect('flicker')).state === 'connected' ? 'done' : 'failed'
  } catch {
    connectPhase.value = 'failed'
  }
}

// 仓库对应多个项目管理应用项目、服务端没替用户挑：候选里没有一个已绑定时在页签顶部说一句，名字最多列三个。
const hintRows = computed(() => props.hints.filter((h) => !h.candidates.some((c) => props.bindings.some((b) => b.robinProjectId === c.robinProjectId))))
function hintText(h: RepoLinkHint): string {
  const names = h.candidates.slice(0, 3).map((c) => c.name || c.robinProjectId)
  const list = names.join(t('action.project.repoNamesSep'))
  return t('action.project.repoHint', { repo: h.repo, count: h.candidates.length, names: h.candidates.length > 3 ? t('action.project.repoNamesMore', { names: list }) : list })
}

const pct = (n: number, total: number) => (total > 0 ? Math.min(100, Math.round((n / total) * 100)) : 0)
const milestoneTitle = (m: ProjectMilestone) => {
  const v = msVersion(m)
  const rest = m.name.slice(m.name.indexOf(v) + v.length).replace(/^\s*[·•]\s*/, '').trim()
  return rest ? `${v} ${rest}` : m.name
}
const planStats = (b: Block) => ({
  total: b.plan.length,
  done: b.plan.filter((p) => p.status === 'done').length,
  active: b.plan.filter((p) => p.status === 'in_progress').length,
})

// 验收：沿用项目页的说法——读不到 / 还没有验收单 / 这一版不在验收中 / 还没有验收项 / 有结论；跟着上面那个里程碑走。
function acceptanceText(a: ProjectAcceptance): string {
  const code = a.app === 'robin' ? 'robin' : 'flicker'
  if (a.state === 'denied') return t('projects.qa.denied.title', { product: appName(code, 'name') })
  if (a.state === 'not_connected') return t('projects.qa.notConnected.title', { product: appName(code, 'start') })
  if (a.state === 'not_found') return t('projects.qa.notFound.title', { product: appName(code, 'inline') })
  if (a.state !== 'connected' || a.phase === 'unreadable') return t('projects.qa.unavailable.title')
  if (a.phase === 'unlinked') return t('projects.qa.unlinked.title', { product: appName(code, 'inline') })
  if (a.phase === 'version_missing') return t('projects.qa.versionMissing.title')
  if (a.phase === 'not_in_acceptance') return t('projects.qa.notInAcceptance.title')
  if (a.phase === 'no_criteria') return t('projects.qa.noCriteria.title')
  if (!a.started) return t('projects.qa.notStarted')
  const left = a.total - a.passed - a.failed
  return [
    t('projects.qa.passed', { passed: a.passed, total: a.total }),
    a.failed ? t('projects.qa.failedN', { n: a.failed }) : '',
    left > 0 ? t('projects.qa.leftN', { n: left }) : '',
  ].filter(Boolean).join(' · ')
}

const router = inject(routerKey, null)
function openProject(id: string) {
  void router?.push({ path: '/projects', query: { project: id } })
}
const statusKey = (m: ProjectMilestone) => `projTab.status.${m.status}` as MessageKey
</script>

<template>
  <section class="apt" data-testid="action-project-tab" :aria-label="t('projTab.listLabel')">
    <p v-for="h in hintRows" :key="h.repo" class="apt-hint" role="note" data-testid="apt-repo-hint">{{ hintText(h) }}</p>

    <div v-if="!bindings.length" class="apt-empty" data-testid="apt-unbound">
      <p>{{ t('projTab.unbound') }}</p>
      <button type="button" class="wb-btn" data-testid="apt-bind" @click="bindOpen = true">{{ t('projTab.bind') }}</button>
    </div>

    <ul v-else class="apt-list">
      <li v-for="b in blocks" :key="b.id" class="apt-card" data-testid="apt-card" :aria-busy="b.loading">
        <header class="apt-head">
          <h3 v-if="b.name" class="apt-name" :title="b.name">{{ b.name }}</h3>
          <button v-if="!b.loading" type="button" class="apt-link" data-testid="apt-open" @click="openProject(b.id)">{{ t('projTab.open') }}</button>
        </header>

        <p class="apt-basis" data-testid="apt-basis" :data-basis="b.basis?.kind ?? 'manual'">{{ basisText(b) }}</p>

        <p v-if="b.loading" class="apt-faint" role="status" data-testid="apt-loading">{{ t('projTab.loading') }}</p>
        <p v-else-if="b.read !== 'ok'" class="apt-faint" role="status" data-testid="apt-unreadable">{{ readText(b.read) }}</p>

        <dl v-else class="apt-kv">
          <template v-if="b.milestone">
            <dt>{{ t('projTab.milestone') }}</dt>
            <dd data-testid="apt-milestone"><b>{{ milestoneTitle(b.milestone) }}</b> · {{ t(statusKey(b.milestone)) }}</dd>

            <dt>{{ t('projTab.criteria') }}</dt>
            <dd data-testid="apt-criteria">
              <template v-if="b.milestone.total > 0">
                <i class="apt-bar" aria-hidden="true"><b :style="{ width: `${pct(b.milestone.met, b.milestone.total)}%` }"></b></i>
                <span>{{ t('projTab.criteriaOf', { met: b.milestone.met, total: b.milestone.total }) }}</span>
              </template>
              <span v-else class="apt-faint">{{ t('projTab.criteriaNone') }}</span>
            </dd>

            <dt>{{ t('projTab.plan') }}</dt>
            <dd data-testid="apt-plan">
              <span v-if="b.planRead === 'unreadable'" class="apt-faint">{{ t('projTab.unreadable') }}</span>
              <span v-else-if="!planStats(b).total" class="apt-faint">{{ t('projTab.planNone') }}</span>
              <template v-else>
                <i class="apt-bar" aria-hidden="true"><b :style="{ width: `${pct(planStats(b).done, planStats(b).total)}%` }"></b></i>
                <span>{{ t('projTab.planOf', { done: planStats(b).done, total: planStats(b).total }) }}<template v-if="planStats(b).active"> · {{ t('projTab.planActive', { n: planStats(b).active }) }}</template></span>
              </template>
            </dd>
          </template>
          <template v-else>
            <dt>{{ t('projTab.milestone') }}</dt>
            <dd class="apt-faint" data-testid="apt-no-milestone">{{ t('projTab.noMilestone') }}</dd>
          </template>

          <dt v-if="b.milestone">{{ t('projTab.acceptance') }}</dt>
          <dd v-if="b.milestone" data-testid="apt-acceptance"><span v-if="b.acceptance">{{ acceptanceText(b.acceptance) }}</span><span v-else class="apt-faint">{{ t('projTab.unreadable') }}</span></dd>
        </dl>

        <ul v-if="flickerRows(b.id).length" class="apt-flicker" data-testid="apt-flicker">
          <li v-for="l in flickerRows(b.id)" :key="l.milestoneId" :data-state="l.state" data-testid="apt-flicker-row">
            <span class="apt-flicker-t" :class="{ 'apt-faint': l.state !== 'linked' }">{{ flickerText(l) }}</span>
            <a v-if="l.state === 'linked' && flickerHref" class="apt-link" :href="flickerHref" target="_blank" rel="noopener" data-testid="apt-flicker-open">{{ t('action.project.flicker.open') }}</a>
          </li>
          <li v-if="needsConnect(b.id)" class="apt-connect">
            <button v-if="connectPhase !== 'done'" type="button" class="wb-btn" :disabled="connectPhase === 'busy'" data-testid="apt-flicker-connect" @click="connectFlicker">
              {{ connectPhase === 'busy' ? t('projects.connecting') : t('projects.connect', { product: appName('flicker', 'inline') }) }}
            </button>
            <span v-else class="apt-faint" role="status" data-testid="apt-flicker-connected">{{ t('action.project.flicker.connected') }}</span>
            <span v-if="connectPhase === 'failed'" class="apt-faint" role="status" data-testid="apt-flicker-connect-fail">{{ t('projects.connectFail') }}</span>
          </li>
        </ul>
      </li>
    </ul>

    <ActionBindProjectDialog v-if="bindOpen" :hosted="hosted" @close="bindOpen = false" />
  </section>
</template>

<style scoped>
.apt { min-width: 0; }
.apt-faint { margin: 0; font-size: 13px; color: var(--ink-faint); }
.apt-empty { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 14px; font-size: 13px; color: var(--ink-2); }
.apt-empty p { margin: 0; }
.apt-list { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 12px; }
.apt-card { min-width: 0; padding: 14px 16px; background: var(--paper-2); border: 1px solid var(--line); border-radius: 12px; }
.apt-head { display: flex; flex-wrap: wrap; align-items: baseline; justify-content: space-between; gap: 4px 12px; margin-bottom: 8px; min-width: 0; }
.apt-name { min-width: 0; margin: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 15px; font-weight: 700; color: var(--ink); }
.apt-link { padding: 0; font: inherit; font-size: 12.5px; color: var(--azure); background: none; border: 0; cursor: pointer; text-decoration: underline; text-underline-offset: 2px; }
.apt-basis { margin: -4px 0 8px; font-size: 12px; color: var(--ink-faint); overflow-wrap: anywhere; }
.apt-kv { display: grid; grid-template-columns: max-content minmax(0, 1fr); gap: 8px 16px; margin: 0; font-size: 13px; }
.apt-kv dt { color: var(--ink-faint); }
.apt-kv dd { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 10px; min-width: 0; margin: 0; color: var(--ink-2); overflow-wrap: anywhere; font-variant-numeric: tabular-nums; }
.apt-kv dd b { color: var(--ink); font-weight: 600; }
.apt-flicker { list-style: none; margin: 10px 0 0; padding: 8px 0 0; display: flex; flex-direction: column; gap: 4px; border-top: 1px solid var(--line-2); }
.apt-flicker li { display: flex; flex-wrap: wrap; align-items: baseline; justify-content: space-between; gap: 2px 12px; min-width: 0; font-size: 13px; color: var(--ink-2); }
.apt-flicker-t { min-width: 0; overflow-wrap: anywhere; }
.apt-hint { margin: 0 0 12px; padding: 8px 12px; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); background: var(--paper-2); border: 1px solid var(--line); border-radius: 8px; overflow-wrap: anywhere; }
.apt-connect { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 12px; padding-top: 4px; }
.apt-bar { flex: none; width: 120px; height: 6px; overflow: hidden; background: var(--line); border-radius: 3px; }
.apt-bar b { display: block; height: 100%; background: var(--teal); border-radius: 3px; }
@media (max-width: 600px) {
  .apt-kv { grid-template-columns: minmax(0, 1fr); gap: 2px; }
  .apt-kv dd { margin-bottom: 8px; }
}
</style>
