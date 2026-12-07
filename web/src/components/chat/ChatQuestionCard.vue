<script setup lang="ts">
// 智能体提问使用此卡。审批和普通选项仍用 ChatWaitingCard。
// 题面只来自智能体自己的结构化提问（可以一次几道题），不从终端画面上抄字。
// 一道单选题：点一下就答。一道多选题：勾完点提交。几道题：按题作答，最后核对一遍再一起交——和终端里的作答顺序一致。
// 交出去之后由那台电脑一步步替你填；中途画面不对就停手，卡上改成请你去极客模式接着答。
// 认得出在等你、但这里答不了：照样画出题面，说清要到极客模式里回答并给入口，绝不显示成「正在工作」。
// 收卡只认记录（已回答 / 已取消）或会话结束（这一轮结束时还没有回答）；画面上题目不见了只说「正在确认结果」。
import { computed, nextTick, onBeforeUnmount, ref, useId, watch } from 'vue'
import { interpolate, locale } from '../../i18n'
import { uiModeMessages } from '../../i18n/uiMode'
import { chatMessages } from '../../i18n/chat'
import { chatAskMessages } from '../../i18n/chatAsk'
import type { ConvQuestion } from '../../wire/events'
import ChatModeText from './ChatModeText.vue'
import ChatQuestionPreview from './ChatQuestionPreview.vue'
import type { ChatEntry } from './chatTypes'
import { isWithdrawnReason, replyAnswerShown } from './chatReply'
import { useQuestionLocalStore, type QuestionLocal } from '../../stores/questionLocal'

type Waiting = Extract<ChatEntry, { kind: 'waiting' }>
export interface FormAnswer {
  picks: number[]
  text?: string
}
// geekless：这个智能体（DeepSeek）在极客模式里也是同一个对话页，「换成极客模式」没有用，改成更新这台电脑上的云鸢。
// 读题中 / 填到一半停手这两种只出现在终端里读菜单的情形，DeepSeek 没有，仍按原样。
// sessionId：这张卡所在的会话；有它才把没交的作答记进 store（切走再回来、刷新后接着答）。
const props = defineProps<{ entry: Waiting; agent: string; localState?: QuestionLocal; geekless?: boolean; sessionId?: string }>()
const emit = defineEmits<{ submit: [answers: FormAnswer[], label: string]; chat: []; geek: []; update: []; withdraw: []; resend: [] }>()
const w = computed(() => chatAskMessages[locale.value])
const cw = computed(() => chatMessages[locale.value])
const qs = computed<ConvQuestion[]>(() => props.entry.questions ?? [])
const n = computed(() => qs.value.length)
const single = computed(() => n.value === 1)
// 带预览的单选题：选项下面画预览，先选中看全、再点提交（多选题不画预览，数据里带了也不理）。
const pvq = (qq: ConvQuestion) => !qq.multi && qq.options.some((o) => !!o.preview)
// 只有一道单选题：点一下就答，不走核对页（终端里也是回车即交）；带预览的要先看清再交，不在此列。
const instant = computed(() => single.value && !qs.value[0]!.multi && !pvq(qs.value[0]!))
const label = (o: { label: string }) => o.label
// 没有选项、只能写字回答的题：输入框直接摆出来，不再多一个「自己填写」开关。
const textOnly = (qq: ConvQuestion) => !!qq.free && !qq.options.length
// 几个答案连成一句：中文用顿号，英文用逗号加空格，不让一种语言的标点混进另一种界面。
const sep = computed(() => w.value.askListSep)

// 用户自己撤回的答复：对话记录里是「没发出去」，对用户是「还没答」。
const replyWithdrawn = computed(() => props.entry.reply?.state === 'failed' && isWithdrawnReason(props.entry.reply.reason))

const view = computed(() => {
  const e = props.entry
  // 卡已经收起（记录里这题答过了），但这份答复还没送到终点：如实写送达状态，不停在「已回答」。
  if (e.state === 'answered' && e.answeredVia !== 'terminal' && e.reply && !replyWithdrawn.value) {
    if (e.reply.state === 'queued' || e.reply.state === 'written' || e.reply.state === 'waiting') return 'reply'
    if (e.reply.state === 'failed' || e.reply.state === 'not_confirmed') return 'replyLost'
  }
  if (e.state !== 'open') return 'closed'
  if (e.phase === 'loading') return 'loading'
  // 先判「已离开」再判「答不了」（与状态表一致）：兜底卡上的题目在极客模式里答完，也是先进「正在确认」。
  if (e.phase === 'left') return 'left'
  if (e.terminalOnly) return 'only'
  if (props.localState?.stopped || e.phase === 'stopped') return 'stopped'
  // 答复按一条消息送达（DeepSeek）：送达行还没到终点时卡停在「答复待送达」，没送到停在「答复失败」。
  if (e.reply?.state === 'queued' || e.reply?.state === 'written' || e.reply?.state === 'waiting') return 'reply'
  // 自己撤回的那一次、或没记住答案时点了「再发一次」：卡回到待答，重新选；下一次提交会带上上一次的编号。
  if ((e.reply?.state === 'failed' || e.reply?.state === 'not_confirmed') && !replyWithdrawn.value && !props.localState?.reopen) return 'replyFailed'
  if (props.localState?.pending || e.phase === 'driving') return 'sent'
  return 'open'
})

const uid = useId()
const qid = computed(() => `cqc-q-${uid}`) // 题干的编号：选项组用它当名字
const qEl = ref<HTMLElement | null>(null)
// 这一次翻页是不是鼠标 / 触屏点出来的：是就不给题干画焦点框（键盘翻页照旧画）。
// 点击事件的 detail：鼠标与触屏 ≥ 1，键盘激活按钮是 0。
const qMouse = ref(false)
let nextByPointer = false
function go(target: number, e?: Event) {
  nextByPointer = e instanceof MouseEvent && e.detail > 0
  page.value = target
}
const page = ref(0) // 0..n-1 是各题，n 是核对页（只在几道题时有）
const picks = ref<number[][]>([])
const texts = ref<string[]>([])
const freeOn = ref<boolean[]>([])
// 没交的作答按「会话 + 卡」记在 store 里：切到极客模式、切到别的对话或刷新后回来，勾选与自己填的字原样。
const asks = props.sessionId ? useQuestionLocalStore() : null
const draftAt = () => (asks && props.sessionId && props.entry.menuId ? { sid: props.sessionId, menuId: props.entry.menuId } : null)
function reset() {
  const at = draftAt()
  const d = at ? asks!.draftOf(at.sid, at.menuId) : undefined
  const k = qs.value.length
  // 题目和记下时对不上（题数变了、页码越界）就当没有。
  if (d && d.picks.length === k && d.texts.length === k && d.freeOn.length === k && d.page >= 0 && d.page <= (k > 1 ? k : 0)) {
    page.value = d.page
    picks.value = d.picks.map((p) => [...p])
    texts.value = [...d.texts]
    freeOn.value = d.freeOn.map((b, i) => b || textOnly(qs.value[i]!))
    return
  }
  page.value = 0
  picks.value = qs.value.map(() => [])
  texts.value = qs.value.map(() => '')
  freeOn.value = qs.value.map((qq) => textOnly(qq))
}
// 换了一张卡、或同一个位置换成了别的会话的卡：按新的那张恢复。
watch(() => [props.sessionId, props.entry.menuId], reset, { immediate: true })
// 作答一有变化就记下；什么都没选、没填、停在第一页就不留。
watch([page, picks, texts, freeOn], () => {
  const at = draftAt()
  if (!at) return
  const blank = page.value === 0 && picks.value.every((p) => !p.length) && texts.value.every((t) => !t) && freeOn.value.every((b, i) => !b || textOnly(qs.value[i]!))
  if (blank) asks!.clearDraft(at.sid, at.menuId)
  else asks!.saveDraft(at.sid, at.menuId, { page: page.value, picks: picks.value, texts: texts.value, freeOn: freeOn.value })
}, { deep: true })

const q = computed(() => qs.value[page.value])
const onReview = computed(() => !single.value && page.value >= n.value)
function answered(i: number): boolean {
  return (picks.value[i]?.length ?? 0) > 0 || (!!freeOn.value[i] && !!texts.value[i]?.trim())
}
// 勾了「自己填写」就得写字；几道题时每题都要答。
const ready = (i: number) => answered(i) && (!freeOn.value[i] || !!texts.value[i]?.trim())
const allAnswered = computed(() => qs.value.every((_, i) => ready(i)))
function choose(i: number, opt: number, e?: Event) {
  const qq = qs.value[i]!
  if (qq.multi) {
    const cur = picks.value[i]!
    picks.value[i] = cur.includes(opt) ? cur.filter((x) => x !== opt) : [...cur, opt].sort((a, b) => a - b)
    return
  }
  picks.value[i] = [opt]
  freeOn.value[i] = false
  if (instant.value) return submit()
  // 带预览的题选完停在本题：单题等着点「提交」，多题等着点「下一题」，让人把预览看完。
  if (single.value || pvq(qq)) return
  // 几道题里的单选题：选完自动翻到下一题（最后一题翻到核对页），和终端里的页签行为一致。
  go(Math.min(i + 1, n.value), e)
}
const freeInput = ref<HTMLInputElement | null>(null)
function toggleFree(i: number) {
  if (textOnly(qs.value[i]!)) return
  freeOn.value[i] = !freeOn.value[i]
  if (freeOn.value[i] && !qs.value[i]!.multi) picks.value[i] = []
  // 勾上「自己填写」：输入框马上可以打字，不用再点一下。
  if (freeOn.value[i]) void nextTick(() => freeInput.value?.focus())
}
function answerText(i: number): string {
  const qq = qs.value[i]!
  const said = (picks.value[i] ?? []).map((p) => label(qq.options.find((o) => o.index === p) ?? { label: '' }))
  if (freeOn.value[i] && texts.value[i]?.trim()) said.push(texts.value[i]!.trim())
  return said.join(sep.value)
}
function submit() {
  if (props.localState?.pending || (!instant.value && !allAnswered.value)) return
  const answers = qs.value.map((_, i) => ({ picks: [...(picks.value[i] ?? [])], ...(freeOn.value[i] && texts.value[i]?.trim() ? { text: texts.value[i]!.trim() } : {}) }))
  emit('submit', answers, single.value ? answerText(0) : interpolate(w.value.askPickedN, { n: n.value }))
}
function onFreeEnter() {
  if (instant.value) {
    if (texts.value[0]?.trim()) submit()
  } else if (single.value) submit()
  else go(Math.min(page.value + 1, n.value))
}

// 收卡后：一行结论；几道题时可以展开看每题答了什么（终端里答的也照记录写出来）。
const closedOpen = ref(false)
const closedTone = computed(() => (props.entry.state === 'withdrawn' ? 'void' : props.entry.state === 'ended' ? 'idle' : 'ok'))
// 作为消息发出去的回答：照记录写，记录没给逐项结果时用整句。
const messageAnswer = computed(() => (qs.value[0]?.answer && single.value ? recorded(qs.value[0]) : (props.entry.answer ?? '')))
const closedTpl = computed(() => {
  const e = props.entry
  if (e.closeReason === 'user_moved_on') return w.value.askMovedOn
  if (e.state === 'withdrawn') return cw.value.waitWithdrawn
  if (e.state === 'ended') return cw.value.waitEnded
  if (e.answeredVia === 'message') return messageAnswer.value ? interpolate(w.value.askReplySent, { answer: messageAnswer.value }) : n.value > 1 ? interpolate(w.value.askAnsweredN, { n: n.value }) : cw.value.waitAnswered
  if (e.answeredVia === 'terminal') return w.value.askAnsweredTerminal
  if (e.answeredVia === 'agent') return w.value.askAnsweredAgent
  return n.value > 1 ? interpolate(w.value.askAnsweredN, { n: n.value }) : cw.value.waitAnswered
})
function recorded(qq: ConvQuestion): string {
  const a = qq.answer
  if (!a) return w.value.askUnanswered
  const said = (a.picks ?? []).map((p) => label(qq.options.find((o) => o.index === p) ?? { label: '' }))
  if (a.text) said.push(a.text)
  return said.join(sep.value)
}
// 一道题答完那一行带上答案：照记录逐项写；记录没给逐项结果时用整句。
const closedAnswer = computed(() => {
  if (props.entry.state !== 'answered' || !single.value) return ''
  if (qs.value[0]!.answer) return recorded(qs.value[0]!)
  return props.entry.answer ?? ''
})
const askedLabel = computed(() => interpolate(props.entry.waitQueued ? w.value.askQueued : w.value.askWaiting, { agent: props.agent }))
const replyAnswer = computed(() => replyAnswerShown(props.entry.reply, qs.value, sep.value))
// 答复没送到的原因：按码查；不认识的码说「回答没有送到」，界面上不出现码本身。
const replyFailText = computed(() => {
  const r = props.entry.reply
  if (!r) return ''
  if (r.state === 'not_confirmed') return w.value.askReplyUncertain
  const mode = uiModeMessages[locale.value].geekName
  const code = r.reason ?? ''
  const notDelivered = (reason: string) => interpolate(w.value.askReplyNotDelivered, { reason: interpolate(reason, { mode }) })
  if (code === 'machine_offline' || code === 'offline') return notDelivered(w.value.askReplyReasonOffline)
  if (code === 'session_ended' || code === 'session_gone' || code === 'session_interrupted') return notDelivered(w.value.askReplyReasonEnded)
  if (code === 'input_draft') return notDelivered(w.value.askReplyReasonDraft)
  const byCode: Record<string, string> = {
    rejected: w.value.askReplyRejected,
    timeout: w.value.askReplyTimeout,
    timeout_provisional: w.value.askReplyTimeout,
    not_sent: w.value.askReplyNotSent,
    invalid: w.value.askReplyInvalid,
  }
  return byCode[code] ?? w.value.askReplyFailed
})
// 在途的答复这一行写什么：排队中 / 前面还有消息 / 已交给智能体。
const replyLine = computed(() => {
  const s = props.entry.reply?.state
  if (s === 'queued') return w.value.askReplyQueued
  if (s === 'waiting') return w.value.askReplyBehindQuestion
  if (s === 'written') return w.value.askReplyWritten
  return w.value.askReplySending
})
const firstText = computed(() => qs.value[0]?.text || props.entry.prompt || '')
// 「正在替你填」那一行写的答案：刚交出去时是这一次的，之后（本页即时态放掉、切走再回来、刷新）照交出去的原文写。
const sentAnswer = computed(() => props.localState?.pending || props.localState?.answer || '')

// 答不了的卡在窄屏上：说明与入口放在卡头下面，只读的选项默认收起（宽屏照常展开，切换按钮只在窄屏出现）。
const roOpen = ref(false)

// 页签横滑：两边还有没露出来的页签时各加一道渐隐；翻页时把当前页签（含「核对答案」）整个滚进来。
const tabsEl = ref<HTMLElement | null>(null)
const fadeL = ref(false)
const fadeR = ref(false)
function syncFade() {
  const el = tabsEl.value
  if (!el) return
  fadeL.value = el.scrollLeft > 1
  fadeR.value = el.scrollLeft + el.clientWidth < el.scrollWidth - 1
}
let ro: ResizeObserver | undefined
watch(tabsEl, (el) => {
  ro?.disconnect()
  ro = undefined
  if (!el) return
  syncFade()
  if (typeof ResizeObserver !== 'undefined') {
    ro = new ResizeObserver(syncFade)
    ro.observe(el)
  }
}, { flush: 'post' })
const FADE = 28 // 与样式里渐隐的宽度一致
watch(page, async (i) => {
  // 翻页后焦点落到新一页的题干上：读屏和键盘用户不用再从头找。鼠标 / 触屏翻的页不画焦点框（Chrome 不认 focusVisible，
  // 所以另给题干打一个标记让样式收掉框）；键盘翻的页照旧画。
  const byPointer = nextByPointer
  nextByPointer = false
  qMouse.value = byPointer
  await nextTick()
  qEl.value?.focus({ preventScroll: true, focusVisible: !byPointer } as FocusOptions)
  const el = tabsEl.value
  const tab = el?.querySelectorAll<HTMLElement>('.cqc-tab')[i]
  if (!el || !tab) return
  // 只「滚进来」不够：贴在边上的页签会压在渐隐里，看着像被截了。滚到离边至少一个渐隐宽；首尾两个由浏览器夹到头。
  const er = el.getBoundingClientRect()
  const tr = tab.getBoundingClientRect()
  if (tr.left < er.left + FADE) el.scrollLeft += tr.left - er.left - FADE
  else if (tr.right > er.right - FADE) el.scrollLeft += tr.right - er.right + FADE
  syncFade()
})
onBeforeUnmount(() => ro?.disconnect())
</script>

<template>
  <div class="cqc" data-testid="chat-question" :data-state="entry.state" :data-view="view" :data-pages="n">
    <!-- 还在读题：先占住位置，说在等你，给换过去的入口 -->
    <article v-if="view === 'loading'" class="cqc-card" data-testid="chat-question-loading">
      <div class="cqc-meta"><span class="cqc-asker">{{ askedLabel }}</span></div>
      <p class="cqc-line"><span class="cqc-pending" aria-hidden="true"></span>{{ w.askLoading }}</p>
      <div class="cqc-acts">
        <button type="button" class="cqc-ghost" data-testid="chat-question-to-geek" @click="emit('geek')"><ChatModeText :tpl="cw.toGeek" /></button>
      </div>
    </article>

    <!-- 答不了：照样画出题面（选项只读），说清要到极客模式里回答 -->
    <article v-else-if="view === 'only'" class="cqc-card cqc-only-card" :class="{ 'ro-open': roOpen }" data-testid="chat-question-only-there">
      <div class="cqc-meta"><span class="cqc-asker">{{ askedLabel }}</span></div>
      <div class="cqc-only-head">
        <p class="cqc-only"><ChatModeText :tpl="geekless ? (n > 1 ? cw.waitNeedUpdateN : cw.waitNeedUpdate) : n > 1 ? cw.waitInGeekN : cw.waitInGeek" /></p>
        <button v-if="geekless" type="button" class="cqc-primary" data-testid="chat-question-to-update" @click="emit('update')">{{ cw.toUpdate }}</button>
        <button v-else type="button" class="cqc-primary" data-testid="chat-question-to-geek" @click="emit('geek')"><ChatModeText :tpl="cw.toGeek" /></button>
      </div>
      <section v-for="(qq, i) in qs" :key="i" class="cqc-ro" data-testid="chat-question-only-item">
        <p class="cqc-q" data-testid="chat-question-text">{{ qq.text }}</p>
        <ul v-if="qq.options.length" class="cqc-ro-opts" data-testid="chat-question-only-options">
          <li v-for="o in qq.options" :key="o.index">
            <span>{{ label(o) }}</span>
            <small v-if="o.hint">{{ o.hint }}</small>
            <ChatQuestionPreview v-if="!qq.multi && o.preview" :id="`${uid}-ro-${i}-${o.index}`" :text="o.preview" mode="full" :label="label(o)" />
          </li>
        </ul>
      </section>
      <button v-if="qs.some((qq) => qq.options.length)" type="button" class="cqc-ro-toggle" :aria-expanded="roOpen" data-testid="chat-question-only-toggle" @click="roOpen = !roOpen">
        {{ roOpen ? w.askHideOptions : w.askShowOptions }}
      </button>
    </article>

    <!-- 终端上这一题已经不在了、记录还没给结果：不先下结论 -->
    <p v-else-if="view === 'left'" class="cqc-done" data-testid="chat-question-left">
      <span class="cqc-pending" aria-hidden="true"></span>
      <span class="cqc-label"><ChatModeText :tpl="w.askLeft" /></span>
      <span class="cqc-q1">{{ firstText }}</span>
    </p>

    <!-- 交出去了：等那台电脑填完 -->
    <p v-else-if="view === 'sent'" class="cqc-done cqc-sent" data-testid="chat-question-sent">
      <!-- 还没有结论：等待点，不用对勾（对勾只给记录里答完的） -->
      <span class="cqc-pending" aria-hidden="true"></span>
      <span v-if="sentAnswer" class="cqc-label" data-testid="chat-question-sent-answer">{{ interpolate(cw.waitSent, { answer: sentAnswer }) }}</span>
      <span class="cqc-filling">{{ w.askFilling }}</span>
    </p>

    <!-- 答复待送达：一行收起，和「已交出去」同一级。还在排队的能撤回（撤回后回到待答）；已交给智能体的只能等结果。 -->
    <p v-else-if="view === 'reply'" class="cqc-done cqc-sent cqc-reply" data-view="reply" data-testid="chat-question-reply" :data-cancellable="entry.reply!.cancellable">
      <span class="cqc-pending" aria-hidden="true"></span>
      <span class="cqc-label">{{ interpolate(cw.waitSent, { answer: replyAnswer }) }}</span>
      <span class="cqc-filling" role="status">{{ replyLine }}</span>
      <button v-if="entry.reply!.cancellable" type="button" class="cqc-more" data-testid="chat-question-withdraw" @click="emit('withdraw')">{{ w.askWithdraw }}</button>
    </p>

    <!-- 卡已收起、答复却没送到：一行说清没送到的原因与你的回答；卡不再展开，要补发就直接在输入框里说。 -->
    <p v-else-if="view === 'replyLost'" class="cqc-done cqc-lost" data-view="replyLost" data-testid="chat-question-reply-lost" :data-reason="entry.reply!.state === 'not_confirmed' ? 'uncertain' : entry.reply!.reason" role="alert">
      <span class="cqc-pending cqc-lost-dot" aria-hidden="true"></span>
      <span class="cqc-label">{{ interpolate(cw.waitSent, { answer: replyAnswer }) }}</span>
      <span class="cqc-filling" data-testid="chat-question-reply-reason">{{ replyFailText }}</span>
    </p>

    <!-- 答复失败：卡重新展开，题面、你的回答、原因各占一行；只在你点「再发一次」时才发第二次。 -->
    <article v-else-if="view === 'replyFailed'" class="cqc-card" data-view="replyFailed" data-testid="chat-question-reply-failed" :data-reason="entry.reply!.state === 'not_confirmed' ? 'uncertain' : entry.reply!.reason">
      <div class="cqc-meta"><span class="cqc-asker">{{ askedLabel }}</span></div>
      <p class="cqc-q">{{ firstText }}</p>
      <p class="cqc-reply-a"><span>{{ w.askYourAnswer }}</span>{{ replyAnswer }}</p>
      <!-- 原因与动作同一行：原因在左，次要的「聊聊这个问题」和主按钮「再发一次」在右；窄屏放不下时整组折到下一行。 -->
      <div class="cqc-reply-foot">
        <p class="cqc-fail" role="alert" data-testid="chat-question-reply-reason">{{ replyFailText }}</p>
        <div class="cqc-acts">
          <button type="button" class="cqc-chat" :title="cw.waitChatHint" data-testid="chat-question-chat" @click="emit('chat')">{{ n > 1 ? cw.waitChatN : cw.waitChat }}</button>
          <button type="button" class="cqc-primary" data-testid="chat-question-resend" @click="emit('resend')">{{ entry.reply!.state === 'not_confirmed' ? w.askResend : w.askRetry }}</button>
        </div>
      </div>
    </article>

    <!-- 填到一半停手了 -->
    <article v-else-if="view === 'stopped'" class="cqc-card" data-testid="chat-question-stopped">
      <div class="cqc-meta"><span class="cqc-asker">{{ askedLabel }}</span></div>
      <p class="cqc-q">{{ qs[0]?.text }}</p>
      <!-- 停手了也照样写出你交出去的答案，去极客模式接着答时照着填。 -->
      <p v-if="localState?.answer" class="cqc-reply-a" data-testid="chat-question-stopped-answer">{{ interpolate(cw.waitSent, { answer: localState.answer }) }}</p>
      <p class="cqc-only" role="alert"><ChatModeText :tpl="w.askStopped" /></p>
      <div class="cqc-acts">
        <button type="button" class="cqc-primary" data-testid="chat-question-to-geek" @click="emit('geek')"><ChatModeText :tpl="cw.toGeek" /></button>
      </div>
    </article>

    <article v-else-if="view === 'open'" class="cqc-card" data-testid="chat-question-open">
      <div class="cqc-meta">
        <span class="cqc-asker">{{ askedLabel }}</span>
        <span v-if="n > 1" class="cqc-count">{{ interpolate(w.askCount, { n }) }}</span>
      </div>

      <!-- 页签：每题一个短名，答过的打勾；最后一个是核对。窄屏横向滚动，不折行。 -->
      <nav v-if="!single" ref="tabsEl" class="cqc-tabs" :class="{ 'fade-l': fadeL, 'fade-r': fadeR }" :aria-label="interpolate(w.askCount, { n })" data-testid="chat-question-tabs" @scroll.passive="syncFade">
        <button
          v-for="(qq, i) in qs"
          :key="i"
          type="button"
          class="cqc-tab"
          :class="{ on: page === i, done: answered(i) }"
          :aria-current="page === i ? 'step' : undefined"
          data-testid="chat-question-tab"
          @click="go(i, $event)"
        >
          <span class="cqc-tab-mark" aria-hidden="true"></span>{{ qq.header || i + 1 }}
        </button>
        <button type="button" class="cqc-tab cqc-tab-review" :class="{ on: onReview }" :aria-current="onReview ? 'step' : undefined" data-testid="chat-question-tab-review" @click="go(n, $event)">
          {{ w.askToReview }}
        </button>
      </nav>

      <!-- 不挡输入的提问：说清它不用你马上答、回答什么时候交给智能体。 -->
      <p v-if="entry.waitQueued" class="cqc-hint-line cqc-queued-hint" data-testid="chat-question-queued-hint">{{ w.askQueuedHint }}</p>
      <p v-if="entry.answerBy === 'message'" class="cqc-hint-line" data-testid="chat-question-by-message-hint">{{ w.askByMessageHint }}</p>
      <template v-if="q && !onReview">
        <p :id="qid" ref="qEl" class="cqc-q" :class="{ 'cqc-q-mouse': qMouse }" tabindex="-1" data-testid="chat-question-text" @blur="qMouse = false">{{ q.text }}</p>
        <p v-if="q.multi" class="cqc-hint-line">{{ cw.waitMultiHint }}</p>
        <p v-else-if="pvq(q)" class="cqc-hint-line" data-testid="chat-question-preview-hint">{{ w.askPreviewHint }}</p>
        <div class="cqc-opts" :role="q.multi ? 'group' : 'radiogroup'" :aria-labelledby="qid">
          <template v-for="o in q.options" :key="o.index">
            <div class="cqc-optw" :class="{ pv: pvq(q) && !!o.preview, on: picks[page]?.includes(o.index) }">
              <button
                type="button"
                class="cqc-opt"
                :class="{ on: picks[page]?.includes(o.index), multi: q.multi }"
                :role="q.multi ? 'checkbox' : 'radio'"
                :aria-checked="!!picks[page]?.includes(o.index)"
                :aria-describedby="pvq(q) && o.preview && picks[page]?.includes(o.index) ? `${uid}-pv-${page}-${o.index}` : undefined"
                :disabled="!!localState?.pending"
                data-testid="chat-question-option"
                @click="choose(page, o.index, $event)"
              >
                <span class="cqc-box" aria-hidden="true"></span>
                <span class="cqc-opt-text">
                  <span>{{ label(o) }}</span>
                  <small v-if="o.hint" data-testid="chat-question-option-hint">{{ o.hint }}</small>
                </span>
              </button>
              <ChatQuestionPreview
                v-if="pvq(q) && o.preview"
                :id="`${uid}-pv-${page}-${o.index}`"
                :text="o.preview"
                :mode="picks[page]?.includes(o.index) ? 'full' : 'peek'"
                :label="label(o)"
                @pick="choose(page, o.index, $event)"
              />
            </div>
          </template>
          <button
            v-if="q.free && !textOnly(q)"
            type="button"
            class="cqc-opt cqc-opt-free"
            :class="{ on: freeOn[page], multi: q.multi }"
            :role="q.multi ? 'checkbox' : 'radio'"
            :aria-checked="!!freeOn[page]"
            data-testid="chat-question-free"
            @click="toggleFree(page)"
          >
            <span class="cqc-box" aria-hidden="true"></span>
            <span class="cqc-opt-text"><span>{{ cw.waitFreeLabel }}</span></span>
          </button>
          <form v-if="freeOn[page]" class="cqc-free" data-testid="chat-question-free-form" @submit.prevent="onFreeEnter">
            <input ref="freeInput" v-model="texts[page]" type="text" class="cqc-input" maxlength="500" :placeholder="cw.waitFreePlaceholder" :aria-label="cw.waitFreeLabel" data-testid="chat-question-free-input" />
            <button v-if="instant" type="submit" class="cqc-primary" :disabled="!texts[0]?.trim()" data-testid="chat-question-free-send">{{ cw.waitFreeSend }}</button>
          </form>
        </div>
        <div v-if="single && !instant" class="cqc-acts">
          <button type="button" class="cqc-primary" :disabled="!allAnswered" data-testid="chat-question-submit" @click="submit">{{ cw.waitSubmit }}</button>
        </div>
        <div v-else-if="!single" class="cqc-acts">
          <button type="button" class="cqc-ghost" :disabled="page === 0" @click="go(page - 1, $event)">{{ w.askPrev }}</button>
          <button type="button" class="cqc-primary" data-testid="chat-question-next" @click="go(page + 1, $event)">{{ page === n - 1 ? w.askToReview : w.askNext }}</button>
        </div>
      </template>

      <!-- 核对页：每题答了什么，没答的标出来；都答了才能交。 -->
      <template v-else-if="onReview">
        <p ref="qEl" class="cqc-q" :class="{ 'cqc-q-mouse': qMouse }" tabindex="-1" data-testid="chat-question-review-title" @blur="qMouse = false">{{ w.askReviewTitle }}</p>
        <ol class="cqc-review" data-testid="chat-question-review">
          <li v-for="(qq, i) in qs" :key="i" :class="{ missing: !ready(i) }">
            <button type="button" class="cqc-review-q" @click="go(i, $event)">{{ qq.header || qq.text }}</button>
            <span class="cqc-review-a">{{ ready(i) ? answerText(i) : w.askUnanswered }}</span>
          </li>
        </ol>
        <div class="cqc-acts">
          <button type="button" class="cqc-ghost" @click="go(n - 1, $event)">{{ w.askBack }}</button>
          <button type="button" class="cqc-primary" :disabled="!allAnswered" data-testid="chat-question-submit" @click="submit">{{ cw.waitSubmit }}</button>
        </div>
      </template>

      <p v-if="localState?.failure" class="cqc-fail" data-testid="chat-question-failure" role="alert">{{ localState.failure }}</p>
      <button type="button" class="cqc-chat" :title="cw.waitChatHint" data-testid="chat-question-chat" @click="emit('chat')">{{ n > 1 ? cw.waitChatN : cw.waitChat }}</button>
    </article>

    <div v-else class="cqc-closed">
      <p class="cqc-done">
        <span class="cqc-check" :class="`cqc-check-${closedTone}`" :data-tone="closedTone" aria-hidden="true"></span>
        <span class="cqc-label" data-testid="chat-question-closed"><ChatModeText :tpl="closedTpl" /></span>
        <span class="cqc-q1">{{ qs[0]?.text ?? entry.prompt }}</span>
        <button v-if="n > 1 && entry.state === 'answered'" type="button" class="cqc-more" :aria-expanded="closedOpen" data-testid="chat-question-more" @click="closedOpen = !closedOpen">
          {{ closedOpen ? w.askClose : w.askOpen }}
        </button>
        <span v-else-if="closedAnswer && entry.answeredVia !== 'message'" class="cqc-a">{{ closedAnswer }}</span>
      </p>
      <ol v-if="closedOpen" class="cqc-review cqc-review-closed" data-testid="chat-question-closed-list">
        <li v-for="(qq, i) in qs" :key="i">
          <span class="cqc-review-q">{{ qq.header || qq.text }}</span>
          <span class="cqc-review-a">{{ recorded(qq) }}</span>
        </li>
      </ol>
    </div>
  </div>
</template>

<style scoped>
.cqc { min-width: 0; margin: 4px 0; }
.cqc-card {
  box-sizing: border-box; display: flex; flex-direction: column; gap: 10px; min-width: 0; padding: 14px 16px;
  border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2);
}
.cqc-meta { display: flex; align-items: baseline; gap: 8px; min-width: 0; font-size: 11px; color: var(--ink-faint); }
.cqc-asker { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ask-accent); font-weight: 600; }
.cqc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.cqc-count { flex: none; }
.cqc-tabs {
  display: flex; gap: 6px; min-width: 0; overflow-x: auto; scrollbar-width: none; padding-bottom: 2px;
  margin: 0 -2px; padding-left: 2px; padding-right: 2px;
}
.cqc-tabs::-webkit-scrollbar { display: none; }
/* 还有页签藏在边外：那一侧渐隐，提示可以横滑 */
.cqc-tabs.fade-r { -webkit-mask-image: linear-gradient(to right, #000 calc(100% - 28px), transparent); mask-image: linear-gradient(to right, #000 calc(100% - 28px), transparent); }
.cqc-tabs.fade-l { -webkit-mask-image: linear-gradient(to right, transparent, #000 28px); mask-image: linear-gradient(to right, transparent, #000 28px); }
.cqc-tabs.fade-l.fade-r { -webkit-mask-image: linear-gradient(to right, transparent, #000 28px, #000 calc(100% - 28px), transparent); mask-image: linear-gradient(to right, transparent, #000 28px, #000 calc(100% - 28px), transparent); }
.cqc-tab {
  flex: none; display: inline-flex; align-items: center; gap: 6px; padding: 4px 10px; border: 1px solid var(--line); border-radius: 999px;
  background: var(--paper); font: inherit; font-size: 12px; color: var(--ink-2); cursor: pointer; white-space: nowrap;
}
.cqc-tab.on { border-color: var(--azure-ink); color: var(--azure-ink); background: var(--azure-wash); font-weight: 600; }
.cqc-tab-mark { width: 10px; height: 10px; border: 1.5px solid currentColor; border-radius: 3px; box-sizing: border-box; opacity: .7; }
.cqc-tab.done .cqc-tab-mark { border: 0; background: var(--teal); opacity: 1; -webkit-mask: url(/icons/wb/check.svg) center/contain no-repeat; mask: url(/icons/wb/check.svg) center/contain no-repeat; }
.cqc-tab-review { margin-left: auto; }
.cqc-q { margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); white-space: pre-wrap; overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.cqc-hint-line { margin: -4px 0 0; font-size: 12px; color: var(--ink-2); }
.cqc-only, .cqc-line { margin: 0; font-size: 13.5px; line-height: 1.6; color: var(--ink); text-wrap: pretty; line-break: strict; }
.cqc-line { display: flex; align-items: center; gap: 8px; color: var(--ink-2); }
/* 答不了时的题面：选项只读，画成列表不画成按钮，免得看着能点 */
.cqc-ro { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.cqc-ro-opts { margin: 0; padding: 0 0 0 2px; list-style: none; display: flex; flex-direction: column; gap: 4px; }
.cqc-ro-opts li { display: flex; flex-direction: column; gap: 1px; min-width: 0; padding-left: 14px; position: relative; font-size: 13px; line-height: 1.45; color: var(--ink); overflow-wrap: anywhere; }
.cqc-ro-opts li::before { content: ''; position: absolute; left: 2px; top: .62em; width: 5px; height: 5px; border-radius: 50%; background: var(--ink-faint); }
.cqc-ro-opts small { font-size: 11.5px; color: var(--ink-2); }
.cqc-ro-opts .cqc-pv { margin-top: 4px; border: 1px solid var(--line-2); border-radius: 7px; overflow: hidden; }
.cqc-only-head { display: flex; align-items: center; gap: 10px 12px; flex-wrap: wrap; min-width: 0; padding-bottom: 10px; border-bottom: 1px solid var(--line); }
.cqc-only-head .cqc-only { flex: 1 1 14em; min-width: 0; }
.cqc-ro-toggle { display: none; align-self: flex-start; min-height: 28px; padding: 0; border: 0; background: none; font: inherit; font-size: 12.5px; color: var(--azure-ink); cursor: pointer; }
@media (max-width: 560px) {
  .cqc-only-card:not(.ro-open) .cqc-ro-opts { display: none; }
  .cqc-ro-toggle { display: inline-flex; align-items: center; }
}
.cqc-opts { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.cqc-opt {
  display: flex; align-items: flex-start; gap: 9px; min-width: 0; padding: 9px 11px; border: 1px solid var(--line); border-radius: 9px;
  background: var(--paper); font: inherit; text-align: left; color: var(--ink); cursor: pointer;
}
.cqc-opt:hover { border-color: var(--azure-soft); }
/* 带预览的选项：外面一个框，上半是选项行、下半是预览；框的颜色跟着选中走 */
.cqc-optw { display: contents; }
.cqc-optw.pv { display: flex; flex-direction: column; min-width: 0; overflow: hidden; border: 1px solid var(--line); border-radius: 9px; background: var(--paper); }
.cqc-optw.pv:hover { border-color: var(--azure-soft); }
.cqc-optw.pv.on { border-color: var(--azure-ink); }
.cqc-optw.pv .cqc-opt { border: 0; border-radius: 0; background: none; }
.cqc-optw.pv.on .cqc-opt { background: var(--azure-wash); }
.cqc-optw.pv.on .cqc-pv { border-top-color: var(--azure-soft); }
.cqc-opt:disabled { cursor: default; opacity: .6; }
.cqc-opt.on { border-color: var(--azure-ink); background: var(--azure-wash); }
.cqc-q:focus:not(:focus-visible), .cqc-q.cqc-q-mouse:focus { outline: none; }
.cqc-box { flex: none; width: 14px; height: 14px; margin-top: 2px; border: 1.5px solid var(--ink-faint); border-radius: 50%; box-sizing: border-box; }
.cqc-opt.multi .cqc-box { border-radius: 4px; }
.cqc-opt.on .cqc-box { border: 4px solid var(--azure-ink); }
.cqc-opt.multi.on .cqc-box { border: 0; background: var(--azure-ink); -webkit-mask: url(/icons/wb/check.svg) center/contain no-repeat; mask: url(/icons/wb/check.svg) center/contain no-repeat; }
.cqc-opt-text { display: flex; flex-direction: column; gap: 2px; min-width: 0; font-size: 13px; line-height: 1.45; overflow-wrap: anywhere; }
.cqc-opt-text small { font-size: 11.5px; color: var(--ink-2); }
.cqc-free { display: flex; gap: 6px; min-width: 0; }
.cqc-input {
  flex: 1 1 auto; min-width: 0; padding: 7px 10px; border: 1px solid var(--line); border-radius: 7px; background: var(--paper);
  font: inherit; font-size: 13px; color: var(--ink);
}
.cqc-input:focus-visible { outline: 2px solid var(--azure-ink); outline-offset: 1px; }
.cqc-acts { display: flex; justify-content: flex-end; gap: 8px; flex-wrap: wrap; }
.cqc-primary {
  flex: none; padding: 6px 14px; border: 1px solid var(--azure-ink); border-radius: 8px; background: var(--azure-ink);
  font: inherit; font-size: 13px; font-weight: 600; color: var(--on-accent); cursor: pointer;
}
.cqc-primary:disabled { opacity: .45; cursor: not-allowed; }
.cqc-ghost { flex: none; padding: 6px 12px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); font: inherit; font-size: 13px; color: var(--ink); cursor: pointer; }
.cqc-ghost:disabled { opacity: .45; cursor: default; }
/* 没送出去、可以再试：常规次要字色 + 前置琥珀小点，不用红（与等你决定的卡一致） */
.cqc-fail { margin: 0; font-size: 12.5px; color: var(--ink-2); }
.cqc-fail::before { content: ""; display: inline-block; width: 7px; height: 7px; margin-right: 7px; border-radius: 50%; background: var(--gold); vertical-align: 1px; }
.cqc-chat {
  align-self: flex-start; padding: 2px 0; border: 0; background: none; font: inherit; font-size: 12.5px;
  color: var(--ink-2); text-decoration: underline; text-underline-offset: 3px; cursor: pointer;
}
.cqc-chat:hover { color: var(--ink); }
.cqc-review { margin: 0; padding: 0; list-style: none; display: grid; gap: 6px; }
/* 核对页：每一题上下排——题目在上、答案在下（略缩进），桌面与窄屏一样；左右两列会在题干很长时把答案挤成一字一行 */
.cqc-review li { display: grid; grid-template-columns: minmax(0, 1fr); gap: 2px; padding: 7px 10px; border-radius: 8px; background: var(--paper); font-size: 13px; }
.cqc-review li.missing .cqc-review-a { color: var(--gold-ink); }
.cqc-review-q { min-height: 28px; padding: 0; border: 0; background: none; font: inherit; font-size: 12px; color: var(--ink-2); text-align: left; cursor: pointer; overflow-wrap: anywhere; }
.cqc-review-a { min-width: 0; padding-left: 12px; color: var(--ink); overflow-wrap: anywhere; }
.cqc-review-closed { margin: 4px 0 0 22px; gap: 4px; }
.cqc-review-closed li { padding: 4px 10px; } /* 已提交后的摘要与核对页同一排法 */
.cqc-review-closed .cqc-review-q { min-height: 0; cursor: default; }
.cqc-done { display: flex; align-items: center; gap: 8px; min-width: 0; margin: 0; padding: 3px 0; font-size: 13px; color: var(--ink-2); }
.cqc-sent { flex-wrap: wrap; }
.cqc-filling { color: var(--ink-faint); font-size: 12px; }
.cqc-check { flex: none; width: 14px; height: 14px; background: var(--teal); -webkit-mask: url(/icons/wb/check.svg) center/contain no-repeat; mask: url(/icons/wb/check.svg) center/contain no-repeat; }
/* 还没有结论：不用对勾，免得看着像已经答完 */
.cqc-lost-dot { background: var(--gold); animation: none; }
.cqc-lost { flex-wrap: wrap; }
.cqc-pending { flex: none; width: 7px; height: 7px; margin: 0 3.5px; border-radius: 50%; background: var(--ink-faint); animation: cqc-pulse 1.4s ease-in-out infinite; }
@keyframes cqc-pulse { 50% { opacity: .35; } }
@media (prefers-reduced-motion: reduce) { .cqc-pending { animation: none; } }
.cqc-check-void { background: var(--ink-faint); -webkit-mask-image: url(/icons/wb/close.svg); mask-image: url(/icons/wb/close.svg); }
/* 这一轮结束时还没有回答：不是对勾也不是叉，一个空心圆，只说事实 */
.cqc-check-idle { width: 10px; height: 10px; margin: 0 2px; border: 1.5px solid var(--ink-faint); border-radius: 50%; box-sizing: border-box; background: none; -webkit-mask: none; mask: none; }
.cqc-label { flex: none; }
.cqc-sent .cqc-label { flex: 0 1 auto; min-width: 0; overflow-wrap: anywhere; }
.cqc-q1 { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink-faint); }
.cqc-a { flex: none; max-width: 40%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; padding: 1px 8px; border-radius: 999px; background: var(--paper-3); font-size: 12px; color: var(--ink); }
/* 答复待送达这一行：撤回按钮贴在最右，可点范围不小于 28px。 */
.cqc-reply .cqc-label { flex: 0 1 auto; }
.cqc-reply-a { margin: 0; font-size: 13px; line-height: 1.55; color: var(--ink); overflow-wrap: anywhere; }
.cqc-reply-a span { margin-right: 6px; color: var(--ink-2); }
.cqc-reply-foot { display: flex; align-items: center; justify-content: space-between; gap: 8px 12px; flex-wrap: wrap; min-width: 0; }
.cqc-reply-foot .cqc-fail { flex: 1 1 16em; min-width: 0; text-wrap: pretty; line-break: strict; }
.cqc-reply-foot .cqc-acts { align-items: center; margin-left: auto; }
.cqc-reply-foot .cqc-chat { align-self: center; min-height: 28px; }
.cqc-queued-hint { margin: -4px 0 0; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.cqc-more { flex: none; min-height: 28px; margin-left: auto; padding: 0 6px; border: 0; background: none; font: inherit; font-size: 12px; color: var(--azure-ink); cursor: pointer; }
</style>
