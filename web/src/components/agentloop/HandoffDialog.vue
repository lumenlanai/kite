<script setup lang="ts">
// 交接主对话：主对话上下文太长、或已经结束时，换一个对话来主持这个任务。
// 接手的对话从一份交接说明开始，不背原主对话的全部上下文——这是交接的意义所在（防上下文膨胀、前文被压缩后走样）。
//
// 两个决定交给用户：
//   ① 交接说明怎么来：先请原主对话自己写（它最清楚做到哪了，推荐）/ 直接交接（云鸢按任务现状整理）；
//   ② 谁来接手：新开一个对话（同机器、同目录、同智能体）/ 任务里一个在跑的对话。
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useAgentWorkStore, agentWorkLabel, contextRatio, formatTokens, CONTEXT_HANDOFF_HINT } from '../../stores/agentWork'
import { useFleetStore } from '../../stores/fleet'
import { useHandoffStore } from '../../stores/handoff'
import { useOpenSession } from '../../composables/useOpenSession'
import { handoffTask, TaskApiError } from '../../api/tasks'
import { actionCapabilities, CAPABILITY } from '../../api/workflows'
import { toast, toastSuccess } from '../../composables/useToast'
import { sessionTreeLabel } from '../../util/format'
import { t, type MessageKey } from '../../i18n'

const store = useAgentWorkStore()
const fleet = useFleetStore()
const handoff = useHandoffStore()
const openSession = useOpenSession()
const route = useRoute()
const router = useRouter()

const group = computed(() => (handoff.groupKey ? store.groups.find((g) => g.key === handoff.groupKey) : undefined))
const main = computed(() => group.value?.main)
const mainRunning = computed(() => !!main.value?.running)
const ratio = computed(() => (main.value ? contextRatio(main.value) : null))
const pct = computed(() => (ratio.value === null ? null : Math.round(ratio.value * 100)))
const candidates = computed(() => (group.value?.members ?? []).filter((s) => s.running))

const brief = ref<'self' | 'relay'>('self')
const successor = ref<string>('new')
const note = ref('')
const closePrevious = ref(true)
const busy = ref(false)
const err = ref('')
const cancelBtn = ref<HTMLButtonElement | null>(null)
const boxEl = ref<HTMLElement | null>(null)


const whyLine = computed(() => {
  const m = main.value
  if (!m) return ''
  if (!m.running) return t('tasks.handoff.whyEnded')
  if (m.context && pct.value !== null) {
    return t('tasks.handoff.whyContext', { pct: pct.value, used: formatTokens(m.context.used), window: formatTokens(m.context.window) })
  }
  return t('tasks.handoff.whyPlain')
})
const ctxHigh = computed(() => (ratio.value ?? 0) >= CONTEXT_HANDOFF_HINT)
const ctxFull = computed(() => (ratio.value ?? 0) >= 0.9)

const mainWhere = computed(() => {
  const m = main.value
  if (!m) return ''
  return [fleet.machineLabel(m.machineId), m.agent, m.workspace].filter(Boolean).join(' · ')
})

watch(
  () => handoff.groupKey,
  (key) => {
    if (!key) {
      window.removeEventListener('keydown', onKeydown)
      return
    }
    // 每次打开重置：原主对话在跑时默认请它自己写；已结束只能直接交接。
    brief.value = mainRunning.value ? 'self' : 'relay'
    successor.value = 'new'
    note.value = ''
    closePrevious.value = true
    err.value = ''
    busy.value = false
    window.addEventListener('keydown', onKeydown)
    void nextTick(() => boxEl.value?.focus({ preventScroll: true }))
  },
)
onBeforeUnmount(() => window.removeEventListener('keydown', onKeydown))

function onKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape') close()
}
function close() {
  if (busy.value) return
  handoff.close()
}
function onBackdrop(e: MouseEvent) {
  if (e.target === e.currentTarget) close()
}

const ERR: Record<string, MessageKey> = {
  network: 'tasks.handoff.err.network',
  task_not_found: 'tasks.handoff.err.gone',
  successor_unavailable: 'tasks.handoff.err.successor',
  machine_offline: 'tasks.handoff.err.offline',
  quota_exceeded: 'tasks.handoff.err.quota',
  machine_kind_not_dispatchable: 'tasks.handoff.err.machineKind',
  machine_kind_unavailable: 'tasks.handoff.err.machineKindUnavailable',
  main_not_running: 'tasks.handoff.err.mainGone',
  handoff_conflict: 'tasks.handoff.err.conflict',
  effort_unsupported: 'tasks.handoff.err.effort',
  invalid_model: 'tasks.handoff.err.model',
  model_unsupported: 'tasks.handoff.err.model',
  session_start_rate_limited: 'tasks.handoff.err.rateLimited',
  human_identity_required: 'tasks.err.humanRequired',
}

async function submit() {
  const g = group.value
  if (!g?.taskId || busy.value) return
  busy.value = true
  err.value = ''
  try {
    // 带上发起时看到的主对话：别处刚交接过就如实告诉你，而不是在新主对话上再交接一次。
    const expectMain = main.value?.id && (await actionCapabilities()).includes(CAPABILITY.handoffExpectedMain) ? main.value.id : ''
    const res = await handoffTask(g.taskId, {
      successor: successor.value === 'new' ? 'new' : { sessionId: successor.value },
      brief: brief.value,
      note: note.value.trim() || undefined,
      closePrevious: mainRunning.value ? closePrevious.value : false,
      ...(expectMain ? { expectedMainSessionId: expectMain } : {}),
    })
    busy.value = false
    handoff.close()
    if (res.status === 'asked') {
      toast(t('tasks.handoff.asked'), 6000)
      return
    }
    // 在行动页里交接：原地换到新的主对话；在会话页里交接：打开新的主对话。
    if (res.sessionId && route?.path === '/actions') void router.replace({ path: '/actions', query: { task: g.key, session: res.sessionId } })
    else if (res.sessionId) openSession(res.sessionId)
    if (res.status === 'dispatch_unconfirmed') toast(t('tasks.handoff.unconfirmed'), 6000)
    else toastSuccess(t('tasks.handoff.done'))
  } catch (e) {
    busy.value = false
    const code = e instanceof TaskApiError ? e.code : ''
    err.value = t(ERR[code] ?? 'tasks.handoff.err.generic')
  }
}
</script>

<template>
  <div v-if="group && main" class="hd-mask" data-testid="handoff-dialog" @click="onBackdrop">
    <div ref="boxEl" class="hd-box" tabindex="-1" role="dialog" aria-modal="true" :aria-label="t('tasks.handoff.title')">
      <div class="hd-title">{{ t('tasks.handoff.title') }}</div>
      <div class="hd-sub">{{ t('tasks.handoff.sub', { task: group.name }) }}</div>
      <div class="hd-why" :class="{ high: ctxHigh, full: ctxFull }" data-testid="handoff-why">
        <span v-if="pct !== null && mainRunning" class="hd-meter" aria-hidden="true"><i :style="{ width: `${pct}%` }"></i></span>
        <span>{{ whyLine }}</span>
      </div>

      <fieldset class="hd-sec">
        <legend>{{ t('tasks.handoff.briefLabel') }}</legend>
        <label class="hd-opt" :class="{ on: brief === 'self', disabled: !mainRunning }">
          <input v-model="brief" type="radio" value="self" :disabled="!mainRunning" data-testid="handoff-brief-self" />
          <span class="hd-opt-text">
            <span class="hd-opt-name">
              {{ t('tasks.handoff.briefSelf') }}
              <span v-if="mainRunning" class="hd-rec">{{ t('tasks.handoff.recommended') }}</span>
            </span>
            <span class="hd-opt-desc">{{ mainRunning ? t('tasks.handoff.briefSelfDesc') : t('tasks.handoff.briefSelfEnded') }}</span>
            <span v-if="mainRunning && ctxFull" class="hd-opt-warn">{{ t('tasks.handoff.briefSelfFull') }}</span>
          </span>
        </label>
        <label class="hd-opt" :class="{ on: brief === 'relay' }">
          <input v-model="brief" type="radio" value="relay" data-testid="handoff-brief-relay" />
          <span class="hd-opt-text">
            <span class="hd-opt-name">{{ t('tasks.handoff.briefRelay') }}</span>
            <span class="hd-opt-desc">{{ t('tasks.handoff.briefRelayDesc') }}</span>
          </span>
        </label>
      </fieldset>

      <fieldset class="hd-sec">
        <legend>{{ t('tasks.handoff.successorLabel') }}</legend>
        <label class="hd-opt" :class="{ on: successor === 'new' }">
          <input v-model="successor" type="radio" value="new" data-testid="handoff-successor-new" />
          <span class="hd-opt-text">
            <span class="hd-opt-name">{{ t('tasks.handoff.successorNew') }}</span>
            <span class="hd-opt-desc">{{ t('tasks.handoff.successorNewDesc', { where: mainWhere }) }}</span>
          </span>
        </label>
        <template v-if="candidates.length">
          <div class="hd-opt-group">{{ t('tasks.handoff.successorExisting') }}</div>
          <label v-for="s in candidates" :key="s.id" class="hd-opt sub" :class="{ on: successor === s.id }">
            <input v-model="successor" type="radio" :value="s.id" data-testid="handoff-successor-existing" />
            <span class="hd-opt-text">
              <span class="hd-opt-name ellipsis" :title="agentWorkLabel(s)">{{ agentWorkLabel(s) }}</span>
              <span class="hd-opt-desc">{{ fleet.machineLabel(s.machineId) }} · {{ s.agent }}</span>
            </span>
          </label>
          <div class="hd-hint">{{ t('tasks.handoff.successorExistingDesc') }}</div>
        </template>
      </fieldset>

      <label class="hd-sec hd-note">
        <span class="hd-legend">{{ t('tasks.handoff.noteLabel') }}</span>
        <textarea
          v-model="note"
          rows="2"
          maxlength="2000"
          :placeholder="t('tasks.handoff.notePlaceholder')"
          data-testid="handoff-note"
        ></textarea>
      </label>

      <label v-if="mainRunning" class="hd-check">
        <input v-model="closePrevious" type="checkbox" data-testid="handoff-close-previous" />
        <span>
          {{ t('tasks.handoff.closePrevious', { name: sessionTreeLabel(main) }) }}
          <span class="hd-check-desc">{{ t('tasks.handoff.closePreviousDesc') }}</span>
        </span>
      </label>

      <div v-if="err" class="hd-err" role="alert">{{ err }}</div>
      <div class="hd-acts">
        <button ref="cancelBtn" type="button" class="hd-btn" :disabled="busy" @click="close">{{ t('common.cancel') }}</button>
        <button
          type="button"
          class="hd-btn primary"
          :disabled="busy || !group.taskId"
          data-testid="handoff-submit"
          @click="submit"
        >
          {{ brief === 'self' ? t('tasks.handoff.submitSelf') : t('tasks.handoff.submit') }}
        </button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.hd-mask {
  position: fixed;
  inset: 0;
  background: rgba(var(--mask-rgb), 0.4);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: var(--z-confirm);
  padding: 20px;
}
.hd-box {
  width: min(520px, 94vw);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 20px 22px 16px;
  outline: none;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
  max-height: calc(100vh - 40px);
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 12px;
}
.hd-title {
  font-size: 16px;
  font-weight: 600;
  color: var(--ink);
}
.hd-sub {
  margin-top: -8px;
  font-size: 13px;
  color: var(--ink-2);
  line-height: 1.6;
  overflow-wrap: anywhere;
}
.hd-why {
  display: flex;
  align-items: center;
  gap: 10px;
  font-size: 12.5px;
  line-height: 1.6;
  color: var(--ink-2);
  background: var(--paper-3);
  border-radius: 8px;
  padding: 9px 12px;
}
.hd-why.high {
  color: var(--gold-ink);
  background: var(--gold-wash);
}
.hd-why.full {
  color: var(--vermilion);
  background: var(--verm-wash);
}
.hd-meter {
  flex: none;
  width: 54px;
  height: 6px;
  border-radius: 3px;
  overflow: hidden;
  background: color-mix(in srgb, var(--ink) 12%, transparent);
}
.hd-meter i {
  display: block;
  height: 100%;
  background: currentColor;
}
.hd-sec {
  border: 0;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 6px;
  min-width: 0;
}
.hd-sec legend,
.hd-legend {
  font-size: 12px;
  font-weight: 600;
  color: var(--ink);
  margin-bottom: 6px;
  padding: 0;
}
.hd-opt {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 7px 10px;
  border: 1px solid var(--line);
  border-radius: 9px;
  cursor: pointer;
  min-width: 0;
}
.hd-opt.on {
  border-color: var(--azure);
  background: var(--azure-wash);
}
.hd-opt.disabled {
  cursor: not-allowed;
  opacity: 0.6;
}
.hd-opt.sub {
  margin-left: 18px;
  padding: 5px 10px;
  align-items: center;
}
.hd-opt.sub input {
  margin-top: 0;
}
.hd-opt.sub .hd-opt-text {
  flex-direction: row;
  align-items: baseline;
  gap: 8px;
}
.hd-opt.sub .hd-opt-name {
  flex: 1 1 auto;
  font-weight: 500;
}
.hd-opt.sub .hd-opt-desc {
  flex: none;
}
.hd-opt input {
  margin-top: 3px;
  flex: none;
}
.hd-opt-text {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
  flex: 1 1 auto;
}
.hd-opt-name {
  font-size: 13px;
  font-weight: 600;
  color: var(--ink);
  display: flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
}
.hd-opt-name.ellipsis {
  display: block;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.hd-rec {
  font-size: 10px;
  font-weight: 600;
  color: var(--teal-ink);
  background: var(--teal-wash);
  border-radius: 4px;
  padding: 2px 5px;
}
.hd-opt-desc {
  font-size: 11.5px;
  color: var(--ink-2);
  line-height: 1.55;
  overflow-wrap: anywhere;
}
.hd-opt-warn {
  font-size: 12px;
  color: var(--gold-ink);
  line-height: 1.55;
}
.hd-opt-group {
  font-size: 12px;
  color: var(--ink-2);
  margin: 4px 0 0 2px;
}
.hd-hint {
  font-size: 11.5px;
  color: var(--ink-faint);
  margin-left: 20px;
  line-height: 1.5;
}
.hd-note textarea {
  width: 100%;
  box-sizing: border-box;
  resize: vertical;
  min-height: 52px;
  font: inherit;
  font-size: 13px;
  color: var(--ink);
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 8px 10px;
}
.hd-check {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  font-size: 13px;
  color: var(--ink);
  cursor: pointer;
}
.hd-check input {
  margin-top: 3px;
}
.hd-check-desc {
  display: block;
  font-size: 12px;
  color: var(--ink-2);
  margin-top: 2px;
}
.hd-err {
  font-size: 12.5px;
  color: var(--vermilion);
}
.hd-acts {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
  margin-top: 2px;
}
.hd-btn {
  font: inherit;
  font-size: 13px;
  padding: 7px 14px;
  border-radius: 8px;
  border: 1px solid var(--line);
  background: var(--paper);
  color: var(--ink);
  cursor: pointer;
}
.hd-btn.primary {
  border-color: var(--azure);
  background: var(--azure);
  color: var(--on-accent);
  font-weight: 600;
}
.hd-btn:disabled {
  opacity: 0.6;
  cursor: default;
}
</style>
