import { computed, ref, type Ref } from 'vue'
import { editActionMessage, humanizeActionCenterError, sayToAction, withdrawActionMessage, type ActionProject, type DecisionInboxEvent, type HeadlessCall } from '../../api/actionCenter'
import { isLeadless } from './labels'
import { toastError, toastSuccess } from '../../composables/useToast'
import { t } from '../../i18n'
import { useActionAttentionStore } from '../../stores/actionAttention'

export type SayMode = 'wait' | 'running' | 'paused' | 'draft' | 'closed'
/** 说话区要读写的外部状态：都由行动中心页面提供。 */
export interface SayDeps {
  attention: ReturnType<typeof useActionAttentionStore>
  inbox: Readonly<Ref<DecisionInboxEvent[]>>
  leadUnreachableSeq: Ref<number | null>
  loadProject: (id: string, options?: { silent?: boolean }) => Promise<void>
  projectRunningCalls: Readonly<Ref<HeadlessCall[]>>
  refreshRunningCalls: () => Promise<void>
  selectedProject: Readonly<Ref<ActionProject | null>>
}

export function useActionSay(deps: SayDeps) {
  const { attention, inbox, leadUnreachableSeq, loadProject, projectRunningCalls, refreshRunningCalls, selectedProject } = deps

  const sayMode = computed<SayMode>(() => {
    const state = selectedProject.value?.state
    if (!state) return 'closed'
    if (state === 'waiting_decision') return 'wait'
    if (state === 'paused') return 'paused'
    if (state === 'draft') return 'draft'
    if (['completed', 'failed', 'cancelled'].includes(state)) return 'closed'
    return 'running'
  })

  // 这一刻下面到底有没有一个能打字的口子。提问那条消息上的引导语要照它说话，
  // 否则会把用户指向一个不存在的输入框。只有已结束的行动收起输入框。
  const sayOpen = computed(() => sayMode.value !== 'closed')

  const sayText = ref('')

  const saying = ref(false)

  const sendMenuOpen = ref(false)

  // 在跑的时候按钮按「打没打字」换位：没打字时主位是终止，打了字主位是发送 ▾。
  const sayComposing = computed(() => sayText.value.trim().length > 0)

  const stopIsPrimary = computed(() => sayMode.value === 'running' && !sayComposing.value)

  // 打断要带**本轮的调用标识**：按下的那一刻可能已经换了一轮，无标识的打断会砍掉一个
  // 用户根本没看见过的调用。这份名单前端本来就有（projectRunningCalls），取领队那一条。
  const currentLeadCallId = computed(
    () => projectRunningCalls.value.find((call) => call.kind === 'lead')?.id ?? '',
  )

  // 🔴 「立即发送，打断本轮」只在**真有一轮可打断**时才给。
  //
  // 生产实拍：行动停在等派发上，领队那一轮早就结束了，而发送旁边照旧摆着这个选项。
  // 点下去消息仍然是 Queued、领队调用数纹丝不动、状态一个字不变——一个点了必然无效的动作，
  // 摆在用户此刻唯一想按的位置上。没有可打断的轮次时就只留「发送」这一条路。
  const sendHasChoices = computed(
    () => sayMode.value === 'running' && sayComposing.value && currentLeadCallId.value !== '',
  )

  const sayPlaceholder = computed(() => {
    switch (sayMode.value) {
      case 'wait': return t('actionCenter.say.placeholderWait')
      case 'draft': return t('actionCenter.say.placeholderDraft')
      case 'running': return t('actionCenter.say.placeholderRunning')
      default: return t('actionCenter.say.placeholderPaused')
    }
  })

  // 其它产品直接委托来的行动没有领队：留言没人接收，所以不放输入框，如实说去哪儿补充要求。
  const noLead = computed(() => isLeadless(selectedProject.value))

  const sayHint = computed(() => {
    if (noLead.value && sayMode.value !== 'closed') return t('actionCenter.say.noLead')
    switch (sayMode.value) {
      case 'wait': return t('actionCenter.say.hintWait')
      case 'paused': return t('actionCenter.say.hintPaused')
      case 'draft': return t('actionCenter.say.hintDraft')
      case 'running': return t('actionCenter.say.hintRunning')
      default: return ''
    }
  })

  // 排队中的那几句：还没被领队读走的插话。它们是输入框的一部分，贴在输入区上方。
  const pendingSayEntries = computed(() => inbox.value.filter(
    (event) => event.type === 'user_message' && !event.ackedAt,
  ))

  const editingSeq = ref<number | null>(null)

  const editingText = ref('')

  const pendingBusySeq = ref<number | null>(null)

  function startEditPending(event: DecisionInboxEvent) {
    editingSeq.value = event.seq
    editingText.value = event.payload.text ?? ''
  }

  function cancelEditPending() {
    editingSeq.value = null
    editingText.value = ''
  }

  async function savePendingEdit(event: DecisionInboxEvent) {
    const project = selectedProject.value
    const text = editingText.value.trim()
    if (!project || pendingBusySeq.value !== null) return
    if (!text) {
      toastError(t('actionCenter.say.empty'))
      return
    }
    pendingBusySeq.value = event.seq
    try {
      await editActionMessage(project.id, event.seq, text)
      cancelEditPending()
      toastSuccess(t('actionCenter.say.pendingEdited'))
      await loadProject(project.id, { silent: true })
    } catch (e) {
      toastError(humanizeActionCenterError(
        e instanceof Error ? e.message : String(e), t('actionCenter.say.invalidError'),
      ))
    } finally {
      pendingBusySeq.value = null
    }
  }

  async function withdrawPending(event: DecisionInboxEvent) {
    const project = selectedProject.value
    if (!project || pendingBusySeq.value !== null) return
    pendingBusySeq.value = event.seq
    try {
      await withdrawActionMessage(project.id, event.seq)
      if (editingSeq.value === event.seq) cancelEditPending()
      toastSuccess(t('actionCenter.say.pendingWithdrawn'))
      await loadProject(project.id, { silent: true })
    } catch (e) {
      toastError(humanizeActionCenterError(
        e instanceof Error ? e.message : String(e), t('actionCenter.say.invalidError'),
      ))
    } finally {
      pendingBusySeq.value = null
    }
  }

  async function say(options: { interrupt?: boolean } = {}) {
    const project = selectedProject.value
    const text = sayText.value.trim()
    if (!project || saying.value) return
    if (!text) {
      toastError(t('actionCenter.say.empty'))
      return
    }
    sendMenuOpen.value = false
    saying.value = true
    const interruptCallId = options.interrupt ? currentLeadCallId.value : ''
    try {
      const result = await sayToAction(project.id, text, { interruptCallId })
      sayText.value = ''
      // 🔴 这句话到底怎么处理了，要看返回值。等回复时它就是那条提问的答复；在跑时它排在
      // 这一轮之后。**打断允许失败**：那一轮可能刚好已经结束，这时候界面要如实说
      // 「这一轮已经结束了，你的话排在下一轮」，不能停在「已打断」。
      if (result.answered) {
        leadUnreachableSeq.value = null
        toastSuccess(t('actionCenter.decisionAnswered'))
      } else if (result.interrupt === 'aborted') {
        toastSuccess(t('actionCenter.say.interrupted'))
      } else if (interruptCallId || result.interrupt) {
        toastSuccess(t('actionCenter.say.interruptDemoted'))
      } else if (result.queued) {
        toastSuccess(t('actionCenter.say.queued'))
      } else {
        toastSuccess(t('actionCenter.say.sent'))
      }
      // 答完了红点就该灭：留着一个已经处理完的红点，下一次真的有事时用户不会再信它。
      void attention.refresh()
      await Promise.all([loadProject(project.id, { silent: true }), refreshRunningCalls()])
    } catch (e) {
      const message = e instanceof Error ? e.message : String(e)
      // 等回复时这句话就是那条提问的答复：联系不上领队时，把重开入口挂到最早那条还在等的提问下。
      if (message === t('actionCenter.decisionNotDelivered')) {
        leadUnreachableSeq.value = inbox.value
          .filter((event) => event.type === 'decision_requested' && !event.ackedAt)
          .reduce<number | null>((min, event) => (min === null || event.seq < min ? event.seq : min), null)
      }
      toastError(humanizeActionCenterError(message, t('actionCenter.say.invalidError')))
    } finally {
      saying.value = false
    }
  }

  function onSayKeydown(event: KeyboardEvent) {
    if (event.key === 'Enter' && !event.shiftKey && !event.isComposing) {
      event.preventDefault()
      void say()
    }
  }

  return { sayMode, sayOpen, sayText, saying, sendMenuOpen, stopIsPrimary, sendHasChoices, sayPlaceholder, noLead, sayHint, pendingSayEntries, editingSeq, editingText, pendingBusySeq, startEditPending, cancelEditPending, savePendingEdit, withdrawPending, say, onSayKeydown }
}
