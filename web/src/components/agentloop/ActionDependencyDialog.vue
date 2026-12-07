<script setup lang="ts">
// 「启动依赖」弹框：一条先存下的行动可以等别的事完成之后再启动——等另一条行动结束、等项目管理应用里程碑关闭、等某条判据达成。
// 列出现有依赖和各自的完成情况，可以移除；下面添加新依赖。依赖没满足时行动页的「启动」点不了，全部满足时会通知用户。
// 添加、移除立即生效并回传给上层刷新；失败只在弹框里说清（按码查文案，带兜底），不丢用户已选的内容。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { addDependency, getDependencies, removeDependency, type ActionDependency, type ActionState, type DependencyKind, type DependsOn } from '../../api/actionDossier'
import type { ProjectMilestone, ProjectSummary, ProjectsState } from '../../api/projectTypes'
import { projectsHook } from '@lumenlanai/kite-web/hooks'
import { useAgentWorkStore } from '../../stores/agentWork'
import { actionErrorCode, actionErrorText } from '../../util/actionCodenameError'
import { dependencyPhrase, dependencyStatus } from '../../util/actionDependency'
import { toastSuccess } from '../../composables/useToast'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import { t, type MessageKey } from '../../i18n'

const props = defineProps<{ taskId: string; items: ActionDependency[] }>()
const emit = defineEmits<{ close: []; changed: [] }>()

const work = useAgentWorkStore()
const dialog = ref<HTMLDialogElement>()
const list = ref<ActionDependency[]>([...props.items])
const busy = ref(false)
const errorText = ref('')

const kinds: DependencyKind[] = ['action', 'milestone', 'criterion']
const kind = ref<DependencyKind>('action')
const actionId = ref('')
const projectId = ref('')
const milestoneId = ref('')
const criterionCode = ref('')

// 可等的行动：别的有代号的行动（含已结束的，它们当场就算完成），已经在列表里的不再重复给。
const actionOptions = computed(() => {
  const taken = new Set(list.value.filter((d) => d.kind === 'action').map((d) => d.targetActionId))
  const rank: Record<string, number> = { active: 0, unhosted: 1, draft: 2, ended: 3 }
  return work.groups
    .filter((g) => g.taskId && g.taskId !== props.taskId && g.codename && !taken.has(g.taskId))
    .map((g) => ({ id: g.taskId!, name: g.codename!, state: (g.recordStatus ?? 'active') as ActionState }))
    .sort((a, b) => (rank[a.state] ?? 9) - (rank[b.state] ?? 9) || a.name.localeCompare(b.name, 'zh'))
})

// 项目管理应用里的项目、里程碑、判据：选到「里程碑 / 判据」才去读，读不到如实说，不挡其它种类。
const robinState = ref<ProjectsState | 'idle' | 'loading'>('idle')
const projects = ref<ProjectSummary[]>([])
const milestones = ref<ProjectMilestone[]>([])
const milestonesLoading = ref(false)
let projectsSeq = 0
let milestonesSeq = 0

async function ensureProjects() {
  if (robinState.value === 'connected' || robinState.value === 'loading') return
  const mine = ++projectsSeq
  robinState.value = 'loading'
  try {
    const res = await projectsHook().list()
    if (mine !== projectsSeq) return
    projects.value = res.projects
    robinState.value = res.state
  } catch {
    if (mine === projectsSeq) robinState.value = 'unavailable'
  }
}

watch(kind, (k) => {
  errorText.value = ''
  if (k !== 'action') void ensureProjects()
}, { immediate: false })

watch(projectId, async (id) => {
  milestoneId.value = ''
  criterionCode.value = ''
  milestones.value = []
  if (!id) return
  const mine = ++milestonesSeq
  milestonesLoading.value = true
  try {
    const res = await projectsHook().milestones(id)
    if (mine !== milestonesSeq) return
    if (res.state !== 'connected') robinState.value = res.state
    milestones.value = res.milestones
  } catch {
    if (mine === milestonesSeq) robinState.value = 'unavailable'
  } finally {
    if (mine === milestonesSeq) milestonesLoading.value = false
  }
})
watch(milestoneId, () => { criterionCode.value = '' })

const milestoneOptions = computed(() => {
  const taken = new Set(list.value.filter((d) => d.kind === 'milestone' && d.robinProjectId === projectId.value).map((d) => d.milestoneId))
  return [...milestones.value]
    .filter((m) => kind.value !== 'milestone' || !taken.has(m.id))
    .sort((a, b) => b.seq - a.seq)
})
const picked = computed(() => milestones.value.find((m) => m.id === milestoneId.value))
const criterionOptions = computed(() => {
  const taken = new Set(list.value.filter((d) => d.kind === 'criterion' && d.robinProjectId === projectId.value && d.milestoneId === milestoneId.value).map((d) => d.criterionCode))
  return (picked.value?.criteria ?? []).filter((c) => !taken.has(c.code))
})

// 下拉清单：第一项是「空值」（占位 / 没有可选时的说明），选项文字与原先的 <option> 一致。
const actionSelectOptions = computed<KOption[]>(() => [
  { value: '', label: actionOptions.value.length ? t('actionCodename.dep.add.placeholder') : t('actionCodename.dep.add.noActions') },
  ...actionOptions.value.map((o) => ({ value: o.id, label: `${o.name} · ${stateTag(o.state)}` })),
])
const projectSelectOptions = computed<KOption[]>(() => [
  { value: '', label: t('actionCodename.dep.add.placeholder') },
  ...projects.value.map((p) => ({ value: p.id, label: p.name })),
])
const milestoneSelectOptions = computed<KOption[]>(() => [
  { value: '', label: projectId.value && !milestonesLoading.value && !milestoneOptions.value.length ? t('actionCodename.dep.add.noMilestones') : t('actionCodename.dep.add.placeholder') },
  ...milestoneOptions.value.map((m) => ({ value: m.id, label: m.name })),
])
const criterionSelectOptions = computed<KOption[]>(() => [
  { value: '', label: milestoneId.value && !criterionOptions.value.length ? t('actionCodename.dep.add.noCriteria') : t('actionCodename.dep.add.placeholder') },
  ...criterionOptions.value.map((c) => ({ value: c.code, label: `${c.code} · ${c.text} · ${c.met ? t('actionCodename.dep.add.met') : t('actionCodename.dep.add.open')}` })),
])

const robinNote = computed(() => {
  if (kind.value === 'action') return ''
  if (robinState.value === 'loading') return t('actionCodename.dep.add.robinLoading')
  if (robinState.value === 'not_connected' || robinState.value === 'denied') return t('actionCodename.dep.add.robinNotConnected')
  if (robinState.value === 'unavailable' || robinState.value === 'not_found') return t('actionCodename.dep.add.robinDown')
  return ''
})

const dependsOn = computed<DependsOn | null>(() => {
  if (kind.value === 'action') return actionId.value ? { kind: 'action', actionId: actionId.value } : null
  if (!projectId.value || !milestoneId.value) return null
  if (kind.value === 'milestone') return { kind: 'milestone', robinProjectId: projectId.value, milestoneId: milestoneId.value }
  return criterionCode.value ? { kind: 'criterion', robinProjectId: projectId.value, milestoneId: milestoneId.value, criterionCode: criterionCode.value } : null
})
const canAdd = computed(() => !!dependsOn.value && !busy.value)

async function refresh() {
  try {
    list.value = (await getDependencies(props.taskId)).dependencies
  } catch {
    errorText.value = t('actionCodename.dep.loadFailed')
  }
}

async function add() {
  const target = dependsOn.value
  if (!target || busy.value) return
  busy.value = true
  errorText.value = ''
  try {
    const res = await addDependency(props.taskId, target)
    toastSuccess(t(res.created ? 'actionCodename.dep.added' : 'actionCodename.dep.alreadyThere'))
    actionId.value = ''
    milestoneId.value = ''
    criterionCode.value = ''
    await refresh()
    emit('changed')
  } catch (e) {
    errorText.value = actionErrorText(e)
    if (actionErrorCode(e) === 'dependency_not_found') await refresh()
  } finally {
    busy.value = false
  }
}

async function remove(d: ActionDependency) {
  if (busy.value) return
  busy.value = true
  errorText.value = ''
  try {
    await removeDependency(props.taskId, d.id)
    toastSuccess(t('actionCodename.dep.removed'))
  } catch (e) {
    errorText.value = actionErrorText(e)
  } finally {
    await refresh()
    emit('changed')
    busy.value = false
  }
}

function stateTag(s: ActionState): string {
  return t(`actionCodename.state.${s}` as MessageKey)
}
function dotState(d: ActionDependency): string {
  if (d.satisfied) return 'ok'
  return d.reason === 'target_missing' || d.reason === 'milestone_abandoned' ? 'bad' : 'wait'
}

function onKeydown(ev: KeyboardEvent) {
  if (ev.key === 'Escape' && !busy.value) emit('close')
}
onMounted(() => {
  dialog.value?.showModal()
  dialog.value?.focus({ preventScroll: true })
  window.addEventListener('keydown', onKeydown)
})
onBeforeUnmount(() => {
  projectsSeq++
  milestonesSeq++
  window.removeEventListener('keydown', onKeydown)
})
</script>

<template>
  <Teleport to="body">
    <dialog ref="dialog" class="adp" tabindex="-1" role="dialog" aria-modal="true" aria-labelledby="adp-title" data-testid="action-dependency-dialog" @cancel.prevent>
      <header class="adp-head">
        <h2 id="adp-title">{{ t('actionCodename.dep.title') }}</h2>
        <button type="button" class="adp-x" :aria-label="t('actionCodename.cancel')" :disabled="busy" @click="emit('close')">×</button>
      </header>

      <div class="adp-body">
        <p class="adp-intro">{{ t('actionCodename.dep.intro') }}</p>

        <ul v-if="list.length" class="adp-list" data-testid="adp-list">
          <li v-for="d in list" :key="d.id" class="adp-item" :data-satisfied="d.satisfied" data-testid="adp-item">
            <i class="adp-dot" :data-state="dotState(d)" aria-hidden="true"></i>
            <span class="adp-what">
              <span class="adp-name" data-testid="adp-name">{{ dependencyPhrase(d) }}</span>
              <small class="adp-status" :class="dotState(d)" data-testid="adp-status">{{ dependencyStatus(d) }}</small>
            </span>
            <button type="button" class="adp-rm" :disabled="busy" :aria-label="t('actionCodename.dep.removeAria', { name: dependencyPhrase(d) })" data-testid="adp-remove" @click="remove(d)">
              {{ t('actionCodename.dep.remove') }}
            </button>
          </li>
        </ul>
        <p v-else class="adp-empty" data-testid="adp-empty">{{ t('actionCodename.dep.empty') }}</p>

        <section class="adp-add" aria-labelledby="adp-add-title">
          <h3 id="adp-add-title">{{ t('actionCodename.dep.add.title') }}</h3>
          <div class="adp-kinds" role="radiogroup" :aria-label="t('actionCodename.dep.add.title')">
            <button
              v-for="k in kinds"
              :key="k"
              type="button"
              role="radio"
              class="adp-kind"
              :class="{ on: kind === k }"
              :aria-checked="kind === k"
              :data-testid="`adp-kind-${k}`"
              @click="kind = k"
            >{{ t(`actionCodename.dep.add.kind.${k}` as MessageKey) }}</button>
          </div>

          <div class="adp-fields">
            <label v-if="kind === 'action'" class="adp-f">
              <span>{{ t('actionCodename.dep.add.pickAction') }}</span>
              <KSelect v-model="actionId" :options="actionSelectOptions" :disabled="!actionOptions.length || busy" testid="adp-action" />
            </label>

            <template v-else>
              <label class="adp-f">
                <span>{{ t('actionCodename.dep.add.pickProject') }}</span>
                <KSelect v-model="projectId" :options="projectSelectOptions" :disabled="robinState !== 'connected' || busy" testid="adp-project" />
              </label>
              <label class="adp-f">
                <span>{{ t('actionCodename.dep.add.pickMilestone') }}</span>
                <KSelect v-model="milestoneId" :options="milestoneSelectOptions" :disabled="!projectId || milestonesLoading || busy" testid="adp-milestone" />
              </label>
              <label v-if="kind === 'criterion'" class="adp-f">
                <span>{{ t('actionCodename.dep.add.pickCriterion') }}</span>
                <KSelect v-model="criterionCode" :options="criterionSelectOptions" :disabled="!milestoneId || busy" testid="adp-criterion" />
              </label>
            </template>
          </div>

          <p v-if="robinNote" class="adp-note" role="status" data-testid="adp-robin-note">{{ robinNote }}</p>
          <p v-if="errorText" class="adp-err" role="alert" data-testid="adp-error">{{ errorText }}</p>
          <div class="adp-actions">
            <button type="button" class="adp-btn primary" :disabled="!canAdd" data-testid="adp-add" @click="add">
              {{ busy ? t('actionCodename.dep.add.adding') : t('actionCodename.dep.add.submit') }}
            </button>
          </div>
        </section>
      </div>

      <footer class="adp-foot">
        <button type="button" class="adp-btn" :disabled="busy" data-testid="adp-close" @click="emit('close')">{{ t('actionCodename.dep.done') }}</button>
      </footer>
    </dialog>
  </Teleport>
</template>

<style scoped>
.adp {
  margin: auto; box-sizing: border-box; width: min(560px, calc(100vw - 24px)); max-height: calc(100dvh - 48px);
  padding: 0; border: 1px solid var(--line); border-radius: 14px; background: var(--paper); color: var(--ink);
  display: flex; flex-direction: column; overflow: hidden; animation: adp-pop .26s cubic-bezier(.22, 1, .36, 1) both;
}
.adp:not([open]) { display: none; }
.adp:focus { outline: none; }
.adp::backdrop { background: rgba(8, 12, 20, .5); animation: adp-fade .2s ease both; }
.adp-head { flex: none; display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 16px 18px 12px 22px; border-bottom: 1px solid var(--line-2); }
.adp-head h2 { margin: 0; font-size: 17px; font-weight: 600; }
.adp-x { flex: none; width: 28px; height: 28px; border: 0; border-radius: 8px; background: none; color: var(--ink-faint); font-size: 20px; line-height: 1; cursor: pointer; transition: background .15s, color .15s; }
.adp-x:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.adp-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 14px 22px 16px; }
.adp-intro { margin: 0 0 12px; color: var(--ink-2); font-size: 13px; line-height: 1.7; text-wrap: pretty; line-break: strict; }
.adp-list { margin: 0; padding: 0; list-style: none; border: 1px solid var(--line-2); border-radius: 10px; overflow: hidden; }
.adp-item { display: flex; align-items: center; gap: 10px; padding: 10px 12px; background: var(--paper-2); }
.adp-item + .adp-item { border-top: 1px solid var(--line-2); }
.adp-dot { flex: none; box-sizing: border-box; width: 9px; height: 9px; border-radius: 50%; background: var(--gold); }
.adp-dot[data-state='ok'] { background: var(--teal); }
.adp-dot[data-state='bad'] { background: var(--vermilion); }
.adp-what { flex: 1 1 auto; min-width: 0; display: flex; flex-direction: column; gap: 2px; }
.adp-name { font-size: 13.5px; line-height: 1.55; overflow-wrap: anywhere; }
.adp-status { font-size: 12px; color: var(--ink-2); line-height: 1.55; text-wrap: pretty; line-break: strict; }
.adp-rm { flex: none; font: inherit; font-size: 12.5px; padding: 5px 10px; border: 1px solid var(--line); border-radius: 7px; background: var(--paper); color: var(--ink-2); cursor: pointer; transition: border-color .18s, color .18s; }
.adp-rm:hover:not(:disabled) { border-color: var(--vermilion); color: var(--ink); }
.adp-rm:disabled { opacity: .55; cursor: default; }
.adp-empty { margin: 0; padding: 14px 12px; border: 1px dashed var(--line); border-radius: 10px; color: var(--ink-faint); font-size: 13px; text-align: center; }
.adp-add { margin-top: 18px; padding-top: 14px; border-top: 1px solid var(--line-2); }
.adp-add h3 { margin: 0 0 10px; font-size: 13px; font-weight: 600; color: var(--ink-2); }
.adp-kinds { display: flex; flex-wrap: wrap; gap: 6px; }
.adp-kind { font: inherit; font-size: 12.5px; padding: 6px 12px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper-2); color: var(--ink-2); cursor: pointer; transition: border-color .18s, background .18s, color .18s; }
.adp-kind:hover { border-color: var(--azure); color: var(--azure); }
.adp-kind.on { border-color: var(--azure); background: var(--azure-wash); color: var(--azure); font-weight: 600; }
.adp-kind:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.adp-fields { display: grid; gap: 10px; margin-top: 12px; }
.adp-f { display: flex; flex-direction: column; gap: 5px; min-width: 0; font-size: 12px; color: var(--ink-2); }
.adp-note { margin: 10px 0 0; color: var(--ink-faint); font-size: 12.5px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.adp-err { margin: 10px 0 0; color: var(--verm-ink); font-size: 12.5px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.adp-actions { display: flex; justify-content: flex-end; margin-top: 12px; }
.adp-foot { flex: none; display: flex; justify-content: flex-end; gap: 8px; padding: 12px 22px 16px; border-top: 1px solid var(--line-2); }
.adp-btn { font: inherit; font-size: 13px; padding: 8px 14px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-2); color: var(--ink); cursor: pointer; transition: border-color .18s, transform .18s; }
.adp-btn:hover:not(:disabled) { border-color: var(--azure); color: var(--azure); }
.adp-btn:active:not(:disabled) { transform: scale(.97); }
.adp-btn:disabled { opacity: .55; cursor: default; }
.adp-btn.primary { background: var(--azure); border-color: var(--azure); color: var(--on-accent); font-weight: 600; }
.adp-btn.primary:disabled { opacity: 1; background: var(--paper-3); border-color: var(--line); color: var(--ink-faint); }
.adp-btn.primary:hover:not(:disabled) { background: var(--azure-strong); color: var(--on-accent); }
@keyframes adp-pop { from { opacity: 0; transform: translateY(8px) scale(.98); } to { opacity: 1; transform: none; } }
@keyframes adp-fade { from { opacity: 0; } to { opacity: 1; } }
@media (prefers-reduced-motion: reduce) { .adp, .adp::backdrop { animation: none; } }
</style>
