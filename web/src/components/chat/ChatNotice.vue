<script setup lang="ts">
// 云鸢替用户送进会话的话（云鸢提醒、行动续接、分路开工、任务交接，以及别的会话——主持、成员——发来的话）：
// 不是用户亲手写的，也不是智能体的回复，所以不画成气泡：靠左、没有底色，行首一枚小标签说清是谁送的、送的是什么。
// 认它靠送达来源（条目的发送者种类与类别，经配对账本落盘），不靠正文怎么开头；这里只负责把正文开头已有的标签去掉，免得和行首重复。
//  - 提醒：默认只露一句摘要，点开看全文；
//  - 其余：不长就整段按 Markdown 排好；长（超过约 6 行或 400 字）默认收起成首段，点「展开全部」看全部，再点收回。
// 原始 HTML 不渲染（来源不一定可信，只要 Markdown 的版式）。
import { computed, inject, nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { routerKey } from 'vue-router'
import { interpolate, locale } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import type { NoticeRef } from '../../wire/events'
import { deliveryStateText, deliveryTone } from './chatDeliveryText'
import { firstParagraph, isLongSent, noticeBody, noticeSummary } from './chatNoticeText'
import { drawnRefs, MAX_SHOWN_REFS } from './chatNoticeRefs'
import { codexQuestionReplyText } from './codexQuestionReplyText'
import { AUTO_CONTINUE, type ChatEntry } from './chatTypes'

type Sender = Extract<ChatEntry, { kind: 'user' }>['sender']
const props = defineProps<{ text: string; sender: Sender; delivery?: Extract<ChatEntry, { kind: 'user' }>['delivery']; refs?: NoticeRef[] }>()
const words = computed(() => chatMessages[locale.value])
const open = ref(false)

// 类别：云鸢送的话带着服务端给的类别；别的会话发来的话按角色 / 名称说。
const cls = computed(() => (props.sender.kind === 'system' ? (props.sender.class ?? 'notice') : 'session'))
const label = computed(() => {
  switch (cls.value) {
    case 'resume': return words.value.sentResume
    case 'dispatch': return words.value.sentDispatch
    case 'handoff': return words.value.sentHandoff
    case 'notice': return words.value.noticeLabel
    case AUTO_CONTINUE: return words.value.sentAutoContinue
  }
  // 别的会话发来的：只说来源会话的名称或角色，没有可读名称就按角色说，绝不显示账号编号。
  const { name, role } = props.sender
  const n = name.trim()
  if (role === 'host') return words.value.fromHost
  if (n) return interpolate(words.value.fromSession, { name: n })
  if (role === 'member') return words.value.fromMember
  return words.value.fromOtherSession
})

// 显示用的正文：提问卡点选后代发的作答显示成「题目 → 答案」，其余原样。
const displayText = computed(() => codexQuestionReplyText(props.text))
const body = computed(() => noticeBody(displayText.value))
const summary = computed(() => noticeSummary(displayText.value))
const long = computed(() => isLongSent(displayText.value))
const isNotice = computed(() => cls.value === 'notice' || cls.value === AUTO_CONTINUE)

// 提醒的摘要在一行里放不下（窄屏、长摘要）时被省略号截掉：这时哪怕正文就是这一句，也要能点开看全。按实际排版量，不按字数猜。
const sumEl = ref<HTMLElement | null>(null)
const overflowing = ref(false)
let ro: ResizeObserver | null = null
function measure() {
  const el = sumEl.value
  overflowing.value = !!el && el.scrollWidth > el.clientWidth + 1
}
onMounted(() => {
  void nextTick(measure)
  if (typeof ResizeObserver !== 'undefined' && sumEl.value) {
    ro = new ResizeObserver(measure)
    ro.observe(sumEl.value)
  }
})
onBeforeUnmount(() => ro?.disconnect())
// 提醒：正文比摘要多、或摘要被截断时才出展开按钮。其余：长才出。
const expandable = computed(() => (isNotice.value ? body.value.trim() !== summary.value.trim() || overflowing.value : long.value))
// 其余类别收起时露首段；首段就是全文时（没有空行的一整段长文）也照样收起，由样式限高。
const shown = computed(() => (open.value || !long.value ? body.value : firstParagraph(displayText.value)))
const stateText = computed(() => deliveryStateText(locale.value, props.delivery, {}))

// 通知背后的编号：正文不写，画成标签行下面的小标签。收起时也显示；超过 4 个收成「另 N 个」，点开后全部显示。
const router = inject(routerKey, null)
const refsOpen = ref(false)
const allRefs = computed(() => drawnRefs(words.value, props.refs))
const shownRefs = computed(() => (refsOpen.value ? allRefs.value : allRefs.value.slice(0, MAX_SHOWN_REFS)))
const hiddenRefs = computed(() => allRefs.value.length - shownRefs.value.length)
function go(path: string) {
  if (path) void router?.push(path)
}
</script>

<template>
  <div class="cno" :class="`cls-${cls}`" data-testid="chat-notice" :data-class="cls" :data-open="open">
    <button v-if="isNotice" type="button" class="cno-row" :disabled="!expandable" :aria-expanded="expandable ? open : undefined" data-testid="chat-notice-row" @click="open = !open">
      <i class="wb-ico cno-ic" style="--src: url(/icons/chat/notice.svg)" aria-hidden="true"></i>
      <span class="cno-label" data-testid="chat-notice-label" :title="label">{{ label }}</span>
      <span v-if="summary" ref="sumEl" class="cno-sum" data-testid="chat-notice-summary">{{ summary }}</span>
      <span v-if="expandable" class="cno-more" data-testid="chat-notice-toggle">{{ open ? words.noticeLess : words.noticeMore }}</span>
    </button>
    <div v-else class="cno-row cno-head" data-testid="chat-notice-row">
      <i class="wb-ico cno-ic" style="--src: url(/icons/chat/notice.svg)" aria-hidden="true"></i>
      <span class="cno-label" data-testid="chat-notice-label" :title="label">{{ label }}</span>
    </div>
    <!-- 通知背后的编号：标签行下面单独一行小标签，收起时也在；游标类不画。 -->
    <div v-if="allRefs.length" class="cno-refs" role="group" :aria-label="words.noticeRefsAria" data-testid="chat-notice-refs">
      <button v-for="r in shownRefs" :key="r.key" type="button" class="md-path ok cno-ref" :disabled="!r.path" :title="r.text" :aria-label="`${words.noticeRefOpenTitle} ${r.text}`" :data-kind="r.kind" data-testid="chat-notice-ref" @click="go(r.path)">
        <i class="md-path-ic" aria-hidden="true" :style="{ '--src': `url(${r.icon})` }"></i>
        <span class="md-path-name">{{ r.text }}</span>
      </button>
      <button v-if="hiddenRefs > 0" type="button" class="cno-refs-more" data-testid="chat-notice-refs-more" @click="refsOpen = true">{{ interpolate(words.noticeRefMore, { n: hiddenRefs }) }}</button>
    </div>
    <p v-if="isNotice && open && expandable" class="cno-body" data-testid="chat-notice-body">{{ body }}</p>

    <template v-if="!isNotice">
      <div class="cno-text" :class="{ folded: long && !open }" data-testid="chat-notice-text">
        <MarkdownRenderer :text="shown" variant="chat" no-html />
      </div>
      <button v-if="expandable" type="button" class="cno-toggle" :aria-expanded="open" data-testid="chat-notice-toggle" @click="open = !open">
        {{ open ? words.noticeLess : words.noticeMore }}
      </button>
    </template>
    <p v-if="stateText" class="cno-state" :class="deliveryTone(delivery)" role="status" data-testid="chat-notice-state">{{ stateText }}</p>
  </div>
</template>

<style scoped>
.cno { min-width: 0; margin: 6px 0; color: var(--ink-faint); }
.cno-row {
  display: flex; align-items: center; gap: 8px; width: 100%; min-width: 0; min-height: 32px; padding: 4px 10px; box-sizing: border-box;
  border: 1px dashed var(--line); border-radius: 8px; background: none; font: inherit; font-size: 12.5px; line-height: 1.5; color: inherit; text-align: left;
}
.cno-head { width: auto; max-width: 100%; }
button.cno-row:not(:disabled) { cursor: pointer; }
button.cno-row:not(:disabled):hover { border-color: var(--ink-faint); }
button.cno-row:disabled { cursor: default; }
button.cno-row:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.cno-ic { width: 13px; height: 13px; }
/* 来源名是分路名称，可能很长：在行内收成一行、尾部省略，全名放 title 里。 */
.cno-label { flex: 0 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-weight: 600; color: var(--ink-2); }
/* 云鸢自己的固定标签（提醒 / 续接 / 自动续上…）整句显示，被挤的是右边的摘要；只有来源会话的名字才在行内收成省略号。 */
.cno:not(.cls-session) .cno-label { flex: none; }
.cno-sum { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.cno-more { flex: none; margin-left: auto; color: var(--ink-2); }
.cno-body { margin: 6px 0 0; padding: 0 10px; font-size: 12.5px; line-height: 1.65; white-space: pre-wrap; overflow-wrap: anywhere; }
/* 其余类别：标签下面是排好版的正文，左边一道细线把它和智能体的回复分开；收起时只露首段（至多四行），再用限高兜底。 */
.cno-text {
  position: relative; margin: 6px 0 0 6px; padding: 0 0 0 12px; border-left: 2px solid var(--line); color: var(--ink-2);
  font-size: 13.5px; line-height: 1.65; overflow-wrap: anywhere; min-width: 0;
}
.cno-text.folded { max-height: 7.2em; overflow: hidden; }
.cno-text :deep(.markdown-body) { font-size: inherit; color: inherit; }
.cno-text :deep(.markdown-body > :first-child) { margin-top: 0; }
.cno-text :deep(.markdown-body > :last-child) { margin-bottom: 0; }
.cno-text :deep(pre) { max-width: 100%; overflow-x: auto; }
.cno-toggle {
  /* 点按范围 ≥28px 高 */
  min-height: 28px; margin: 2px 0 0 18px; padding: 4px 8px; border: none; background: none; font: inherit; font-size: 12.5px; color: var(--azure-ink);
  text-decoration: underline; text-underline-offset: 3px; cursor: pointer;
}
.cno-toggle:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
/* 通知背后的编号：标签行下面单独一行小卡，窄屏换行；样式沿用文件小卡（workbench.css 的 .md-path.ok），这里只放大点按范围、允许名字在行内收成省略号。 */
.cno-refs { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; min-width: 0; margin: 6px 0 0; padding: 0 10px; }
.cno-ref.md-path.ok { height: auto; min-height: 28px; margin: 0; padding: 4px 10px 4px 8px; box-sizing: border-box; }
.cno-ref.md-path.ok:disabled { cursor: default; opacity: .6; }
.cno-refs-more { min-height: 28px; padding: 4px 8px; border: none; background: none; font: inherit; font-size: 12.5px; color: var(--azure-ink); text-decoration: underline; text-underline-offset: 3px; cursor: pointer; }
.cno-refs-more:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.cno-state { margin: 4px 0 0 18px; font-size: 12px; color: var(--ink-faint); }
.cno-state.wait { color: var(--gold-ink); }
.cno-state.warn { color: var(--verm-ink); }
</style>
