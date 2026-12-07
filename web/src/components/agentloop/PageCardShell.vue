<script setup lang="ts">
// 「页面卡」的壳：智能体请你看的页面，不论是等你看、已打开还是已结束，都是同一张卡——
// 卡头一行「谁请你看 · 状态小标签 · 时间」，标题与说明，浏览器样式的地址栏 + 预览区，底部动作行。
// 牌堆里的那张（ViewAskCard）和「调试」页的三种状态（ViewAskCard / DebugPageCard）都套这个壳，
// 状态之间只差卡头的小标签、底部放什么，外观不另写一套。
import { computed } from 'vue'
import { vFullText } from '../../directives/fullText'
import { t } from '../../i18n'
import type { ReviewFocus } from '../../wire/events'

const props = defineProps<{
  /** 卡头第一句，如「codex 想请你看一眼」。 */
  asker: string
  /** 卡头第一句悬停时的完整来源，如「书房电脑 上的 codex」。 */
  askerFull?: string
  title: string
  /** 一句话说明：显示在预览区里（不是卡头下面）。 */
  note?: string
  /** 评审重点：显示在预览区里，没有或没有条目就不画这一段。 */
  focus?: ReviewFocus
  /** 带路径的重点条目能点进那一页（只有「等你看」的卡能开页面；已打开 / 已结束的卡只读）。 */
  focusLinks?: boolean
  /** 地址栏文字，如「端口 5173 · /settings」。 */
  addr: string
  /** 预览区里的「机器 × 智能体」。 */
  from: string
  /** 卡头相对时间；取不到就不显示。 */
  ago?: string
  /** 卡头状态小标签：等你看 / 已打开 / 已结束…… */
  tag?: string
  tone?: 'az' | 'ok' | ''
  /** 牌堆里「晚些再看」放到后面的那张，翻到时标一下。 */
  laterTag?: string
  /** 置灰、只读（已结束）。 */
  dim?: boolean
  busy?: boolean
}>()
const tagTone = computed(() => props.tone || '')
const emit = defineEmits<{ (e: 'open-path', path: string): void }>()
// 没有说明也没有重点时，预览区还是原来的图标 + 机器；有任何一样就换成正文。
const focusItems = computed(() => props.focus?.items?.filter((it) => it.text?.trim()) ?? [])
const hasBody = computed(() => !!props.note || focusItems.value.length > 0)
</script>

<template>
  <article class="vc" :class="{ dim, [`tone-${tagTone}`]: !!tagTone }" data-testid="view-ask-card" :aria-busy="busy || undefined">
    <div class="vc-meta">
      <span v-full-text="askerFull" class="vc-asker">{{ asker }}</span>
      <span v-if="tag" class="vc-tag" :class="tagTone" data-testid="view-card-tag">{{ tag }}</span>
      <span v-if="laterTag" class="vc-later-tag" data-testid="view-ask-later-tag">{{ laterTag }}</span>
      <span v-if="ago" class="vc-ago">{{ ago }}</span>
    </div>
    <p v-full-text="title" class="vc-title" tabindex="0">{{ title }}</p>

    <!-- 页面本身：一个浏览器样式的小框，地址栏写端口与路径。 -->
    <div class="vc-frame" data-testid="dbg-frame">
      <div class="vc-bar">
        <span class="vc-dots" aria-hidden="true"><i></i><i></i><i></i></span>
        <span v-full-text="addr" class="vc-addr"><i class="vc-lock" aria-hidden="true"></i>{{ addr }}</span>
      </div>
      <div v-if="!hasBody" class="vc-stage">
        <span class="vc-ic" aria-hidden="true"></span>
        <span v-full-text="from" class="vc-from">{{ from }}</span>
      </div>
      <div v-else class="vc-stage vc-rich" tabindex="0" role="region" :aria-label="t('inbox.view.previewLabel')" data-testid="view-card-body">
        <p v-full-text="from" class="vc-from vc-from-line">{{ from }}</p>
        <p v-if="note" class="vc-note" data-testid="view-card-note">{{ note }}</p>
        <section v-if="focusItems.length" class="vc-focus" data-testid="view-card-focus">
          <h4 class="vc-focus-h">{{ t('inbox.view.focus') }}</h4>
          <ol class="vc-focus-list">
            <li v-for="(it, i) in focusItems" :key="i" class="vc-focus-item" data-testid="view-card-focus-item">
              <button
                v-if="it.path && focusLinks"
                type="button"
                class="vc-fi vc-fi-link"
                :title="t('inbox.view.focusOpen', { path: it.path })"
                data-testid="view-card-focus-link"
                @click="emit('open-path', it.path)"
              >
                <span class="vc-fi-n" aria-hidden="true">{{ i + 1 }}</span>
                <span class="vc-fi-t">{{ it.text }}</span>
                <span class="vc-fi-p">{{ it.path }}</span>
              </button>
              <div v-else class="vc-fi">
                <span class="vc-fi-n" aria-hidden="true">{{ i + 1 }}</span>
                <span class="vc-fi-t">{{ it.text }}</span>
                <span v-if="it.path" class="vc-fi-p">{{ it.path }}</span>
              </div>
            </li>
          </ol>
        </section>
      </div>
    </div>

    <div class="vc-actions">
      <span class="vc-left"><slot name="status" /></span>
      <span class="vc-right"><slot name="actions" /></span>
    </div>
    <slot name="foot" />
  </article>
</template>

<style scoped>
/* 与 DecisionCard 同一张牌：尺寸由牌位定死，内容在里面排；顶边是蓝色（不急的事不用金色）。 */
.vc {
  box-sizing: border-box;
  display: flex;
  flex-direction: column;
  gap: 8px;
  height: 100%;
  padding: 16px 18px;
  border: 1px solid color-mix(in srgb, var(--azure) 22%, var(--line));
  border-top: 3px solid color-mix(in srgb, var(--azure) 70%, var(--paper-2));
  border-radius: 14px;
  background: var(--paper-2);
  min-width: 0;
}
.vc.tone-ok {
  border-color: color-mix(in srgb, var(--teal) 22%, var(--line));
  border-top-color: color-mix(in srgb, var(--teal) 70%, var(--paper-2));
}
.vc.dim {
  border-color: var(--line);
  border-top-color: color-mix(in srgb, var(--ink-faint) 15%, var(--line));
}
.vc-meta {
  display: flex;
  align-items: baseline;
  gap: 6px;
  min-width: 0;
  font-size: 11px;
  color: var(--ink-faint);
}
.vc-asker {
  flex: 0 1 auto;
  min-width: 0;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  color: var(--azure-ink);
  font-weight: 600;
}
.vc.tone-ok .vc-asker {
  color: var(--teal-ink);
}
.vc.dim .vc-asker {
  color: var(--ink-2);
}
.vc-ago {
  flex: none;
  margin-left: auto;
  white-space: nowrap;
}
/* 状态小标签：等你看（蓝）/ 已打开（青）/ 已结束（灰）。 */
.vc-tag {
  flex: none;
  padding: 1px 8px;
  border-radius: 999px;
  font-size: 11px;
  line-height: 1.5;
  white-space: nowrap;
  background: var(--paper-3);
  color: var(--ink-2);
}
.vc-tag.az {
  background: var(--azure-wash);
  color: var(--azure-ink);
}
.vc-tag.ok {
  background: var(--teal-wash);
  color: var(--teal-ink);
}
/* 点过「晚些再看」的：翻到它时标一下，知道它是自己放到后面的。 */
.vc-later-tag {
  flex: none;
  padding: 1px 7px;
  border-radius: 999px;
  border: 1px solid var(--line);
  color: var(--ink-2);
  background: var(--paper);
  white-space: nowrap;
}
.vc-title {
  flex: none;
  margin: 0;
  font-size: 15px;
  font-weight: 600;
  line-height: 1.55;
  color: var(--ink);
  overflow-wrap: anywhere;
  text-wrap: pretty;
  line-break: strict;
  overflow: hidden;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  outline: none;
}
.vc-title:focus-visible {
  border-radius: 4px;
  box-shadow: 0 0 0 2px var(--azure-soft);
}
.vc-note {
  margin: 0;
  font-size: 12.5px;
  line-height: 1.55;
  color: var(--ink);
  overflow-wrap: anywhere;
  text-wrap: pretty;
  line-break: strict;
}
.vc-frame {
  flex: 1 1 auto;
  min-height: 96px;
  display: flex;
  flex-direction: column;
  border: 1px solid var(--line);
  border-radius: 10px;
  overflow: hidden;
  transition: filter 0.3s, opacity 0.3s;
}
.vc.dim .vc-frame {
  filter: grayscale(1);
  opacity: 0.6;
}
.vc-bar {
  flex: none;
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 6px 10px;
  background: var(--paper-3);
  border-bottom: 1px solid var(--line-2);
}
.vc-dots {
  flex: none;
  display: flex;
  gap: 4px;
}
.vc-dots i {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: var(--line);
}
.vc-addr {
  flex: 1;
  min-width: 0;
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 3px 8px;
  border-radius: 6px;
  background: var(--paper-2);
  font-family: var(--mono);
  font-size: 11px;
  color: var(--ink-2);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.vc-lock {
  flex: none;
  width: 6px;
  height: 6px;
  border-radius: 2px;
  background: var(--teal);
}
.vc-stage {
  flex: 1 1 auto;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 8px;
  padding: 10px;
  min-height: 0;
  background: radial-gradient(80% 80% at 50% 40%, var(--azure-wash), var(--paper-2) 75%);
}
/* 有说明 / 评审重点时预览区是一块可滚动的正文：滚动的是这一块，卡本身的高度不变。 */
.vc-stage.vc-rich {
  align-items: stretch;
  justify-content: flex-start;
  gap: 8px;
  overflow-y: auto;
  overscroll-behavior: contain;
  text-align: left;
  outline: none;
}
.vc-stage.vc-rich:focus-visible {
  box-shadow: inset 0 0 0 2px var(--azure-soft);
}
.vc-from-line {
  flex: none;
  text-align: left;
}
.vc-focus {
  flex: none;
  display: flex;
  flex-direction: column;
  gap: 6px;
  min-width: 0;
}
.vc-focus-h {
  margin: 0;
  font-size: 11.5px;
  font-weight: 600;
  color: var(--azure-ink);
  overflow-wrap: anywhere;
}
.vc-focus-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.vc-fi {
  display: grid;
  grid-template-columns: 18px minmax(0, 1fr);
  column-gap: 8px;
  row-gap: 1px;
  width: 100%;
  box-sizing: border-box;
  padding: 5px 8px;
  border-radius: 8px;
  background: var(--paper);
  border: 1px solid var(--line-2);
  text-align: left;
  font: inherit;
  color: var(--ink);
}
button.vc-fi-link {
  cursor: pointer;
}
button.vc-fi-link:hover {
  border-color: color-mix(in srgb, var(--azure) 45%, var(--line));
  background: var(--azure-wash);
}
button.vc-fi-link:focus-visible {
  outline: none;
  box-shadow: 0 0 0 2px var(--azure-soft);
}
.vc-fi-n {
  grid-row: 1 / span 2;
  align-self: start;
  width: 18px;
  height: 18px;
  border-radius: 50%;
  background: var(--azure-wash);
  color: var(--azure-ink);
  font-size: 11px;
  line-height: 18px;
  text-align: center;
  font-weight: 600;
}
.vc-fi-t {
  font-size: 12.5px;
  line-height: 1.5;
  overflow-wrap: anywhere;
}
.vc-fi-p {
  grid-column: 2;
  font-family: var(--mono);
  font-size: 11px;
  color: var(--azure-ink);
  overflow-wrap: anywhere;
}
.vc-ic {
  width: 34px;
  height: 34px;
  background: var(--azure-ink);
  opacity: 0.75;
  -webkit-mask: url(/icons/page-look.svg) center / contain no-repeat;
  mask: url(/icons/page-look.svg) center / contain no-repeat;
}
.vc-from {
  max-width: 100%;
  font-size: 11.5px;
  color: var(--ink-faint);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.vc-actions {
  flex: none;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  min-width: 0;
}
.vc-left {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  font-size: 11.5px;
  color: var(--ink-2);
}
.vc-right {
  flex: none;
  display: flex;
  align-items: center;
  gap: 8px;
}

/* 动作按钮：三种状态共用一套（样式在壳里，按钮由各自的卡放进插槽）。 */
:slotted(.vc-link) {
  font: inherit;
  font-size: 11.5px;
  color: var(--ink-2);
  background: none;
  border: 0;
  padding: 4px 0;
  cursor: pointer;
  white-space: nowrap;
  text-decoration: underline;
  text-underline-offset: 2px;
}
:slotted(.vc-link:hover:not(:disabled)) {
  color: var(--ink);
}
:slotted(.vc-later),
:slotted(.vc-copy) {
  font: inherit;
  font-size: 12px;
  color: var(--ink-2);
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 6px;
  padding: 5px 12px;
  cursor: pointer;
  white-space: nowrap;
}
:slotted(.vc-later:hover:not(:disabled)),
:slotted(.vc-copy:hover:not(:disabled)) {
  border-color: var(--line-strong);
  color: var(--ink);
}
:slotted(.vc-open) {
  font: inherit;
  font-size: 12px;
  font-weight: 600;
  color: var(--on-accent);
  background: var(--azure);
  border: 0;
  border-radius: 6px;
  padding: 6px 16px;
  cursor: pointer;
  white-space: nowrap;
}
:slotted(.vc-open:hover:not(:disabled)) {
  background: var(--azure-strong);
}
:slotted(.vc-open:disabled),
:slotted(.vc-later:disabled),
:slotted(.vc-copy:disabled),
:slotted(.vc-link:disabled) {
  opacity: 0.5;
  cursor: not-allowed;
}
:slotted(.vc-left-text) {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
:slotted(.vc-foot) {
  flex: none;
}
</style>
