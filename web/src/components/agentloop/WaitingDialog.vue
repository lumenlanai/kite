<script setup lang="ts">
// 「等你决定」弹框（弹框规范；内容沿用的「等你决定」页）。
//
// 用户 2026-10-05 定：这件事不该是一页隐藏路由——点进去整页换掉，看完还得找回原来在看的地方。
// 现在它在当前页上弹出来：后面那一页的布局、筛选、滚动位置原样不动，关掉就回到原处。
// 入口仍是侧栏 / 顶栏 / 授权页 / 通知里那一条「等你决定 · N」；旧地址 /waiting 也落到这里。
//
// 账号运营发来、要你本人确认的事（汇流 DC-3）也是这一摞里的卡：数据由版本给（公网：adminOps store，网页自己从统一通知里读），
// 排在提问后面，画法与提问同一张 DecisionCard；「稍后」就是翻到下一张。
//
// 定位：store.focus 带 decision → 把那张待决卡标出来并滚到视野里；带 session → 停下来等你的那张卡，
// 不在等你的就直接打开那个会话（并关掉弹框）。
//
// 智能体想请你看一眼的页面作为一张页面卡插进同一个牌堆：翻页、「第 N 张，共 M 张」、
// 定位（focus 带 view）、左右键都与决策卡一致。排序：提问 → 停下来的会话 → 页面（停着等你的事优先）；
// 同类按时间——提问与会话沿用原顺序（等得最久的在前），页面新的在前（页面越旧越可能已经过时）。
// 页面卡上点「晚些再看」：这张移到牌堆末尾，这次打开页面期间不再自动翻回前面（见 stores/decisions.ts snoozeView）。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { useDecisionsStore } from '../../stores/decisions'
import { useAgentWorkStore } from '../../stores/agentWork'
import { useRouteDialogsStore } from '../../stores/routeDialogs'
import { decisionsHook, opsDeskHook } from '@lumenlanai/kite-web/hooks'
import DecisionCard from './DecisionCard.vue'
import WaitingSessionCard from './WaitingSessionCard.vue'
import ViewAskCard from './ViewAskCard.vue'
import { consoleOpensHere } from '../../util/mobileHandoff'
import { useOpenSession } from '../../composables/useOpenSession'
import { sessionTreeLabel } from '../../util/format'
import { t } from '../../i18n'
import { toast } from '../../composables/useToast'
import type { DecisionView } from '../../wire/events'

const route = useRoute()
const decisions = useDecisionsStore()
const agentWork = useAgentWorkStore()
const dialogs = useRouteDialogsStore()
const openSession = useOpenSession()

const dialogEl = ref<HTMLDialogElement | null>(null)
// Native showModal may mark its initial programmatic title focus as
// :focus-visible. Keep that focus, but show the title ring only after a key.
const keyboardNavigation = ref(false)

// 从行动概览打开时带着行动编号，只列这条行动的；弹框里「只看这条行动 · 看全部」可随时切换（只改这一次打开的范围）。
const scopeTask = ref(dialogs.focus.task ?? '')
const taskScope = ref(!!dialogs.focus.task)
watch(() => dialogs.openSeq, () => {
  scopeTask.value = dialogs.focus.task ?? ''
  taskScope.value = !!scopeTask.value
})
const scopedIds = computed(() => (taskScope.value ? new Set(agentWork.groups.find((g) => g.taskId === scopeTask.value)?.sessions.map((s) => s.id) ?? []) : null))
const inScope = (sessionId: string | undefined) => !scopedIds.value || (!!sessionId && scopedIds.value.has(sessionId))

// 只放认出了选项、能在这里一键作答的停顿；认不出的只做通知（会话列表的「等待输入」）。
const stopped = computed(() => agentWork.answerableSessions.filter((s) => inScope(s.id)))
const dispatcherOf = computed(() => {
  const map = new Map<string, string>()
  for (const g of agentWork.groups) for (const s of g.sessions) map.set(s.id, g.name)
  return map
})
// 想请你看的页面：新的在前；点过「晚些再看」的按点的先后排到最后。
const views = computed(() => {
  const later = decisions.snoozed
  const rank = (id: string) => later.indexOf(id)
  return decisions.views.filter((v) => inScope(v.sessionId)).sort((a, b) => {
    const ra = rank(a.id)
    const rb = rank(b.id)
    if (ra !== rb) return ra < 0 ? -1 : rb < 0 ? 1 : ra - rb
    return a.createdAt < b.createdAt ? 1 : -1
  })
})
// 提问在前，等你确认的运营操作接在后面（同一种卡）。
const cardInScope = (d: DecisionView) => d.taskId === scopeTask.value || inScope(d.sessionId)
// 版本可以再整理一遍这一摞（例如几张收成一张）；件数仍按 store 里真正等着的算。
const arrange = decisionsHook().useDeck?.()
const cards = computed(() => {
  const list = scopedIds.value ? decisions.deckCards.filter(cardInScope) : [...decisions.deckCards, ...(opsDeskHook()?.cards() ?? [])]
  return arrange?.(list, cardInScope) ?? list
})
const nothingWaiting = computed(() => !cards.value.length && !stopped.value.length && !views.value.length)
// 全部处理完就直接收起（等最后一张卡的离场动画走完），不再停在一页空白让用户再点关闭。
// 只在「本来有、处理到没有」时收：刚打开、数据还在路上时的空，不算处理完。
let hadWork = false
let autoCloseTimer: ReturnType<typeof setTimeout> | undefined
watch(nothingWaiting, (empty) => {
  if (!empty) { hadWork = true; clearTimeout(autoCloseTimer); return }
  if (hadWork) {
    hadWork = false
    autoCloseTimer = setTimeout(() => { if (nothingWaiting.value) close() }, 280)
  }
}, { immediate: true })
const showError = computed(() => decisions.loadFailed && !decisions.loading)

// 弹出与收起都有过渡（插单：决策卡的弹出和关闭要有动效）。收起时先挂上 closing 播放离场，等它真的播完再卸载；
// 离场一开始就退出模态：模态的 <dialog> 会让整页不可点，播动画那一会儿点导航会没反应。之后只是一层点不到的画面。
// 系统要求减少动态效果时 CSS 不给离场动画，getAnimations() 为空，直接关——不靠计时器猜动画多长。
const stageEl = ref<HTMLElement | null>(null)
const closing = ref(false)
async function close() {
  if (closing.value) return
  const stage = stageEl.value
  if (!stage || typeof stage.getAnimations !== 'function') {
    dialogs.close()
    return
  }
  closing.value = true
  const seq = dialogs.openSeq
  dialogEl.value?.close()
  dialogEl.value?.setAttribute('open', '')
  await nextTick()
  const leaving = stage.getAnimations()
  await Promise.all(leaving.map((a) => a.finished.catch(() => undefined)))
  closing.value = false
  // 离场还没播完又点开了：重新弹出，不跟着关掉。
  if (dialogs.active === 'waiting' && dialogs.openSeq !== seq) {
    dialogEl.value?.close()
    dialogEl.value?.showModal()
  } else dialogs.close()
}

// 答复后的结果（用户 2026-10-05 要求弹框里有反馈）：卡片在点下去的那一刻就收起（失败会放回并提示），
// 成功后弹一句「交给谁了」的浮层，免得卡片一闪没了、不知道答没答上。只在这个弹框打开期间监听。
// 牌堆级的提示一律走浮层，不插在标题与牌堆之间：提示出现、消失前后，标题与牌堆的位置都不变。
type Feedback =
  | { kind: 'answered' | 'dismissed' | 'opened' | 'skipped' | 'later'; name: string; n?: number }
  | { kind: 'answeredSession'; machine: string; agent: string }
function feedbackText(f: Feedback): string {
  if (f.kind === 'answeredSession') return t('waiting.feedback.answeredSession', { machine: f.machine, agent: f.agent })
  if (f.kind === 'answered') return t('waiting.feedback.answered', { name: f.name })
  if (f.kind === 'dismissed') return t('waiting.feedback.dismissed', { name: f.name })
  if (f.kind === 'opened') return t('inbox.feedback.opened', { title: f.name })
  if (f.kind === 'later') return t('inbox.feedback.later', { title: f.name, n: f.n ?? 0 })
  return t('inbox.feedback.skipped', { title: f.name })
}
function say(f: Feedback) {
  toast(feedbackText(f))
}
decisions.$onAction(({ name, args, after }) => {
  if (name !== 'answer' && name !== 'dismiss') return
  const id = String(args[0] ?? '')
  const d = decisions.items.find((x) => x.id === id)
  // 申请改达成条件的卡自己在原位显示结果，不再额外弹一句。
  if (d?.kind === 'criteria_change') return
  const raw = d?.asker?.name?.trim()
  // 与卡片上「谁问你」同一个叫法：会话发问时去掉冗余的工具名前缀。
  const who = !raw ? t('decision.fallbackAsker') : d?.asker.kind === 'session' ? sessionTreeLabel({ id: '', title: raw }) : raw
  after((ok) => {
    if (ok) say({ kind: name === 'answer' ? 'answered' : 'dismissed', name: who })
  })
})

// 页面打开 / 拿掉同样说一句结果：打开发生在新标签页里，回到这一页时要知道刚才那张去哪了。
decisions.$onAction(({ name, args, after }) => {
  if (name !== 'openView' && name !== 'skipView') return
  const a = args[0] as { title?: string; port: number } | undefined
  const title = a?.title?.trim() || t('debug.port', { port: a?.port ?? 0 })
  after((ok) => {
    if (ok) say({ kind: name === 'openView' ? 'opened' : 'skipped', name: title })
  })
})
// 队列取不到：一张牌都还没有时，在牌堆的位置显示错误态（替换牌堆本身，见模板）；手里已有牌时只是刷新失败，弹浮层、可重试。
watch(showError, (failed) => {
  if (failed && !nothingWaiting.value) toast(t('decision.queue.loadFailed'), 6000, 'error', { label: t('decision.queue.retry'), run: () => void decisions.load() })
}, { immediate: true })
// 对端还不能显示页面请求：打开弹框时（或之后变成这样）弹一句说明。
watch(() => decisions.viewsUnsupported, (unsupported) => {
  if (unsupported) toast(t('inbox.views.unsupported'))
}, { immediate: true })
// 牌堆里全是页面时，标题不借「等你决定」的分量。
const onlyViews = computed(() => !cards.value.length && !stopped.value.length && views.value.length > 0)

// 打开一个会话就是要去看它：弹框随之收起，不挡在终端前面（卡片上的「打开终端」会告诉弹框）。
// 换页（路由 path 变了）同理；只改 query 的那种（例如抹掉深链意图）不算离开。
// 首页占位分流到落点也不算：冷启动打开「等你决定」深链时弹框先在首页开，机器列表到了才换到会话页 / 设备页。
let startPath = route?.path
let atHome = route?.name === 'home'
watch(
  () => route?.path,
  (p) => {
    if (p === startPath) return
    if (atHome) {
      startPath = p
      atHome = route?.name === 'home'
      return
    }
    close()
  },
)

let recheck: ReturnType<typeof setInterval> | undefined
onMounted(() => {
  // 打开时总对一次，开着时隔一会儿再对一次：别处处理掉的、新来的，就算推送漏了也会跟上。
  if (!decisions.loading) void decisions.load()
  recheck = setInterval(() => {
    if (document.visibilityState === 'visible' && !decisions.loading && !decisions.loadFailed) void decisions.load()
  }, 10_000)
  const el = dialogEl.value
  // happy-dom / 老浏览器没有 showModal：退回 open 属性，至少内容可见、可关。
  if (el && typeof el.showModal === 'function') {
    if (!el.open) el.showModal()
  } else if (el) el.setAttribute('open', '')
})
onBeforeUnmount(() => {
  clearTimeout(autoCloseTimer)
  clearInterval(recheck)
  const el = dialogEl.value
  if (el?.open && typeof el.close === 'function') el.close()
})

// 一摞牌：提问在前、停下来的会话在后，顶上一张完整可操作，后面露出两层牌边。
// 换牌带翻牌动效（下一张向左翻走、新牌从右翻进来；上一张反过来）；答复后那张离开，下一张自动翻上来。
type DeckItem =
  | { kind: 'decision'; key: string; decision: (typeof cards.value)[number] }
  | { kind: 'session'; key: string; session: (typeof stopped.value)[number] }
  | { kind: 'view'; key: string; view: (typeof views.value)[number] }
const deck = computed<DeckItem[]>(() => [
  ...cards.value.map((d) => ({ kind: 'decision' as const, key: `d:${d.id}`, decision: d })),
  ...stopped.value.map((s) => ({ kind: 'session' as const, key: `s:${s.id}`, session: s })),
  ...views.value.map((v) => ({ kind: 'view' as const, key: `v:${v.id}`, view: v })),
])
const index = ref(0)
const direction = ref<'next' | 'prev' | 'later'>('next')
const current = computed(() => deck.value[index.value])
const behind = computed(() => Math.min(2, Math.max(0, deck.value.length - index.value - 1)))
// 牌堆变了时，跟着「顶上这张是哪件事」走，而不是跟着位置序号：
// 弹框开着时又来了一件、排在前面，顶上的牌不能被换掉（正在写的答复会丢）；
// 顶上这张没了（答复 / 撤下 / 会话不再等你），停在原位置让下一张翻上来，到底了退回最后一张。
let topKey = ''
watch(
  () => deck.value.map((x) => x.key),
  (keys) => {
    // 提问还没加载完时（停下来的会话往往先到），不跟着顶上那张走：等全部到齐，从第一张开始。
    if (!decisions.loaded) {
      index.value = 0
      topKey = keys[0] ?? ''
      return
    }
    const at = topKey ? keys.indexOf(topKey) : -1
    if (at >= 0) index.value = at
    else {
      direction.value = 'next'
      index.value = Math.min(index.value, Math.max(0, keys.length - 1))
    }
    topKey = keys[index.value] ?? ''
  },
)
watch(index, (i) => {
  topKey = deck.value[i]?.key ?? ''
})
// 提问加载完成的那一刻：如果还没被深链或用户翻动过，回到第一张。
watch(
  () => decisions.loaded,
  (loaded) => {
    if (loaded && !handled && index.value !== 0) index.value = 0
  },
)
// 「晚些再看」：顶上换成它后面那一张（像翻到下一张一样），它自己排到最后。
// 它本来就是最后一张时，翻回第一张。只剩它一张时不给这个按钮。
// 观感上要一眼看出「还在、只是放到后面」：
//   - 动效与回收不同：回收是甩出牌堆；这里是这张抬起后塞回背后那叠牌底下（wd-draw-later）；
//   - 弹一句「已放到最后（第 N 张）」的浮层，「第几张，共几张」闪一下，让人看到总数没变；
//   - 翻到它时卡上标着「已放到最后」。
const laterPulse = ref(0)
function snooze(id: string) {
  const next = deck.value[index.value + 1] ?? deck.value[0]
  const v = decisions.views.find((x) => x.id === id)
  if (next && next.key !== `v:${id}`) {
    direction.value = 'later'
    topKey = next.key
  }
  decisions.snoozeView(id)
  say({ kind: 'later', name: v?.title?.trim() || t('debug.port', { port: v?.port ?? 0 }), n: deck.value.length })
  laterPulse.value++
  // 按钮随这张牌一起离开：焦点交给新的顶牌，左右键接着能用。
  void nextTick(() => (dialogEl.value?.querySelector('[data-testid=waiting-deck-top]:not([class*="leave"]) [tabindex="0"]') as HTMLElement | null)?.focus())
}
const canSnooze = computed(() => deck.value.length > 1)
function go(step: 1 | -1) {
  const next = index.value + step
  if (next < 0 || next >= deck.value.length) return
  direction.value = step > 0 ? 'next' : 'prev'
  index.value = next
}
// 左右方向键换牌；正在输入答复时不抢键。
function onKeydown(e: KeyboardEvent) {
  const el = e.target as HTMLElement | null
  if (el && (el.tagName === 'TEXTAREA' || el.tagName === 'INPUT' || el.isContentEditable)) return
  if (e.key === 'ArrowRight') {
    e.preventDefault()
    go(1)
  } else if (e.key === 'ArrowLeft') {
    e.preventDefault()
    go(-1)
  }
}

// 深链定位：数据可能晚于弹框到达，所以跟着数据一起看；每次打开、每个目标只定位一次。
// 牌堆里没有滚动这回事：把那张牌翻到最上面。
const highlighted = ref<string | null>(null)
let handled = ''
async function focusTarget() {
  const { decision = '', session = '', view = '' } = dialogs.focus
  const target = decision ? `${dialogs.openSeq}:d:${decision}` : session ? `${dialogs.openSeq}:s:${session}` : view ? `${dialogs.openSeq}:v:${view}` : ''
  if (!target || target === handled) return
  let at = -1
  if (decision) at = deck.value.findIndex((x) => x.key === `d:${decision}`)
  if (at < 0 && view) at = deck.value.findIndex((x) => x.key === `v:${view}`)
  if (at < 0 && session) at = deck.value.findIndex((x) => x.key === `s:${session}`)
  if (at >= 0) {
    handled = target
    if (decision) highlighted.value = decision
    else if (view) highlighted.value = view
    index.value = at
    await nextTick()
    return
  }
  if (session && agentWork.groupOf(session)) {
    handled = target
    if (!consoleOpensHere()) return // 手机上没有会话页可去：留在牌堆
    openSession(session)
    close()
  }
}
watch(
  () => [dialogs.openSeq, dialogs.focus.decision, dialogs.focus.session, dialogs.focus.view, cards.value.map((d) => d.id).join(), agentWork.dispatched.length, views.value.length],
  () => void focusTarget(),
  { immediate: true },
)
// 牌堆把一张页面请求翻到顶上（打开弹框时它就在顶上、翻页翻到它、窄屏深链打开都算）：告诉 relay 提醒已出现在屏幕上。
// 要等提问加载完、深链定位完（顶上那张不再换）才判，免得把一闪而过的第一张当成「看到了」；
// 页面在后台不发，转到前台再判；服务端已经记过的不会再发。
function reportTopView() {
  const top = current.value
  if (!decisions.loaded || top?.kind !== 'view') return
  decisions.reportShown(top.view.id)
}
// 放到渲染之后再判（flush: post）：此时深链定位、提问加载后的归位都已落定，顶上那张才是真的显示在屏幕上的那张。
watch(() => [current.value?.key, decisions.loaded], reportTopView, { immediate: true, flush: 'post' })
function onVisible() {
  if (document.visibilityState === 'visible') reportTopView()
}
onMounted(() => document.addEventListener('visibilitychange', onVisible))
onBeforeUnmount(() => document.removeEventListener('visibilitychange', onVisible))
</script>

<template>
  <Teleport to="body">
    <!-- 标题、张数、关闭与牌堆沿用原设计，待看卡上方不加提示条。 -->
    <dialog
      ref="dialogEl"
      class="wd"
      :class="{ closing, 'wd-keyboard': keyboardNavigation }"
      :inert="closing || undefined"
      aria-labelledby="waiting-dialog-title"
      data-testid="waiting-dialog"
      @cancel.prevent="close"
      @click.self="close"
      @keydown.capture="keyboardNavigation = true"
      @pointerdown.capture="keyboardNavigation = false"
    >
      <div ref="stageEl" class="wd-stage" data-testid="waiting-view" @keydown="onKeydown" @click.self="close">
        <header class="wd-head">
          <h2 id="waiting-dialog-title" class="wd-title">
            {{ onlyViews ? t('inbox.views.title') : t('decision.queue.title') }}
            <span v-if="deck.length" :key="`pos-${laterPulse}`" class="wd-pos" :class="{ pulse: laterPulse > 0 }" aria-live="polite" data-testid="waiting-deck-position">{{ t('waiting.deck.position', { i: index + 1, n: deck.length }) }}</span>
          </h2>
          <button
            v-if="scopeTask"
            type="button"
            class="wd-scope"
            data-testid="waiting-scope-toggle"
            :aria-pressed="taskScope"
            @click="taskScope = !taskScope"
          >{{ taskScope ? t('waiting.scope.all') : t('waiting.scope.only') }}</button>
          <button
            type="button"
            class="wd-x"
            data-testid="waiting-dialog-close"
            :aria-label="t('common.close')"
            :title="t('common.close')"
            @click="close"
          >✕</button>
        </header>

        <div v-if="showError && nothingWaiting" class="wd-empty" role="status" data-testid="waiting-queue-error">
          {{ t('decision.queue.loadFailed') }}
          <button type="button" class="wd-retry" @click="decisions.load()">{{ t('decision.queue.retry') }}</button>
        </div>
        <div v-else-if="nothingWaiting" class="wd-empty" data-testid="waiting-empty">{{ t('waiting.empty') }}</div>

        <div v-if="current" class="wd-deck" :class="{ 'wd-review': current.kind === 'view' }" data-testid="waiting-deck">
          <button
            type="button"
            class="wd-arrow prev"
            :disabled="index === 0"
            :aria-label="t('waiting.deck.prev')"
            :title="t('waiting.deck.prev')"
            data-testid="waiting-deck-prev"
            @click="go(-1)"
          >‹</button>

          <div class="wd-pile">
            <!-- 牌堆里还没翻到的牌：错落、微斜，像一叠扑克。点一下抽下一张。 -->
            <button
              v-for="n in behind"
              :key="`back-${n}`"
              type="button"
              class="wd-back kd-layer"
              :class="`depth-${n}`"
              :aria-label="t('waiting.deck.peek')"
              :tabindex="n === 1 ? 0 : -1"
              :data-testid="`waiting-deck-back-${n}`"
              @click="go(1)"
            ></button>
            <TransitionGroup :name="`wd-draw-${direction}`">
              <div :key="current.key" class="wd-slot" data-testid="waiting-deck-top">
                <DecisionCard
                  v-if="current.kind === 'decision'"
                  :decision="current.decision"
                  :data-decision-id="current.decision.id"
                  :class="{ 'wd-hl': highlighted === current.decision.id }"
                />
                <ViewAskCard
                  v-else-if="current.kind === 'view'"
                  :ask="current.view"
                  :can-snooze="canSnooze"
                  :later="decisions.snoozed.includes(current.view.id)"
                  :class="{ 'wd-hl view': highlighted === current.view.id }"
                  @snooze="snooze(current.view.id)"
                />
                <WaitingSessionCard
                  v-else
                  :session="current.session"
                  :dispatcher="dispatcherOf.get(current.session.id)"
                  @opened="close"
                  @picked="(who) => say({ kind: 'answeredSession', ...who })"
                />
              </div>
            </TransitionGroup>
          </div>

          <button
            type="button"
            class="wd-arrow next"
            :disabled="index >= deck.length - 1"
            :aria-label="t('waiting.deck.next')"
            :title="t('waiting.deck.next')"
            data-testid="waiting-deck-next"
            @click="go(1)"
          >›</button>
        </div>
      </div>
    </dialog>
  </Teleport>
</template>

<style scoped>
/* 没有外框的牌桌：原生 <dialog> 只负责顶层、焦点圈定与 Esc；它本身透明，牌直接摆在遮罩上。 */
.wd {
  box-sizing: border-box;
  width: min(620px, 100vw);
  max-width: none;
  max-height: 100dvh;
  margin: auto;
  padding: 0;
  border: 0;
  background: transparent;
  color: var(--ink);
  overflow: visible;
}
.wd::backdrop {
  background: var(--float-scrim);
  backdrop-filter: blur(var(--float-scrim-blur));
  animation: kite-fade-in 0.2s ease both;
}
.wd:not(.wd-keyboard) :deep(.vc-title:focus-visible) {
  box-shadow: none;
}
/* 弹出：牌桌从略低处浮起、淡入（与其它弹框同一套 pop 写法）；收起：反向沉下、淡出，播完再卸载。 */
.wd.closing .wd-stage {
  animation: kite-pop-out 0.18s cubic-bezier(0.4, 0, 1, 1) both;
}
/* 收起时已不是模态，浏览器的遮罩随之没了：由这一层接着淡出，整层点不到。 */
.wd.closing {
  position: fixed;
  inset: 0;
  z-index: 1000;
  height: fit-content;
  pointer-events: none;
}
.wd.closing::before {
  content: '';
  position: fixed;
  inset: 0;
  z-index: -1;
  background: var(--float-scrim);
  backdrop-filter: blur(var(--float-scrim-blur));
  animation: kite-fade-out 0.18s ease-in both;
}
.wd-stage {
  animation: kite-pop-in 0.26s cubic-bezier(0.22, 1, 0.36, 1) both;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 14px;
  padding: 16px 16px 28px;
}
/* 减少动态效果：必须写在上面几条动画之后——同样的优先级，后写的才算数。 */
@media (prefers-reduced-motion: reduce) {
  .wd::backdrop,
  .wd-stage,
  .wd.closing .wd-stage,
  .wd.closing::before {
    animation: none;
  }
}
/* 浮在牌堆上方的标题：遮罩在亮暗两态下都是深色，字一律用浅色。 */
.wd-head {
  display: flex;
  align-items: center;
  gap: 12px;
  width: min(440px, 100%);
}
.wd-title {
  flex: 1 1 auto;
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 4px 12px;
  min-width: 0;
  margin: 0;
  font-size: 17px;
  font-weight: 600;
  color: var(--on-float);
}
.wd-pos {
  font-size: 13px;
  font-weight: 500;
  color: var(--on-float-2);
  font-variant-numeric: tabular-nums;
}
.wd-scope {
  flex: none;
  padding: 4px 10px;
  border: 1px solid rgba(255, 255, 255, 0.28);
  border-radius: 999px;
  background: transparent;
  color: rgba(255, 255, 255, 0.86);
  font: inherit;
  font-size: 12.5px;
  cursor: pointer;
}
.wd-scope:hover {
  background: rgba(255, 255, 255, 0.16);
}
.wd-x {
  flex: none;
  width: 32px;
  height: 32px;
  display: inline-grid;
  place-items: center;
  font-size: 14px;
  line-height: 1;
  color: var(--on-float-ctl);
  background: var(--on-float-ctl-bg);
  border: 1px solid var(--on-float-ctl-line);
  border-radius: 50%;
  cursor: pointer;
}
.wd-x:hover {
  color: #fff;
  background: rgba(255, 255, 255, 0.16);
}
/* 「晚些再看」之后：张数闪一下——总数没变，它还在。 */
.wd-pos.pulse {
  animation: wd-pos-pulse 1.2s ease-out 1;
  border-radius: 6px;
}
@keyframes wd-pos-pulse {
  0%, 100% { color: rgba(244, 247, 250, 0.72); background: transparent; }
  20%, 60% { color: #fff; background: rgba(255, 255, 255, 0.16); }
}
.wd-retry {
  font: inherit;
  color: var(--azure-ink);
  background: none;
  border: 0;
  padding: 0 0 0 6px;
  cursor: pointer;
  text-decoration: underline;
}
.wd-empty {
  box-sizing: border-box;
  width: min(440px, 100%);
  padding: 40px 24px;
  border-radius: 16px;
  background: var(--paper-2);
  color: var(--ink-2);
  font-size: 14px;
  text-align: center;
  box-shadow: 0 18px 40px -18px rgba(0, 0, 0, 0.5);
}

/* ---------- 牌堆 ---------- */
.wd-deck {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 18px;
  width: 100%;
}
.wd-pile {
  position: relative;
  flex: none;
  width: min(440px, calc(100vw - 120px));
  /* 每张牌一样大；矮屏收一点，但放得下问题 + 三个选项 + 答复框。 */
  height: clamp(340px, calc(100dvh - 200px), 430px);
}
.wd-slot {
  position: absolute;
  inset: 0;
  z-index: 3;
  border-radius: 14px;
  box-shadow: 0 22px 44px -18px rgba(0, 0, 0, 0.6);
  transform-origin: 50% 90%;
}
.wd-back {
  position: absolute;
  inset: 0;
  padding: 0;
  cursor: pointer;
}
.wd-back.depth-1:hover,
.wd-back.depth-1:focus-visible {
  transform: translate(12px, 9px) rotate(4deg);
  outline: none;
  border-color: var(--ask-accent);
}
.wd-hl {
  box-shadow: 0 0 0 2px var(--ask-dot);
}
.wd-hl.view {
  box-shadow: 0 0 0 2px var(--azure);
}

/* 抽牌：下一张——顶上这张被抽走、甩向左上并旋转着淡出，下一张从牌堆里升起摆正；
   上一张反过来——当前这张落回牌堆，上一张从左上飞回牌堆顶。两张同时动，没有空档。 */
.wd-draw-next-leave-active,
.wd-draw-prev-leave-active {
  position: absolute;
  inset: 0;
  z-index: 4;
  transition: transform 0.32s cubic-bezier(0.5, 0, 0.75, 0.3), opacity 0.32s ease-in;
}
.wd-draw-next-enter-active,
.wd-draw-prev-enter-active {
  transition: transform 0.34s cubic-bezier(0.2, 0.8, 0.3, 1), opacity 0.2s ease-out;
}
.wd-draw-next-leave-to {
  transform: translate(-115%, -40px) rotate(-16deg);
  opacity: 0;
}
.wd-draw-next-enter-from {
  transform: translate(7px, 7px) rotate(2.4deg) scale(0.985);
  opacity: 0.6;
}
.wd-draw-prev-leave-active {
  z-index: 2;
}
.wd-draw-prev-leave-to {
  transform: translate(7px, 7px) rotate(2.4deg) scale(0.985);
  opacity: 0;
}
.wd-draw-prev-enter-active {
  z-index: 5;
}
.wd-draw-prev-enter-from {
  transform: translate(-115%, -40px) rotate(-16deg);
  opacity: 0;
}
/* 晚些再看：顶上这张抬起、向右滑出一半，再塞回背后那叠牌底下（停在第二层牌的位置、压在最底下），
   下一张照常从牌堆里升起。和回收（甩出牌堆、淡出）一眼能分开：它没有离开牌堆。 */
.wd-draw-later-leave-active {
  position: absolute;
  inset: 0;
  animation: wd-tuck 0.62s cubic-bezier(0.45, 0, 0.25, 1) both;
}
.wd-draw-later-enter-active {
  transition: transform 0.34s 0.22s cubic-bezier(0.2, 0.8, 0.3, 1), opacity 0.2s 0.22s ease-out;
}
.wd-draw-later-enter-from {
  transform: translate(7px, 7px) rotate(2.4deg) scale(0.985);
  opacity: 0.6;
}
@keyframes wd-tuck {
  0% { transform: none; z-index: 6; }
  45% { transform: translate(58%, -22px) rotate(7deg) scale(0.97); z-index: 6; }
  55% { z-index: 0; }
  100% { transform: translate(9px, 12px) rotate(3deg) scale(0.97); z-index: 0; }
}
@media (prefers-reduced-motion: reduce) {
  .wd-pos.pulse {
    animation: none;
    color: #fff;
  }
  .wd-draw-later-leave-active {
    animation: none;
    transition: opacity 0.2s linear;
  }
  .wd-draw-later-leave-to {
    opacity: 0;
  }
  .wd-draw-later-enter-active {
    transition: opacity 0.2s 0.1s linear;
  }
  .wd-draw-later-enter-from {
    transform: none;
    opacity: 0;
  }
  .wd-draw-next-leave-active,
  .wd-draw-prev-leave-active,
  .wd-draw-next-enter-active,
  .wd-draw-prev-enter-active {
    transition: opacity 0.12s linear;
  }
  .wd-draw-next-leave-to,
  .wd-draw-next-enter-from,
  .wd-draw-prev-leave-to,
  .wd-draw-prev-enter-from {
    transform: none;
    opacity: 0;
  }
  .wd-back {
    transition: none;
  }
}

/* 牌堆两侧的箭头 */
.wd-review > .wd-arrow {
  position: relative;
  z-index: 6;
}
.wd-arrow {
  flex: none;
  width: 38px;
  height: 38px;
  display: inline-grid;
  place-items: center;
  font: inherit;
  font-size: 22px;
  line-height: 1;
  color: rgba(244, 247, 250, 0.85);
  background: rgba(255, 255, 255, 0.08);
  border: 1px solid rgba(255, 255, 255, 0.18);
  border-radius: 50%;
  cursor: pointer;
  transition: background 0.12s, color 0.12s, opacity 0.12s;
}
.wd-arrow:hover:not(:disabled),
.wd-arrow:focus-visible {
  color: #fff;
  background: rgba(255, 255, 255, 0.18);
  outline: none;
}
.wd-arrow:disabled {
  opacity: 0.25;
  cursor: default;
}
@media (max-width: 560px) {
  .wd-deck { gap: 8px; }
  .wd-arrow { width: 32px; height: 32px; font-size: 19px; }
  .wd-pile { width: calc(100vw - 96px); }
}
</style>
