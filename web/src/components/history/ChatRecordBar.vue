<script setup lang="ts">
// 历史对话的记录栏：放在原来输入框的位置。左边说这段对话已经结束（带结束时间），
// 右边在能接着聊时给「继续」；接不上时不给按钮，点了之后才发现接不上就把原因说清楚（失败后重新现查一次）。
// 「继续」走现有的恢复（reopen），不另开一条路；查询结果不缓存，每次打开现查。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { useRouter } from 'vue-router'
import { startContainerChat } from '../../composables/containerStart'
import PopupMenu from '../PopupMenu.vue'
import ConfirmDialog from '../ConfirmDialog.vue'
import { useSessionActions } from '../../composables/useSessionActions'
import { toastError } from '../../composables/useToast'
import { containerApprovalHook, type ContainerConfirmation } from '@lumenlanai/kite-web/hooks'
import { ContainerError, containerErrorText } from '../../api/containers'
import { useContainerPower } from '../../composables/useContainerPower'
import { useContainersStore } from '../../stores/containers'
import { useFleetStore } from '../../stores/fleet'
import { useWebCapsStore } from '../../stores/webCaps'
import { useSessionStore } from '../../stores/session'
import { deleteHistoryRecord, fetchContinue } from '../../api/history'
import { markResumeFailed, markResumeStarted, resumeFailedCode } from '../../composables/useConvPageState'
import { t } from '../../i18n'
import { fullTime, listTime } from '../../views/actionCenter/timeText'
import type { Session } from '../../wire/view'

const props = defineProps<{
  session: Session
  /** 只有会话的主对话能继续；成员对话、交接前的主持只读。 */
  canContinue: boolean
  /** 这段对话对应的归档编号；有就在「…」里给「删除这段记录」。 */
  archiveId?: string
}>()
const emit = defineEmits<{ deleted: []; availability: [canContinue: boolean | null] }>()

const actions = useSessionActions()
const sessionStore = useSessionStore()
const { errorCode } = storeToRefs(sessionStore)

type Check = { available: boolean; reason?: string }
const check = ref<Check | null>(null)
const pressed = ref(false)
// 续接失败的码记在对话页状态里（换页不丢）；ChatPane 据此说原因与「再试一次」。
const failCode = computed(() => resumeFailedCode(props.session.id))
let seq = 0
async function recheck() {
  const mine = ++seq
  if (!props.canContinue) {
    check.value = { available: false, reason: 'not_main' }
    return
  }
  try {
    const got = await fetchContinue(props.session.id)
    if (mine === seq) check.value = got
  } catch {
    // 现查没有结果：当作接不上，不显示按钮（不猜）。
    if (mine === seq) check.value = { available: false, reason: 'check_failed' }
  }
}
watch(() => [props.session.id, props.canContinue], () => {
  pressed.value = false
  void recheck()
}, { immediate: true })
onBeforeUnmount(() => { seq++ })

const resuming = computed(() => pressed.value || check.value?.reason === 'resuming')
const showButton = computed(() => !!check.value && (check.value.available || check.value.reason === 'resuming') && !failCode.value)
// 现查的结果告诉上面的「没发出去的内容」块：能继续还是接不上（还没查完是 null）。
watch(check, (c) => emit('availability', c ? c.available || c.reason === 'resuming' : null), { immediate: true })

function fail(code: string) {
  pressed.value = false
  markResumeFailed(props.session.id, code)
  void recheck()
}
async function onContinue() {
  if (resuming.value) return
  pressed.value = true
  markResumeStarted(props.session.id)
  try {
    await actions.resume(props.session)
  } catch {
    fail('other')
  }
}
// 点了之后那台电脑回了错误码：退回已结束；原因与「再试一次」由对话页（ChatPane）按续接记号统一说，这里只收起按钮。
watch(errorCode, (code) => {
  if (code && pressed.value) fail(code)
})

// ── 删除这段记录 ──
const moreOpen = ref(false)
const moreAnchor = ref<HTMLElement | null>(null)
const confirmDelete = ref(false)
const deleting = ref(false)
const menu = computed(() => [{ label: t('history.delete'), danger: true, testid: 'chat-record-delete', onClick: () => { confirmDelete.value = true } }])
async function doDelete() {
  if (!props.archiveId || deleting.value) return
  deleting.value = true
  try {
    await deleteHistoryRecord(props.archiveId)
    confirmDelete.value = false
    emit('deleted')
  } catch {
    toastError(t('history.deleteFailed'))
  } finally {
    deleting.value = false
  }
}
const endedText = computed(() => t('history.bar.ended', { time: listTime(props.session.endedAt) }))

// ── 云电脑上的对话：关机后给「开机并继续」；最后一个对话结束后说一声还开着 ──
const caps = useWebCapsStore()
const containers = useContainersStore()
const fleet = useFleetStore()
const power = useContainerPower()
const router = useRouter()
const ctr = computed(() => (caps.containerPower ? containers.ofSession(props.session.id, props.session.machineId) : undefined))
const ctrOff = computed(() => ctr.value?.state === 'stopped')
const ctrStarting = computed(() => ctr.value?.state === 'starting' || (ctr.value?.state === 'saving' && !!ctr.value.restarting))
const ctrOn = computed(() => ctr.value?.state === 'running' || ctr.value?.state === 'idle')
const ctrLastEnded = computed(() => ctrOn.value && !cantResume.value && !fleet.sessions.some((s) => s.machineId === props.session.machineId && s.id !== props.session.id && !s.endedAt))
const ctrText = computed(() => {
  if (!ctr.value) return ''
  if (ctrOff.value) return t('ctr.chat.off', { name: ctr.value.name })
  if (ctrStarting.value || pendingResume.value) return t('ctr.chat.starting')
  return ''
})
const approval = containerApprovalHook()
const quote = ref<ContainerConfirmation | null>(null)
const pendingResume = ref(false)
const ctrBusy = ref(false)
const ctrErr = ref('')
async function powerOnAndContinue() {
  if (!ctr.value || ctrBusy.value) return
  ctrBusy.value = true
  ctrErr.value = ''
  try {
    const r = await power.startOne(ctr.value.containerId)
    if (r.ok) pendingResume.value = true
    else if ('confirmation' in r) quote.value = r.confirmation
    else ctrErr.value = containerErrorText(new ContainerError(r.code), { name: ctr.value.name })
  } finally {
    ctrBusy.value = false
  }
}
async function confirmQuote() {
  const pending = quote.value
  if (!pending || ctrBusy.value) return
  try {
    await pending.confirm()
    quote.value = null
  } catch (e) {
    ctrErr.value = containerErrorText(e)
    return
  }
  await powerOnAndContinue()
}
// 开好了就接着这段对话：走现有的继续（恢复），不另开一条路。
watch(ctrOn, async (on) => {
  if (!on || !pendingResume.value) return
  pendingResume.value = false
  await recheck()
  if (check.value?.available) await onContinue()
  else cantResume.value = true
})
// 开好之后现查说这段对话接不上（上次保存之后才开始的、记录损坏的……）：如实说，并给「新开对话」。
const cantResume = ref(false)
async function newChat() {
  if (!ctr.value || ctrBusy.value) return
  ctrBusy.value = true
  ctrErr.value = ''
  try {
    const r = await startContainerChat(ctr.value.containerId, { onSession: (id) => void router.push({ path: '/actions', query: { session: id } }) })
    if (!r.ok) ctrErr.value = containerErrorText(new ContainerError(r.code), { name: ctr.value.name })
  } finally {
    ctrBusy.value = false
  }
}
async function stopNow() {
  if (!ctr.value || ctrBusy.value) return
  ctrBusy.value = true
  try {
    await power.stopOne(ctr.value.containerId)
  } catch (e) {
    ctrErr.value = containerErrorText(e, { name: ctr.value.name })
  } finally {
    ctrBusy.value = false
  }
}
</script>

<template>
  <div class="crb" data-testid="chat-record-bar" :data-state="failCode ? 'failed' : showButton ? (resuming ? 'resuming' : 'ready') : 'plain'">
    <p v-if="ctr && cantResume && ctrOn" class="crb-ended" data-testid="chat-record-cant-resume">{{ t('ctr.chat.cantResume', { name: ctr.name }) }}<button type="button" class="crb-link" :disabled="ctrBusy" data-testid="chat-record-new-chat" @click="newChat">{{ t('ctr.chat.newChat') }}</button></p>
    <p v-else-if="ctrText" class="crb-ended" data-testid="chat-record-ctr">{{ ctrText }}</p>
    <p v-else class="crb-ended" data-testid="chat-record-ended" :title="fullTime(session.endedAt) || undefined">{{ endedText }}</p>
    <button v-if="ctrOff && !pendingResume" type="button" class="wb-btn primary crb-go" :disabled="ctrBusy" data-testid="chat-record-power-continue" @click="powerOnAndContinue">{{ t('ctr.chat.startContinue') }}</button>
    <component :is="approval.card" v-if="approval && quote" class="crb-quote" v-bind="quote.props" :busy="ctrBusy" @confirm="confirmQuote" />
    <p v-if="ctrErr" class="crb-ended crb-err" role="alert" data-testid="chat-record-ctr-err">{{ ctrErr }}</p>
    <p v-if="ctr && ctrLastEnded" class="crb-ended crb-still" data-testid="chat-record-still-on">{{ t('ctr.chat.stillOn', { name: ctr.name }) }}<button type="button" class="crb-link" :disabled="ctrBusy" data-testid="chat-record-stop-now" @click="stopNow">{{ t('ctr.chat.stopNow') }}</button></p>
    <button
      v-if="showButton"
      type="button"
      class="wb-btn crb-go"
      data-testid="chat-record-continue"
      :disabled="resuming"
      :title="t('history.bar.continueTitle')"
      @click="onContinue"
    >{{ resuming ? t('history.bar.resuming') : t('history.bar.continue') }}</button>
    <template v-if="archiveId">
      <button
        ref="moreAnchor"
        type="button"
        class="crb-more"
        data-testid="chat-record-more"
        :aria-label="t('session.moreActions')"
        :title="t('session.moreActions')"
        @click="moreOpen = !moreOpen"
      ><i class="wb-ico" style="--src: url(/icons/wb/more.svg)" aria-hidden="true"></i></button>
      <PopupMenu :open="moreOpen" :anchor="moreAnchor" :items="menu" :label="t('session.moreActions')" testid="chat-record-menu" @close="moreOpen = false" />
    </template>
    <ConfirmDialog
      :open="confirmDelete"
      danger
      :title="t('history.delete')"
      :message="t('history.deleteConfirm')"
      :confirm-label="t('history.delete')"
      :busy="deleting"
      @confirm="doDelete"
      @cancel="confirmDelete = false"
    />
  </div>
</template>

<style scoped>
.crb { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 12px; margin: 8px 0 0; padding: 10px 14px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); }
.crb-ended { flex: 1 1 auto; min-width: 0; margin: 0; color: var(--ink-soft); font-size: 13px; text-wrap: pretty; }
.crb-go { flex: none; }
.crb-quote { flex: 1 1 100%; }
.crb-err { flex: 1 1 100%; color: var(--verm-ink); }
.crb-still { flex: 1 1 100%; }
.crb-link { margin-left: 6px; padding: 0; border: 0; background: none; font: inherit; color: var(--azure-ink); text-decoration: underline; cursor: pointer; }
.crb-link:disabled { opacity: .5; cursor: not-allowed; }
.crb-more { flex: none; display: inline-flex; align-items: center; justify-content: center; width: 28px; height: 28px; border: 0; border-radius: 8px; background: transparent; color: var(--ink-soft); cursor: pointer; }
.crb-more:hover { background: var(--paper-3); }
</style>
