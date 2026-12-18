<script setup lang="ts">
// 一场受控工作流行动：走到哪一步、每个任务怎样、在等你做什么。
//
// 数据以读接口为准：relay 推 workflow.updated 只说「该回源了」，这里另有低频兜底刷新，
// 推送丢了只是慢一点，不会据一条过期推送渲染出错误状态。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { t } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import { useFleetStore } from '../../stores/fleet'
import { modelDisplayName } from '../../util/modelLabel'
import { useModelLabels } from '../../composables/useModelLabels'
import { useWorkflowPushStore } from '../../stores/workflowPush'
import { useDecisionsStore } from '../../stores/decisions'
import { startVisiblePoll } from '../../util/visiblePoll'
import WaitingEntry from '../agentloop/WaitingEntry.vue'
import {
  cancelWorkflow,
  getWorkflow,
  getWorkflowPlans,
  workflowErrorKey,
  WORKFLOW_CHECKPOINT_REASON_KEYS,
  WORKFLOW_DECISION_KEYS,
  WORKFLOW_EVENT_KEYS,
  WORKFLOW_FAIL_KEYS,
  WORKFLOW_PR_NOTE_KEYS,
  WORKFLOW_STATUS_KEYS,
  WORKFLOW_TASK_STATUS_KEYS,
  WORKFLOW_TERMINAL,
  WORKFLOW_WAIT_KEYS,
  type WorkflowEvent,
  type WorkflowPlan,
  type WorkflowRun,
  type WorkflowTask,
} from '../../api/workflows'

const props = defineProps<{ runId: string }>()
const emit = defineEmits<{ changed: [run: WorkflowRun] }>()

const fleet = useFleetStore()
const push = useWorkflowPushStore()
const decisions = useDecisionsStore()

const run = ref<WorkflowRun | null>(null)
const events = ref<WorkflowEvent[]>([])
const plans = ref<WorkflowPlan[]>([])
const loading = ref(true)
const loadError = ref('')
const actionError = ref('')
const busy = ref(false)
const tab = ref<'tasks' | 'plan' | 'timeline'>('tasks')
const openTasks = ref<Set<number>>(new Set())

let stopPoll: (() => void) | undefined

const terminal = computed(() => !!run.value && WORKFLOW_TERMINAL.includes(run.value.status))
const pending = computed(() => run.value?.pending ?? null)

async function load() {
  try {
    const body = await getWorkflow(props.runId)
    run.value = body.run
    events.value = body.events
    loadError.value = ''
    emit('changed', body.run)
  } catch (error) {
    loadError.value = t(workflowErrorKey(error))
  } finally {
    loading.value = false
  }
}

async function loadPlans() {
  try {
    plans.value = await getWorkflowPlans(props.runId)
  } catch {
    plans.value = []
  }
}

watch(() => props.runId, () => {
  loading.value = true
  run.value = null
  events.value = []
  plans.value = []
  openTasks.value = new Set()
  void load()
})

watch(() => push.revision, () => {
  if (push.last?.runId === props.runId) void load()
})

watch(tab, (next) => {
  if (next === 'plan') void loadPlans()
})

onMounted(() => {
  void load()
  // 推送是主路；兜底每 3 分钟读一次，页面在后台时不读，回到前台补读一次。
  stopPoll = startVisiblePoll(() => {
    if (!terminal.value) void load()
  }, 180_000)
})
onBeforeUnmount(() => {
  stopPoll?.()
})

// ── 展示 ─────────────────────────────────────────────────────────────────

const STAGES = ['prepare', 'plan', 'execute', 'qa', 'deliver'] as const
type Stage = (typeof STAGES)[number]
const STAGE_KEYS: Record<Stage, MessageKey> = {
  prepare: 'workflow.stage.prepare',
  plan: 'workflow.stage.plan',
  execute: 'workflow.stage.execute',
  qa: 'workflow.stage.qa',
  deliver: 'workflow.stage.deliver',
}

function stageOf(status: string, resume?: string): Stage {
  const effective = status === 'waiting_user' && resume ? resume : status
  switch (effective) {
    case 'preparing':
      return 'prepare'
    case 'planning':
    case 'awaiting_approval':
      return 'plan'
    case 'executing':
    case 'checkpoint':
      return 'execute'
    case 'qa':
      return 'qa'
    default:
      return 'deliver'
  }
}

// 没有明确落点时（终态、或等人却说不清停在哪一步）按这场行动已经有的东西推断：
// 有任务就在执行，只有计划就在计划，什么都没有就还在准备——绝不兜底成「交付」，那会让人以为快完了。
function inferredStage(current: WorkflowRun): Stage {
  return current.tasks.length ? 'execute' : current.plan ? 'plan' : 'prepare'
}

const currentStage = computed<Stage>(() => {
  const current = run.value
  if (!current) return 'prepare'
  if (current.status === 'failed' || current.status === 'cancelled') return inferredStage(current)
  if (current.status === 'waiting_user' && !current.resumeStatus) return inferredStage(current)
  return stageOf(current.status, current.resumeStatus)
})

function stageState(stage: Stage): 'done' | 'on' | 'todo' {
  const index = STAGES.indexOf(stage)
  const current = STAGES.indexOf(currentStage.value)
  if (run.value?.status === 'completed') return 'done'
  if (index < current) return 'done'
  if (index === current) return 'on'
  return 'todo'
}

const visibleTasks = computed(() => (run.value?.tasks ?? []).filter((item) => item.status !== 'superseded'))
const supersededCount = computed(() => (run.value?.tasks ?? []).filter((item) => item.status === 'superseded').length)
const doneCount = computed(() => visibleTasks.value.filter((item) => item.status === 'done').length)

const { labelsFor } = useModelLabels()
const machineLabel = computed(() => (run.value ? fleet.machineLabel(run.value.machineId) || run.value.machineId : ''))

const failText = computed(() => {
  const code = run.value?.errorCode
  if (!code) return ''
  return t(WORKFLOW_FAIL_KEYS[code] ?? 'workflow.fail.generic')
})

const waitText = computed(() => {
  const current = pending.value
  if (!current) return ''
  return t(WORKFLOW_WAIT_KEYS[current.kind] ?? 'workflow.wait.generic', { task: String(current.taskSeq ?? '') })
})

// 停下来等你的那一步在「等你决定」里是一张卡（汇流 DC-2）：这里只说在等什么，再给一个落到那张卡的行内入口。
// 批准、打回重写、回答、继续、终止都在卡上做——一件事只有一处可以答。
const waitCard = computed(() => {
  const id = run.value?.id
  return id ? decisions.pending.find((d) => d.kind === 'workflow' && d.workflow?.runId === id)?.id ?? '' : ''
})
// 卡在「等你决定」里答掉了（或别处答掉、行动自己往下走了）：卡离场、且这一下答复已经落地，才回源，面板翻成现状。
// 答复是乐观先拿掉卡的——那一刻就回源会读到答复之前的样子。
let lastCard = ''
const waitTracked = computed(() => {
  if (waitCard.value) return waitCard.value
  return lastCard && decisions.isBusy(lastCard) ? lastCard : ''
})
watch(waitTracked, (now, before) => {
  if (now) lastCard = now
  if (before && !now) void load()
})

function taskStatusText(task: WorkflowTask): string {
  return t(WORKFLOW_TASK_STATUS_KEYS[task.status] ?? 'workflow.task.pending')
}

function toggleTask(seq: number) {
  const next = new Set(openTasks.value)
  if (next.has(seq)) next.delete(seq)
  else next.add(seq)
  openTasks.value = next
}

function prNoteText(code?: string): string {
  if (!code) return ''
  return t(WORKFLOW_PR_NOTE_KEYS[code] ?? 'workflow.prNote.failed')
}

function clock(iso?: string): string {
  if (!iso) return ''
  const date = new Date(iso)
  if (Number.isNaN(date.getTime())) return ''
  return date.toLocaleString(undefined, { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit' })
}

function eventText(event: WorkflowEvent): string {
  const data = event.data ?? {}
  const key = WORKFLOW_EVENT_KEYS[event.kind] ?? 'workflow.event.generic'
  const params: Record<string, string> = {
    task: data.task ?? data.afterTask ?? '',
    attempt: data.attempt ?? '',
    tasks: data.tasks ?? '',
    revision: data.revision ?? '',
    agent: data.agent ?? '',
    options: data.options ?? '',
  }
  if (event.kind === 'checkpoint') {
    params.reason = t(WORKFLOW_CHECKPOINT_REASON_KEYS[data.reason ?? ''] ?? 'workflow.checkpointReason.planned')
    params.decision = t(WORKFLOW_DECISION_KEYS[data.decision ?? ''] ?? 'workflow.decision.continue')
  }
  if (event.kind === 'task_verified') {
    return t(data.passed === 'true' ? 'workflow.event.verifyPassed' : 'workflow.event.verifyFailed', params)
  }
  if (event.kind === 'qa') {
    return t(data.verdict === 'pass' ? 'workflow.event.qaPass' : 'workflow.event.qaFail', params)
  }
  if (event.kind === 'user_replied') {
    return t(data.action === 'abort' ? 'workflow.event.userAborted' : 'workflow.event.userReplied')
  }
  return t(key, params)
}

// ── 动作 ─────────────────────────────────────────────────────────────────

async function doCancel() {
  if (!run.value || busy.value) return
  busy.value = true
  actionError.value = ''
  try {
    run.value = await cancelWorkflow(run.value.id)
    emit('changed', run.value)
    void load()
  } catch (error) {
    actionError.value = t(workflowErrorKey(error))
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <section class="wfp" data-testid="wf-panel">
    <p v-if="loading && !run" class="wfp-muted">{{ t('workflow.panel.loading') }}</p>
    <p v-else-if="loadError && !run" class="wfp-err" role="alert">{{ loadError }}</p>
    <template v-else-if="run">
      <header class="wfp-head">
        <div class="wfp-title">
          <h1 data-testid="wf-panel-title">{{ run.title }}</h1>
          <span class="wfp-tag" :data-status="run.status" data-testid="wf-panel-status">
            {{ t(WORKFLOW_STATUS_KEYS[run.status] ?? 'workflow.status.executing') }}
          </span>
        </div>
        <button
          v-if="!terminal"
          type="button"
          class="wfp-stop"
          data-testid="wf-panel-cancel"
          :disabled="busy"
          @click="doCancel"
        >{{ t('actionCenter.stopAction') }}</button>
      </header>
      <p class="wfp-meta" data-testid="wf-panel-meta">
        <span>{{ machineLabel }}</span>
        <span class="wfp-path" :title="run.repo">{{ run.repo }}</span>
        <span v-if="run.integrationBranch">
          {{ t('workflow.panel.branch', { branch: run.integrationBranch, base: run.baseBranch || '—' }) }}
        </span>
        <span>{{ t('workflow.panel.template', { name: run.template.name }) }}</span>
      </p>

      <ol class="wfp-stages" data-testid="wf-panel-stages">
        <li v-for="stage in STAGES" :key="stage" :data-state="stageState(stage)" :data-stage="stage">
          {{ t(STAGE_KEYS[stage]) }}
        </li>
      </ol>

      <div v-if="pending" class="wfp-wait" data-testid="wf-panel-waiting" :data-kind="pending.kind">
        <p class="wfp-wait-title">{{ waitText }}</p>
        <WaitingEntry v-if="waitCard" class="wfp-wait-entry" :decisions="[waitCard]" data-testid="wf-panel-wait-entry" />
      </div>
      <p v-if="actionError" class="wfp-err" role="alert" data-testid="wf-panel-action-error">{{ actionError }}</p>

      <div v-if="run.status === 'completed'" class="wfp-result ok" data-testid="wf-panel-result">
        <p>{{ t('workflow.panel.completed', { done: doneCount, total: visibleTasks.length }) }}</p>
        <a v-if="run.finalPrUrl" :href="run.finalPrUrl" target="_blank" rel="noopener" data-testid="wf-panel-final-pr">
          {{ t('workflow.panel.finalPr') }}
        </a>
        <p v-else-if="run.finalNote" class="wfp-muted">{{ prNoteText(run.finalNote) }}</p>
      </div>
      <div v-else-if="run.status === 'failed' || run.status === 'cancelled'" class="wfp-result bad" data-testid="wf-panel-result">
        <p>{{ failText || t(WORKFLOW_STATUS_KEYS[run.status]) }}</p>
        <p v-if="run.finalNote && run.errorCode === 'aborted_by_lead'" class="wfp-lead-note">
          <small>{{ t('workflow.panel.leadSays') }}</small>{{ run.finalNote }}
        </p>
        <p v-if="run.worktree" class="wfp-muted">{{ t('workflow.panel.worktreeKept') }}</p>
      </div>
      <div v-if="run.qa" class="wfp-qa" :data-verdict="run.qa.verdict" data-testid="wf-panel-qa">
        <b>{{ run.qa.verdict === 'pass' ? t('workflow.panel.qaPass') : t('workflow.panel.qaFail') }}</b>
        <p>{{ run.qa.summary }}</p>
        <ul v-if="run.qa.findings?.length">
          <li v-for="(finding, index) in run.qa.findings" :key="index">{{ finding }}</li>
        </ul>
      </div>

      <nav class="wfp-tabs" role="tablist">
        <button type="button" role="tab" :aria-selected="tab === 'tasks'" data-testid="wf-tab-tasks" @click="tab = 'tasks'">
          {{ t('workflow.panel.tabTasks', { done: doneCount, total: visibleTasks.length }) }}
        </button>
        <button type="button" role="tab" :aria-selected="tab === 'plan'" data-testid="wf-tab-plan" @click="tab = 'plan'">
          {{ t('workflow.panel.tabPlan') }}
        </button>
        <button type="button" role="tab" :aria-selected="tab === 'timeline'" data-testid="wf-tab-timeline" @click="tab = 'timeline'">
          {{ t('workflow.panel.tabTimeline') }}
        </button>
      </nav>

      <div v-if="tab === 'tasks'" class="wfp-tasks" data-testid="wf-panel-tasks">
        <p v-if="!visibleTasks.length" class="wfp-muted">{{ t('workflow.panel.noTasks') }}</p>
        <article
          v-for="task in visibleTasks"
          :key="task.seq"
          class="wfp-task"
          :data-status="task.status"
          :data-testid="`wf-task-${task.seq}`"
        >
          <button type="button" class="wfp-task-row" :aria-expanded="openTasks.has(task.seq)" @click="toggleTask(task.seq)">
            <span class="wfp-task-seq">{{ task.seq }}</span>
            <span class="wfp-task-title">
              {{ task.title }}
              <em v-if="task.kind === 'ui'" class="wfp-kind">{{ t('workflow.panel.kindUi') }}</em>
            </span>
            <span class="wfp-task-state" :data-status="task.status">{{ taskStatusText(task) }}</span>
            <small v-if="task.attempts > 1" class="wfp-task-attempts">{{ t('workflow.panel.attempts', { n: task.attempts }) }}</small>
          </button>
          <div v-if="task.prUrl || task.prNote" class="wfp-task-pr">
            <a v-if="task.prUrl" :href="task.prUrl" target="_blank" rel="noopener" :data-testid="`wf-task-pr-${task.seq}`">
              {{ t('workflow.panel.taskPr') }}
            </a>
            <span v-else class="wfp-muted">{{ prNoteText(task.prNote) }}</span>
          </div>
          <div v-if="openTasks.has(task.seq)" class="wfp-task-detail" :data-testid="`wf-task-detail-${task.seq}`">
            <p v-if="task.agent" class="wfp-muted">
              {{ t('workflow.panel.executedBy', { agent: task.model ? `${task.agent} · ${modelDisplayName(task.model, labelsFor(run?.machineId, task.agent))}` : task.agent }) }}
            </p>
            <section v-if="task.report">
              <h4>{{ t('workflow.panel.report') }}</h4>
              <p>{{ task.report.summary }}</p>
              <p v-if="task.report.concerns" class="wfp-concerns">{{ task.report.concerns }}</p>
              <MarkdownRenderer v-if="task.report.body" :text="task.report.body" />
            </section>
            <section v-if="task.lastVerify">
              <h4>{{ t('workflow.panel.verify') }}</h4>
              <ul class="wfp-verify">
                <li v-for="(result, index) in task.lastVerify.results ?? []" :key="index" :data-ok="result.exitCode === 0 && !result.timedOut">
                  <code>{{ result.command }}</code>
                  <span>{{ result.timedOut ? t('workflow.panel.verifyTimeout') : result.exitCode === 0 ? t('workflow.panel.verifyOk') : t('workflow.panel.verifyExit', { code: result.exitCode }) }}</span>
                  <pre v-if="result.exitCode !== 0 && result.outputTail">{{ result.outputTail }}</pre>
                </li>
              </ul>
            </section>
            <section>
              <h4>{{ t('workflow.panel.brief') }}</h4>
              <MarkdownRenderer :text="task.body" />
            </section>
          </div>
        </article>
        <p v-if="supersededCount" class="wfp-muted">{{ t('workflow.panel.superseded', { n: supersededCount }) }}</p>
        <p v-if="run.actionDir" class="wfp-muted wfp-files" data-testid="wf-panel-files">
          {{ t('workflow.panel.filesAt') }}<code :title="run.actionDir">{{ run.actionDir }}</code>
        </p>
      </div>

      <div v-else-if="tab === 'plan'" class="wfp-plan" data-testid="wf-panel-plan">
        <p v-if="!run.plan" class="wfp-muted">{{ t('workflow.panel.noPlan') }}</p>
        <template v-else>
          <h3>{{ run.plan.title }}</h3>
          <p v-if="plans.length > 1" class="wfp-muted">{{ t('workflow.panel.planRevisions', { n: plans.length }) }}</p>
          <p v-if="run.plan.architecture">{{ run.plan.architecture }}</p>
          <h4 v-if="run.plan.globalConstraints.length">{{ t('workflow.panel.constraints') }}</h4>
          <ul><li v-for="(line, index) in run.plan.globalConstraints" :key="`c${index}`">{{ line }}</li></ul>
          <h4 v-if="run.plan.reviewFocus.length">{{ t('workflow.panel.reviewFocus') }}</h4>
          <ul><li v-for="(line, index) in run.plan.reviewFocus" :key="`r${index}`">{{ line }}</li></ul>
          <h4>{{ t('workflow.panel.goal') }}</h4>
          <p class="wfp-goal">{{ run.goal }}</p>
        </template>
      </div>

      <ol v-else class="wfp-timeline" data-testid="wf-panel-timeline">
        <li v-if="!events.length" class="wfp-muted">{{ t('workflow.panel.noEvents') }}</li>
        <li v-for="event in events" :key="event.seq">
          <time>{{ clock(event.at) }}</time>
          <span>{{ eventText(event) }}</span>
        </li>
      </ol>
    </template>
  </section>
</template>

<style scoped>
.wfp {
  display: flex;
  flex-direction: column;
  gap: 14px;
  flex: 1 1 auto;
  min-width: 0;
  overflow-y: auto;
  padding: 22px clamp(16px, 3vw, 32px) 32px;
}
.wfp-muted { margin: 0; color: var(--ink-faint); font-size: 12.5px; }
.wfp-err { margin: 0; color: var(--danger, #d24); font-size: 12.5px; }
.wfp-head { display: flex; align-items: flex-start; gap: 12px; }
.wfp-title { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; min-width: 0; flex: 1 1 auto; }
.wfp-title h1 { margin: 0; color: var(--ink); font-size: 17px; font-weight: 600; overflow-wrap: anywhere; }
.wfp-tag {
  flex: none;
  border: 1px solid var(--line);
  border-radius: 999px;
  padding: 1px 9px;
  color: var(--ink-2);
  font-size: 12px;
}
.wfp-tag[data-status='waiting_user'],
.wfp-tag[data-status='awaiting_approval'] { border-color: var(--gold, #c8a24a); color: var(--gold-ink, var(--ink)); }
.wfp-tag[data-status='completed'] { border-color: var(--ok, #3a9); }
.wfp-tag[data-status='failed'] { border-color: var(--danger, #d24); }
.wfp-stop {
  flex: none;
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 4px 12px;
  background: var(--paper);
  color: var(--ink-2);
  font: inherit;
  font-size: 12.5px;
  cursor: pointer;
}
.wfp-stop:hover:not(:disabled) { border-color: var(--danger, #d24); color: var(--danger, #d24); }
.wfp-stop:disabled { opacity: .5; cursor: default; }
.wfp-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 14px;
  margin: -6px 0 0;
  color: var(--ink-faint);
  font-size: 12px;
}
.wfp-path { max-width: 100%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.wfp-stages {
  display: grid;
  grid-template-columns: repeat(5, minmax(0, 1fr));
  gap: 6px;
  margin: 0;
  padding: 0;
  list-style: none;
}
.wfp-stages li {
  border-top: 3px solid var(--line);
  padding-top: 6px;
  color: var(--ink-faint);
  font-size: 12px;
  text-align: center;
}
.wfp-stages li[data-state='done'] { border-color: var(--azure-soft); color: var(--ink-2); }
.wfp-stages li[data-state='on'] { border-color: var(--azure); color: var(--ink); font-weight: 600; }
.wfp-wait { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 10px; min-width: 0; }
.wfp-wait-title { flex: 1 1 14em; min-width: 0; margin: 0; color: var(--ink); font-size: 13px; text-wrap: pretty; line-break: strict; }
.wfp-wait-entry { flex: none; }
.wfp-result { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 14px; border-radius: 10px; padding: 10px 14px; background: var(--paper-2); }
.wfp-result p { margin: 0; color: var(--ink); font-size: 13px; }
.wfp-result a { color: var(--azure-ink); font-size: 13px; }
.wfp-lead-note small { display: block; color: var(--ink-faint); font-size: 11.5px; }
.wfp-qa { border: 1px solid var(--line-2); border-radius: 10px; padding: 10px 14px; font-size: 13px; color: var(--ink-2); }
.wfp-qa b { color: var(--ink); }
.wfp-qa p { margin: 4px 0 0; }
.wfp-tabs { display: flex; gap: 4px; border-bottom: 1px solid var(--line-2); }
.wfp-tabs button {
  border: 0;
  border-bottom: 2px solid transparent;
  padding: 6px 10px;
  background: none;
  color: var(--ink-faint);
  font: inherit;
  font-size: 13px;
  cursor: pointer;
}
.wfp-tabs button[aria-selected='true'] { border-color: var(--azure); color: var(--ink); }
.wfp-tasks { display: grid; grid-template-columns: minmax(0, 1fr); gap: 8px; min-width: 0; }
.wfp-task { border: 1px solid var(--line-2); border-radius: 9px; background: var(--paper-2); min-width: 0; }
.wfp-task-row {
  display: grid;
  grid-template-columns: 26px minmax(0, 1fr) auto auto;
  align-items: center;
  gap: 8px;
  width: 100%;
  border: 0;
  padding: 9px 12px;
  background: none;
  color: var(--ink);
  font: inherit;
  font-size: 13px;
  text-align: left;
  cursor: pointer;
}
.wfp-task-seq { color: var(--ink-faint); font-variant-numeric: tabular-nums; }
.wfp-task-title { min-width: 0; overflow-wrap: anywhere; }
.wfp-kind { margin-left: 6px; border: 1px solid var(--line); border-radius: 4px; padding: 0 5px; color: var(--ink-faint); font-size: 11px; font-style: normal; }
.wfp-task-state { color: var(--ink-faint); font-size: 12px; white-space: nowrap; }
.wfp-task-state[data-status='done'] { color: var(--ok, #3a9); }
.wfp-task-state[data-status='failed'] { color: var(--danger, #d24); }
.wfp-task-state[data-status='running'],
.wfp-task-state[data-status='verifying'] { color: var(--azure-ink); }
.wfp-task-attempts { color: var(--ink-faint); font-size: 11.5px; white-space: nowrap; }
.wfp-task-pr { margin: -4px 12px 8px 46px; font-size: 12px; }
.wfp-task-pr a { color: var(--azure-ink); }
.wfp-task-detail { display: grid; grid-template-columns: minmax(0, 1fr); gap: 10px; border-top: 1px solid var(--line-2); padding: 10px 14px 12px 46px; font-size: 13px; color: var(--ink-2); min-width: 0; }
/* W5：网格不写列模板时隐式列按内容撑开——任务书里一条长命令就把整列撑宽，
   pre 自己的横向滚动随之失效，横向滚动一路冒到整个面板上。列钉成 minmax(0,1fr)、子项允许收缩，
   长行只在它自己的块里滚。 */
.wfp-task-detail > * { min-width: 0; }
.wfp-task-detail :deep(pre) { max-width: 100%; overflow-x: auto; }
.wfp-task-detail h4 { margin: 0 0 4px; color: var(--ink); font-size: 12.5px; }
.wfp-task-detail p { margin: 0; }
.wfp-concerns { color: var(--gold-ink, var(--ink)); }
.wfp-verify { display: grid; grid-template-columns: minmax(0, 1fr); gap: 6px; margin: 0; padding: 0; list-style: none; }
.wfp-verify li { display: grid; gap: 4px; min-width: 0; }
.wfp-verify code { overflow-wrap: anywhere; }
.wfp-verify li[data-ok='false'] > span { color: var(--danger, #d24); }
.wfp-verify pre {
  max-height: 220px;
  margin: 0;
  overflow: auto;
  border-radius: 6px;
  padding: 8px;
  background: var(--paper);
  font-size: 11.5px;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}
.wfp-files code { margin-left: 4px; overflow-wrap: anywhere; }
.wfp-plan { display: grid; grid-template-columns: minmax(0, 1fr); gap: 6px; color: var(--ink-2); font-size: 13px; min-width: 0; }
.wfp-plan h3 { margin: 0; color: var(--ink); font-size: 15px; }
.wfp-plan h4 { margin: 8px 0 0; color: var(--ink); font-size: 12.5px; }
.wfp-plan p,
.wfp-plan ul { margin: 0; }
.wfp-goal { white-space: pre-wrap; }
.wfp-timeline { display: grid; gap: 6px; margin: 0; padding: 0; list-style: none; font-size: 12.5px; color: var(--ink-2); }
.wfp-timeline li { display: grid; grid-template-columns: 96px minmax(0, 1fr); gap: 8px; }
.wfp-timeline time { color: var(--ink-faint); font-variant-numeric: tabular-nums; }
@media (max-width: 720px) {
  .wfp-stages li { font-size: 11px; }
  .wfp-task-row { grid-template-columns: 22px minmax(0, 1fr) auto; }
  .wfp-task-attempts { display: none; }
  .wfp-task-detail,
  .wfp-task-pr { padding-left: 14px; margin-left: 12px; }
  .wfp-timeline li { grid-template-columns: 1fr; gap: 0; }
}
</style>
