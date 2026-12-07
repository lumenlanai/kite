<script setup lang="ts">
import { computed, inject, nextTick, onMounted, ref, watch } from 'vue'
import ConfirmDialog from '../ConfirmDialog.vue'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import EndBlockers, { type HandoffTarget, type ResolveRequest } from './EndBlockers.vue'
import {
  previewTaskEnd, prepareTaskEnd, endTask, askMainWriteRetro, resolveCriterion, removeCriterionRef, listCompanionTasks,
  endBlockersOf, endReachOf, TaskApiError,
  type EndCriterionItem, type TaskEndCandidate, type TaskEndPreview, type TaskEndRequest,
} from '../../api/tasks'
import { actionDocOpenerKey } from './actionDocOpener'
import { useGoUpdateMachine } from '../../composables/useGoUpdateMachine'
import { END_REFUSAL_COPY, endRefusalOf, endRefusalRetryable } from '../../i18n/endRefusal'
import { RETRO_DOC_PATH } from '../../i18n/endRetro'
import { t, type MessageKey } from '../../i18n'
// light：没有代号的轻量行动。它没有「主对话」这个说法，弹框里不出现主对话字样与角色标。
const props = defineProps<{ taskId: string; light?: boolean; dossierRevision?: number }>()
const emit = defineEmits<{ close: []; ended: [] }>()
const dialog = ref<HTMLDialogElement>()
// 打开即向服务端要预览：能不能结束、为什么不能，都以它为准（blocked 时没有「预览结束」）。
const preview = ref<TaskEndPreview>()
const busy = ref(false)
const confirming = ref(false)
const asked = ref(false)
const token = ref('')
const forceAsk = ref(false)
// 结束成功但有对话在等电脑上线才收起：先说一行，用户点「知道了」再关。
const doneWaiting = ref(0)
// 最近一次没成的事：码 + 要不要给「重试」。只有服务暂时连不上才给重试，其余都给具体原因与处理入口。
const refusal = ref<{ code: string; machine?: string } | null>(null)
const refusalEl = ref<HTMLElement | null>(null)
// 弹框内容超高时拒绝原因可能在可视区之外：出现就带到眼前，用户点了没反应是最糟的形态。
watch(refusal, async (r) => { if (!r) return; await nextTick(); refusalEl.value?.scrollIntoView?.({ block: 'nearest' }) })
let retryFn: (() => Promise<void>) | null = null
const itemErrors = ref<Record<string, string>>({})
const askedRetro = ref(false)
const handoffTargets = ref<HandoffTarget[]>([])
const openDoc = inject(actionDocOpenerKey, null)
const goUpdateMachine = useGoUpdateMachine()

const blockers = computed(() => preview.value?.blockers ?? [])
const blocked = computed(() => blockers.value.length > 0)
const reach = computed(() => preview.value?.mainReach ?? { canAsk: false, reason: 'main_not_running' })
const refusalTitle = computed(() => (refusal.value ? t(endRefusalOf(refusal.value.code).title, { n: 0, machine: refusal.value.machine || t('tasks.end.thisMachine') }) : ''))
const refusalBody = computed(() => { const k = refusal.value ? endRefusalOf(refusal.value.code).body : undefined; return k ? t(k) : '' })

// 防孤字：中文末尾 4 个字、英文末尾两个词绑在一起不拆行，末行不会只剩一两个字。
function split(text: string): [string, string] {
  if (/[一-鿿]/.test(text)) { const cut = Math.max(0, text.length - 4); return [text.slice(0, cut), text.slice(cut)] }
  const words = text.split(' ')
  return words.length > 3 ? [`${words.slice(0, -2).join(' ')} `, words.slice(-2).join(' ')] : ['', text]
}
// 机器离线的对话说清在等哪台机器。
function offlineNote(s: TaskEndCandidate): string { return s.machineName ? t('tasks.end.offlineNoteOn', { machine: s.machineName }) : t('tasks.end.offlineNote') }
// 每个对话如实显示它此刻的状态：运行中 / 已关闭 / 可继续 / 机器离线。
const STATE_KEY = { running: 'tasks.end.stateRunning', closed: 'tasks.end.stateClosed', resumable: 'tasks.end.stateResumable', offline: 'tasks.end.stateOffline' } as const
function stateOf(s: TaskEndCandidate): keyof typeof STATE_KEY { return s.state ?? (s.running === false ? 'closed' : 'running') }
const candidates = computed<TaskEndCandidate[]>(() => preview.value?.sessions ?? [])
const request = ref<TaskEndRequest>({ reason: 'done', note: '', summary: 'none', close: [], idempotencyKey: crypto.randomUUID() })
// 结束原因 / 收尾记录的下拉清单；「请主对话写」一项永远列出，主对话收不到消息时置灰并写明原因。
const reasonOptions = computed<KOption[]>(() => ['done', 'abandoned', 'changed_course', 'other'].map((reason) => ({ value: reason, label: t(`tasks.end.reason.${reason}` as MessageKey) })))
const reachWhy = computed(() => (reach.value.canAsk ? '' : t(endRefusalOf(reach.value.reason ?? 'main_not_running').title, { machine: reach.value.machineName || t('tasks.end.thisMachine') })))
const summaryOptions = computed<KOption[]>(() => [
  { value: 'none', label: t('tasks.end.automatic') },
  { value: 'self', label: t(props.light ? 'tasks.end.selfLight' : 'tasks.end.self'), disabled: !reach.value.canAsk, sub: reachWhy.value || undefined },
])
// 收尾请求没送到主对话：原因按码查（认不得的码退回「主对话现在收不到消息」）。
const pendingFailedWhy = computed(() => {
  const r = preview.value?.endPendingFailed?.reason
  if (!r) return ''
  const code = Object.prototype.hasOwnProperty.call(END_REFUSAL_COPY, r) && r.startsWith('main_') ? r : 'main_unreachable'
  return t(endRefusalOf(code).title, { machine: reach.value.machineName || t('tasks.end.thisMachine') })
})
const needsUpdate = computed(() => !reach.value.canAsk && reach.value.reason === 'main_update_required' && !!reach.value.machineId)

/** 把一次失败翻成界面状态：门没过 → 刷新缺项；其余按码显示具体原因，只有连不上才给重试。 */
function failed(e: unknown, retry?: () => Promise<void>) {
  const code = e instanceof TaskApiError ? e.code : 'request_unavailable'
  const found = endBlockersOf(e)
  const mainReach = endReachOf(e)
  retryFn = null
  if (found.length && preview.value) {
    confirming.value = false
    // 门没过（或预览以来变过）：把服务端此刻的缺项原样摆出来，用户处理完自动重新核对。
    preview.value = { ...preview.value, blockers: found, canEnd: false, status: 'blocked', ...(mainReach ? { mainReach } : {}) }
    // 「情况变了」的说明只由 submit 的 catch 在重新预览之后给，这里不先设。
    refusal.value = null
    return
  }
  if (code === 'main_unreachable') {
    confirming.value = false
    if (mainReach && preview.value) preview.value = { ...preview.value, mainReach }
    refusal.value = { code, machine: mainReach?.machineName }
    return
  }
  refusal.value = { code: code === 'network' ? 'request_unavailable' : code }
  if (endRefusalRetryable(code) && retry) retryFn = retry
}

async function load() {
  busy.value = true; refusal.value = null
  try {
    const p = await previewTaskEnd(props.taskId)
    preview.value = p
    request.value.close = candidates.value.filter((s) => s.defaultClose).map((s) => s.sessionId)
    // 选过的收尾方式沿用；主对话够不着了，就退回「按现有记录整理」。
    request.value.summary = request.value.summary === 'self' && !p.mainReach.canAsk ? 'none' : request.value.summary
    if (p.blockers.some((b) => b.items?.some((it) => it.actions.includes('handoff')))) void loadHandoffTargets()
  } catch (e) { failed(e, load) } finally { busy.value = false }
}
async function loadHandoffTargets() {
  if (handoffTargets.value.length) return
  try {
    handoffTargets.value = (await listCompanionTasks())
      .filter((x) => !!x.codename && x.id !== props.taskId && (x.status === 'active' || x.status === 'draft' || x.status === 'unhosted'))
      .map((x) => ({ id: x.id, title: x.codename ?? x.title }))
  } catch { handoffTargets.value = [] }
}
async function prepare() {
  busy.value = true; refusal.value = null
  try { token.value = (await prepareTaskEnd(props.taskId, request.value)).confirmationToken; confirming.value = true }
  catch (e) { failed(e, prepare) } finally { busy.value = false }
}
async function submit() {
  if (busy.value) return
  busy.value = true; refusal.value = null
  try {
    const result = await endTask(props.taskId, { confirmationToken: token.value })
    if (result.status === 'asked') asked.value = true
    else if (result.waitingOnline?.length) doneWaiting.value = result.waitingOnline.length
    else emit('ended')
  } catch (e) {
    failed(e, submit)
    // 预览以来变过：旧票作废，退出确认页，重新核对一遍再把「情况变了」说出来；
    // 现在没有缺项也一样回到可再次预览的状态，不停在旧票上。
    if (e instanceof TaskApiError && e.code === 'action_end_conflict') {
      confirming.value = false; token.value = ''
      await load()
      if (!refusal.value) refusal.value = { code: e.code }
    }
  } finally { busy.value = false }
}
// T1：确认超时。保留用户的选择，用同一个键换一张新票。
async function reconfirm() { refusal.value = null; await prepare() }
// R4：预览之后主对话才变得收不到消息。改用「按现有记录整理」，同一个键重新准备并结束。
async function endWithoutAsking() {
  request.value = { ...request.value, summary: 'none' }
  refusal.value = null
  await prepare()
  if (confirming.value) await submit()
}
async function retry() { const fn = retryFn; refusal.value = null; if (fn) await fn() }

// ── 就地处理：成功后自动重新预览，不让用户手动点「重试」──
async function resolve(r: ResolveRequest) {
  const it = r.item
  if (busy.value || it.version == null) return
  busy.value = true; delete itemErrors.value[it.id]
  try {
    await resolveCriterion(props.taskId, it.id, {
      resolution: r.resolution,
      ...(r.evidenceUrl ? { evidenceUrl: r.evidenceUrl } : {}),
      ...(r.resolution === 'dropped' && r.note ? { note: r.note } : {}),
      ...(r.resolution === 'handoff' ? { handoff: { actionId: r.handoffActionId ?? '', reason: r.note ?? '' } } : {}),
      expectedVersion: it.version, key: crypto.randomUUID(),
    })
    await reload()
  } catch (e) { itemFailed(it.id, e) } finally { busy.value = false }
}
async function removeRef(it: EndCriterionItem) {
  if (busy.value || !it.projectId || !it.milestoneId || !it.code) return
  busy.value = true; delete itemErrors.value[it.id]
  try {
    await removeCriterionRef(props.taskId, { projectId: it.projectId, milestoneId: it.milestoneId, code: it.code }, crypto.randomUUID())
    await reload()
  } catch (e) { itemFailed(it.id, e) } finally { busy.value = false }
}
async function askRetro() {
  if (busy.value) return
  busy.value = true; delete itemErrors.value.retro
  try { await askMainWriteRetro(props.taskId, crypto.randomUUID()); askedRetro.value = true }
  catch (e) { itemFailed('retro', e) } finally { busy.value = false }
}
function itemFailed(key: string, e: unknown) {
  const code = e instanceof TaskApiError ? e.code : 'request_unavailable'
  const reason = code === 'main_unreachable' && e instanceof TaskApiError && typeof e.extra.reason === 'string' ? e.extra.reason : code
  // 只认码表里有的码；没见过的（含断网）统一说「服务暂时连不上」，不让兜底文案或码名出现在条目下面。
  itemErrors.value = { ...itemErrors.value, [key]: Object.prototype.hasOwnProperty.call(END_REFUSAL_COPY, reason) ? reason : 'request_unavailable' }
}
async function reload() { askedRetro.value = false; await load() }

// 主持可能在结束弹框开着时补好复盘。沿用父页的档案修订通知，只在复盘门未过时补查；
// 请求中收到多次通知合并为一次，确认页/用户选择不被刷新打断，也不自动准备或结束。
let revisionPending = false
watch([() => props.dossierRevision, busy, forceAsk], ([revision], [previous]) => {
  if (revision != null && revision !== previous) revisionPending = true
  if (!revisionPending || busy.value || forceAsk.value) return
  revisionPending = false
  if (!confirming.value && !asked.value && !doneWaiting.value && blockers.value.some(b => b.code.startsWith('retro_'))) void reload()
})

function openRetroFile() { openDoc?.(RETRO_DOC_PATH); emit('close') }
// 本人确认强制结束：一次跳过所有没过的检查（条件、复盘），换一张带 force 的确认票（摘要只能按现有记录整理），随即确认结束。
async function endForced() {
  forceAsk.value = false
  request.value = { ...request.value, summary: 'none', force: true, idempotencyKey: crypto.randomUUID() }
  await prepare()
  if (confirming.value) await submit()
}
function updateMachine(machineId: string) { goUpdateMachine(machineId); emit('close') }
onMounted(() => { dialog.value?.showModal(); void load() })
</script>
<template>
  <Teleport to="body">
    <dialog ref="dialog" class="end-action" aria-labelledby="end-action-title" :data-phase="doneWaiting ? 'done' : asked ? 'asked' : !preview ? 'loading' : confirming ? 'confirming' : blocked ? 'blocked' : preview.status" @cancel.prevent="!busy && !forceAsk && emit('close')">
      <h2 id="end-action-title">{{ t('tasks.end.entry') }}</h2>
      <p v-if="doneWaiting" role="status" data-testid="end-done-waiting">{{ t('tasks.end.waitingOnlineDone', { n: doneWaiting }) }}</p>
      <p v-else-if="asked" role="status">{{ t('tasks.end.asked') }}</p>
      <p v-else-if="preview?.status === 'ended'" role="status" data-testid="end-already">{{ t('tasks.end.actionEnded') }}</p>
      <template v-else>
        <p v-if="preview && (!blocked || confirming)" class="end-lead" data-testid="end-lead">{{ split(t(confirming ? 'tasks.end.confirmHint' : 'tasks.end.hint'))[0] }}<span class="nw">{{ split(t(confirming ? 'tasks.end.confirmHint' : 'tasks.end.hint'))[1] }}</span></p>
        <p v-if="busy && !preview" role="status">{{ t('tasks.end.loading') }}</p>
        <EndBlockers
          v-if="preview && blocked && !confirming"
          :blockers="blockers" :main-reach="reach" :busy="busy" :errors="itemErrors" :handoff-targets="handoffTargets" :asked-retro="askedRetro"
          @resolve="resolve" @remove-ref="removeRef" @recheck="reload" @ask-retro="askRetro" @open-retro="openRetroFile" @update-machine="updateMachine" @open-handoff="loadHandoffTargets"
        />
        <div v-if="preview?.endPendingFailed && !confirming" class="end-refusal" role="status" data-testid="end-pending-failed">
          <p class="end-refusal-title">{{ t('tasks.end.pendingFailed.title') }}</p>
          <p class="end-refusal-body" data-testid="end-pending-failed-why">{{ pendingFailedWhy }}</p>
          <p class="end-refusal-body">{{ t('tasks.end.pendingFailed.hint') }}</p>
          <button v-if="!blocked" type="button" class="wb-btn" :disabled="busy" data-testid="end-act-pending-failed" @click="endWithoutAsking">{{ t('tasks.end.pendingFailed.act') }}</button>
        </div>
        <p v-else-if="preview?.endPending && !confirming" class="end-reach" role="status" data-testid="end-pending">{{ t('tasks.end.pending.title') }}</p>
        <fieldset v-if="preview && !blocked" :disabled="busy || confirming">
          <label>{{ t('tasks.end.reason') }}
            <KSelect v-model="request.reason" :options="reasonOptions" testid="end-reason" />
          </label>
          <label>{{ t('tasks.end.note') }}<textarea v-model="request.note" maxlength="500" rows="3"></textarea></label>
          <label>{{ t('tasks.end.summary') }}
            <KSelect v-model="request.summary" :options="summaryOptions" testid="end-summary" />
          </label>
          <p v-if="!reach.canAsk" class="end-reach" data-testid="end-reach-why">{{ reachWhy }}<button v-if="needsUpdate" type="button" class="end-link" data-testid="end-act-update_machine" @click="updateMachine(reach.machineId!)">{{ t('tasks.end.act.update_machine') }}</button></p>
          <p v-if="candidates.length" class="end-tidy-hint" data-testid="end-tidy-hint">{{ split(t('tasks.end.closeHint'))[0] }}<span class="nw">{{ split(t('tasks.end.closeHint'))[1] }}</span></p>
          <p v-else class="end-tidy-hint" data-testid="end-tidy-none">{{ split(t('tasks.end.noneToTidy'))[0] }}<span class="nw">{{ split(t('tasks.end.noneToTidy'))[1] }}</span></p>
          <label v-for="s in candidates" :key="s.sessionId" class="end-member" :class="`state-${stateOf(s)}`" :data-state="stateOf(s)">
            <input v-model="request.close" type="checkbox" :value="s.sessionId" />
            <span>{{ (s.lane ? s.title : s.goal || s.title) || t('tasks.record.unknownConversation') }}<small>{{ [s.machineName, s.agent].filter(Boolean).join(' · ') }} · {{ light ? '' : `${t(s.role === 'main' ? 'tasks.main.chip' : 'tasks.member.chip')} · ` }}<b :class="{ 'end-warn': stateOf(s) === 'resumable' || stateOf(s) === 'offline' }" data-testid="end-state">{{ t(STATE_KEY[stateOf(s)]) }}</b></small><small v-if="stateOf(s) === 'resumable' && request.close.includes(s.sessionId)" class="end-warn" data-testid="end-resumable-note">{{ split(t('tasks.end.resumableNote'))[0] }}<span class="nw">{{ split(t('tasks.end.resumableNote'))[1] }}</span></small><small v-if="stateOf(s) === 'offline' && request.close.includes(s.sessionId)" class="end-warn" data-testid="end-offline-note">{{ split(offlineNote(s))[0] }}<span class="nw">{{ split(offlineNote(s))[1] }}</span></small><small v-if="!light && s.role === 'main' && request.close.includes(s.sessionId)" class="end-main-note" data-testid="end-main-note">{{ split(t('tasks.end.mainNote'))[0] }}<span class="nw">{{ split(t('tasks.end.mainNote'))[1] }}</span></small></span>
          </label>
        </fieldset>
        <!-- 收起名单在缺项没处理完时也照常给看，只是不能确认 -->
        <section v-if="preview && blocked && candidates.length && !confirming" class="end-tidy-readonly" data-testid="end-tidy-readonly">
          <p class="end-tidy-hint">{{ t('tasks.end.closeHint') }}</p>
        </section>
        <div v-if="refusal" ref="refusalEl" class="end-refusal" role="alert" :data-code="refusal.code" data-testid="end-refusal">
          <p class="end-refusal-title">{{ refusalTitle }}</p>
          <p v-if="refusalBody" class="end-refusal-body">{{ refusalBody }}</p>
          <button v-if="refusal.code === 'confirmation_expired'" type="button" class="wb-btn" :disabled="busy" data-testid="end-act-reconfirm" @click="reconfirm">{{ t('tasks.end.act.reopen') }}</button>
          <button v-if="refusal.code === 'main_unreachable'" type="button" class="wb-btn" :disabled="busy" data-testid="end-act-switch-auto" @click="endWithoutAsking">{{ t('tasks.end.act.switchAuto') }}</button>
          <button v-if="retryFn" type="button" class="wb-btn" :disabled="busy" data-testid="end-act-retry" @click="retry">{{ t('tasks.end.act.retry') }}</button>
        </div>
      </template>
      <footer>
        <button v-if="doneWaiting" type="button" class="wb-btn primary" data-testid="end-done" @click="emit('ended')">{{ t('tasks.end.done') }}</button>
        <template v-else>
          <button type="button" class="wb-btn" :disabled="busy" @click="emit('close')">{{ t('tasks.end.dismiss') }}</button>
          <button v-if="confirming && !asked" type="button" class="wb-btn" :disabled="busy" @click="confirming = false">{{ t('tasks.end.back') }}</button>
          <button v-if="preview && preview.status === 'ready' && !blocked && !asked && !confirming" type="button" class="wb-btn" :disabled="busy" data-testid="end-preview" @click="prepare">{{ t('tasks.end.preview') }}</button>
          <button v-if="confirming && !asked" type="button" class="wb-btn primary" :disabled="busy" data-testid="end-confirm" @click="submit">{{ t('tasks.end.confirm') }}</button>
          <button v-if="preview && blocked && !confirming && !asked && preview.status !== 'ended'" type="button" class="wb-btn" :disabled="busy" data-testid="end-force" @click="forceAsk = true">{{ t('tasks.end.force') }}</button>
        </template>
      </footer>
      <ConfirmDialog
        :open="forceAsk"
        in-dialog
        danger
        :title="t('tasks.end.forceTitle')"
        :message="t('tasks.end.forceMessage')"
        :lines="[t('tasks.end.forceLine1'), t('tasks.end.forceLine2')]"
        :confirm-label="t('tasks.end.forceConfirm')"
        :cancel-label="t('tasks.end.forceCancel')"
        @confirm="endForced"
        @cancel="forceAsk = false"
      />
    </dialog>
  </Teleport>
</template>
<style scoped>
.end-action { margin:auto; box-sizing:border-box; width:min(560px,calc(100vw - 24px)); max-height:calc(100dvh - 32px); overflow:auto; border:1px solid var(--line); border-radius:14px; padding:22px; background:var(--paper); color:var(--ink); }
.end-action::backdrop { background:#0008; }
h2 { margin:0 0 12px; font-size:20px; } p { line-height:1.6; text-wrap:pretty; line-break:strict; overflow-wrap:anywhere; } .nw { white-space:nowrap; } .end-warn { color:var(--verm-ink); font-weight:600; } .end-member.state-resumable { background:var(--verm-wash); border-radius:8px; padding:6px 8px; margin-left:-8px; margin-right:-8px; } b { font-weight:500; } b.end-warn { font-weight:600; }
fieldset { border:0; padding:0; margin:0; min-width:0; } label { display:grid; gap:7px; margin:14px 0; }
textarea { box-sizing:border-box; width:100%; padding:9px; border:1px solid var(--line); border-radius:6px; background:var(--paper-2); color:var(--ink); font:inherit; } textarea { resize:vertical; }
.end-member { display:flex; align-items:flex-start; overflow-wrap:anywhere; } .end-member input { flex:none; margin-top:5px; } small { display:block; color:var(--ink-2); margin-top:3px; }
footer { display:flex; flex-wrap:wrap; justify-content:flex-end; gap:8px; margin-top:20px; position:sticky; bottom:-22px; padding:12px 0 22px; margin-bottom:-22px; background:var(--paper); } .wb-btn:disabled { opacity:.45; cursor:not-allowed; }
.end-reach { margin:-6px 0 8px; color:var(--ink-2); font-size:13px; }
.end-link { font:inherit; font-size:13px; padding:0; margin-left:8px; border:0; background:none; color:var(--azure); text-decoration:underline; text-underline-offset:3px; cursor:pointer; }
.end-tidy-readonly .end-tidy-hint { color:var(--ink-2); font-size:13px; margin:8px 0 0; }
.end-refusal { scroll-margin-bottom:90px; margin:10px 0 0; padding:10px 12px; border:1px solid var(--verm); border-radius:10px; background:var(--verm-wash); display:flex; flex-wrap:wrap; gap:6px 10px; align-items:center; }
.end-refusal p { margin:0; } .end-refusal-title { font-weight:600; color:var(--verm-ink); flex:1 1 100%; } .end-refusal-body { color:var(--ink-2); font-size:13px; flex:1 1 100%; }
</style>
